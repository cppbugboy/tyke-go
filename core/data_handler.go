// Package core implements the Tyke framework kernel.
//
// This file implements the IPC data callback entry and request/response handlers:
// DataCallback parses the protocol header and dispatches to sync/async request
// handlers, response handlers, and pub/sub handlers by message type. Timeout
// callbacks are driven by stdlib context.WithTimeout (R3); responses are managed
// by the GC (R2).

package core

import (
	"context"
	"encoding/binary"
	"sync"
	"time"

	"tyke-go/common"
	"tyke-go/ipc"
)

// EventHandler 处理收到的 kEvent 消息（发布/订阅事件推送）。
// topic 为事件主题，content 为事件内容。
type EventHandler func(topic string, content []byte)

var (
	eventHandler   EventHandler
	eventHandlerMu sync.RWMutex
)

// SetGlobalEventHandler 注册全局事件处理器。服务端/客户端收到 kEvent 消息时调用。
// 传入 nil 可取消注册。同一进程只有一个处理器。
func SetGlobalEventHandler(handler EventHandler) {
	eventHandlerMu.Lock()
	defer eventHandlerMu.Unlock()
	eventHandler = handler
}

// GetGlobalEventHandler 返回当前注册的全局事件处理器（可能为 nil）。
func GetGlobalEventHandler() EventHandler {
	eventHandlerMu.RLock()
	defer eventHandlerMu.RUnlock()
	return eventHandler
}

// DataCallback 是服务器接收 IPC 数据的入口点。它解析
// 协议头，根据消息类型分发到相应的处理器，并
// 返回已消费的字节数（如果需要更多数据则返回 nil）。
func DataCallback(clientId ipc.ClientId, dataVec []byte, sendDataHandler SendDataHandler) *uint32 {
	common.LogDebug("DataCallback invoked", "client_id", clientId, "data_size", len(dataVec))

	if len(dataVec) <= common.ProtocolHeaderSize {
		common.LogWarn("Data too short for protocol header, discarding", "size", len(dataVec))
		zero := uint32(0)
		return &zero
	}

	var header common.ProtocolHeader
	offset := uint32(0)
	copy(header.Magic[:], dataVec[offset:offset+4])
	offset += 4
	header.MsgType = common.MessageType(binary.LittleEndian.Uint32(dataVec[offset:]))

	if header.Magic != common.ProtocolMagic {
		common.LogWarn("Protocol magic mismatch, expected=TYKE, discarding", "bytes", len(dataVec))
		return nil
	}

	common.LogDebug("Received message", "type", int(header.MsgType), "metadata_len", header.MetadataLen, "content_len", header.ContentLen)

	var used uint32

	switch header.MsgType {
	case common.MessageTypeRequest:
		request := NewRequest()
		if DecodeRequest(dataVec, request, &used) {
			common.LogDebug("Processing sync request", "route", request.GetRoute())
			RequestHandler(clientId, request, sendDataHandler)
		} else {
			if used == 0 {
				common.LogWarn("Decode request failed, data incomplete, waiting for more data")
				return nil
			}
			common.LogWarn("Decode request failed, invalid data, discarding")
			zero := uint32(0)
			return &zero
		}

	case common.MessageTypeRequestAsync, common.MessageTypeRequestAsyncFunc, common.MessageTypeRequestAsyncFuture:
		request := NewRequest()
		if DecodeRequest(dataVec, request, &used) {
			common.LogDebug("Processing async request", "route", request.GetRoute(), "msg_type", int(header.MsgType))
			RequestHandlerAsync(request)
		} else {
			if used == 0 {
				common.LogWarn("Decode async request failed, data incomplete, waiting for more data")
				return nil
			}
			common.LogWarn("Decode async request failed, invalid data, discarding")
			zero := uint32(0)
			return &zero
		}

	case common.MessageTypeResponseAsync, common.MessageTypeResponseAsyncFunc, common.MessageTypeResponseAsyncFuture:
		response := NewResponse()
		if DecodeResponse(dataVec, response, &used) {
			common.LogDebug("Processing async response", "route", response.GetRoute(), "msg_uuid", response.GetMsgUUID())
			// R2 重构：对象已由 GC 管理，ResponseHandler 不再需要所有权返回语义。
			// Future 通道成功接收响应即由消费者使用；func 回调路径无手动归还。
			ResponseHandler(response)
		} else {
			if used == 0 {
				common.LogWarn("Decode async response failed, data incomplete, waiting for more data")
				return nil
			}
			common.LogWarn("Decode async response failed, invalid data, discarding")
			zero := uint32(0)
			return &zero
		}

	case common.MessageTypeSubscribe, common.MessageTypeUnsubscribe:
		request := NewRequest()
		if DecodeRequest(dataVec, request, &used) {
			PubSubHandler(clientId, request, sendDataHandler)
		} else {
			if used == 0 {
				common.LogWarn("Decode pubsub request failed, data incomplete, waiting for more data")
				return nil
			}
			common.LogWarn("Decode pubsub request failed, invalid data, discarding")
			zero := uint32(0)
			return &zero
		}

	case common.MessageTypePublish:
		request := NewRequest()
		if DecodeRequest(dataVec, request, &used) {
			PublishHandler(request, sendDataHandler)
		} else {
			if used == 0 {
				common.LogWarn("Decode publish request failed, data incomplete, waiting for more data")
				return nil
			}
			common.LogWarn("Decode publish request failed, invalid data, discarding")
			zero := uint32(0)
			return &zero
		}

	case common.MessageTypeEvent:
		response := NewResponse()
		if DecodeResponse(dataVec, response, &used) {
			common.LogDebug("Processing event", "topic", response.GetTopic(), "msg_uuid", response.GetMsgUUID())
			handler := GetGlobalEventHandler()
			if handler != nil {
				_, content := response.GetContent()
				handler(response.GetTopic(), content)
			} else {
				common.LogWarn("No event handler registered, dropping event", "topic", response.GetTopic())
			}
		} else {
			if used == 0 {
				common.LogWarn("Decode event failed, data incomplete, waiting for more data")
				return nil
			}
			common.LogWarn("Decode event failed, invalid data, discarding")
			zero := uint32(0)
			return &zero
		}

	default:
		common.LogWarn("Unknown message type", "type", int(header.MsgType))
		// 未知消息类型:消息头已消费,丢弃整帧(G-M6)。返回 used = 头大小,
		// 避免 used==0 让调用方误以为"需要更多数据"而等待下一帧。
		discard := uint32(len(dataVec))
		return &discard
	}

	return &used
}

// RequestHandler 处理同步请求。它创建响应、设置
// 超时上下文、通过请求路由器进行分发，并将响应
// 发送回客户端。
//
// R2/R3 重构：Response 由 GC 管理（NewResponse，无手动归还）；
// 超时回调改用标准库 context.WithTimeout + goroutine 监听 ctx.Done()，
// 替代自定义 TimerContext 的对象池生命周期。
func RequestHandler(clientId ipc.ClientId, request *Request, sendDataHandler SendDataHandler) {
	common.LogDebug("RequestHandler", "client_id", clientId, "route", request.GetRoute(), "msg_uuid", request.GetMsgUUID())

	response := NewResponse()
	response.SetClientId(clientId).
		SetMessageType(common.MessageTypeResponse).
		SetModule(request.GetModule()).
		SetMsgUUID(request.GetMsgUUID()).
		SetRoute(request.GetRoute()).
		SetAsyncUUID(request.GetAsyncUUID()).
		SetSendDataHandler(sendDataHandler)

	timeoutMs := request.GetTimeout()
	if timeoutMs == 0 {
		timeoutMs = uint64(common.DefaultTimeoutMs)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()

	// 超时回调：到期自动发送超时响应。与旧 TimerContext.RegisterCallback
	// 语义对齐——超时回调不应与业务响应竞争：业务已发送时 IsSent()==true，
	// 回调内 Send() 会因 isSend CAS 失败而安全跳过。
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			response.SetResult(int(common.StatusTimeout), "timeout")
			if sendResult := response.Send(); !sendResult.HasValue() {
				common.LogError("Send timeout response failed", "error", sendResult.Err)
			}
		case <-done:
		}
	}()

	DispatchRequest(request, response)

	if !response.IsSent() {
		// 业务未发送响应：主动发送。done 通道关闭后超时 goroutine 退出，
		// 不会再发送超时响应。
		if sendResult := response.Send(); !sendResult.HasValue() {
			common.LogError("Send response failed", "error", sendResult.Err)
		}
	}
}

// RequestHandlerAsync 处理异步请求。它创建响应、通过请求路由器
// 进行分发，并异步地将响应发送到调用者的
// 异步 UUID。
func RequestHandlerAsync(request *Request) {
	common.LogDebug("RequestHandlerAsync", "route", request.GetRoute(), "msg_uuid", request.GetMsgUUID())

	response := NewResponse()
	response.SetAsyncUUID(request.GetAsyncUUID()).
		SetMessageType(common.MessageTypeResponseAsync).
		SetModule(request.GetModule()).
		SetMsgUUID(request.GetMsgUUID()).
		SetRoute(request.GetRoute())

	switch request.GetMessageType() {
	case common.MessageTypeRequestAsync:
		response.SetMessageType(common.MessageTypeResponseAsync)
	case common.MessageTypeRequestAsyncFunc:
		response.SetMessageType(common.MessageTypeResponseAsyncFunc)
	case common.MessageTypeRequestAsyncFuture:
		response.SetMessageType(common.MessageTypeResponseAsyncFuture)
	}

	timeoutMs := request.GetTimeout()
	if timeoutMs == 0 {
		timeoutMs = uint64(common.DefaultTimeoutMs)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			response.SetResult(int(common.StatusTimeout), "timeout")
			if sendResult := response.SendAsync(); !sendResult.HasValue() {
				common.LogError("Send async timeout response failed", "error", sendResult.Err)
			}
		case <-done:
		}
	}()

	DispatchRequest(request, response)

	if !response.IsSent() {
		if sendResult := response.SendAsync(); !sendResult.HasValue() {
			common.LogError("Send async response failed", "error", sendResult.Err)
		}
	}
}

// ResponseHandler 处理传入的异步响应。根据消息类型，
// 通过响应路由器分发、执行已注册的回调、或
// 解析等待中的 Future。
//
// R2 重构：不再返回所有权语义（对象由 GC 管理）。
func ResponseHandler(response *Response) {
	common.LogDebug("ResponseHandler", "route", response.GetRoute(), "msg_uuid", response.GetMsgUUID(), "msg_type", int(response.GetMessageType()))

	switch response.GetMessageType() {
	case common.MessageTypeResponseAsync:
		DispatchResponse(response)
	case common.MessageTypeResponseAsyncFunc:
		RequestStubExecFunc(response)
	case common.MessageTypeResponseAsyncFuture:
		RequestStubSetFuture(response)
	default:
		common.LogWarn("Unknown response type", "type", int(response.GetMessageType()))
	}
}

// PubSubHandler 处理订阅/取消订阅请求：更新全局 PubSub 订阅表，
// 并向请求方回发一条确认响应（kResponse，含结果状态码）。
// 订阅键为订阅方的监听器 async_uuid，服务端通过 SendAsync 向其推送事件。
func PubSubHandler(clientId ipc.ClientId, request *Request, sendDataHandler SendDataHandler) {
	common.LogDebug("PubSubHandler", "client_id", clientId, "msg_type", int(request.GetMessageType()), "topic", request.GetTopic())

	response := NewResponse()
	response.SetClientId(clientId).
		SetMessageType(common.MessageTypeResponse).
		SetRoute(request.GetRoute()).
		SetMsgUUID(request.GetMsgUUID()).
		SetModule(request.GetModule()).
		SetAsyncUUID(request.GetAsyncUUID()).
		SetSendDataHandler(sendDataHandler)

	topic := request.GetTopic()
	if topic == "" || request.GetAsyncUUID() == "" {
		common.LogWarn("PubSub with empty topic/async_uuid", "client_id", clientId, "msg_type", int(request.GetMessageType()))
		response.SetResult(int(common.StatusFailure), "empty topic or async_uuid")
		if sendResult := response.Send(); !sendResult.HasValue() {
			common.LogError("Send pubsub response failed", "error", sendResult.Err)
		}
		return
	}

	ok := false
	switch request.GetMessageType() {
	case common.MessageTypeSubscribe:
		ok = GetGlobalPubSub().Subscribe(topic, request.GetAsyncUUID())
	case common.MessageTypeUnsubscribe:
		GetGlobalPubSub().Unsubscribe(topic, request.GetAsyncUUID())
		ok = true
	}

	if ok {
		response.SetResult(int(common.StatusSuccess), "ok")
	} else {
		response.SetResult(int(common.StatusFailure), "subscribe failed")
	}
	if sendResult := response.Send(); !sendResult.HasValue() {
		common.LogError("Send pubsub response failed", "error", sendResult.Err)
	}
}

// PublishHandler 处理发布请求：向该主题的所有订阅者（按其监听器 async_uuid）广播一条 kEvent 消息。
func PublishHandler(request *Request, sendDataHandler SendDataHandler) {
	topic := request.GetTopic()
	if topic == "" {
		common.LogWarn("Publish with empty topic")
		return
	}

	contentType, content := request.GetContent()
	common.LogDebug("PublishHandler", "topic", topic, "content_type", contentType, "content_size", len(content))

	subscribers := GetGlobalPubSub().SubscribersOf(topic)
	if len(subscribers) == 0 {
		common.LogDebug("Publish to topic has no subscribers", "topic", topic)
		return
	}

	// 将内容类型字符串映射回 ContentType 枚举（未知类型回退到 binary）。
	ctype := common.ContentTypeBinary
	if ct, ok := common.StringToContentType[contentType]; ok {
		ctype = ct
	}

	for _, subscriber := range subscribers {
		event := NewResponse()
		event.SetMessageType(common.MessageTypeEvent).
			SetAsyncUUID(subscriber).
			SetRoute(request.GetRoute()).
			SetModule(request.GetModule()).
			SetTopic(topic).
			SetContent(ctype, content)
		if sendResult := event.SendAsync(); !sendResult.HasValue() {
			common.LogWarn("Send event to subscriber failed, unsubscribing", "subscriber", subscriber, "error", sendResult.Err)
			// 懒清理：投递失败说明订阅者监听器已失效，移除其订阅，避免持续推送。
			GetGlobalPubSub().Unsubscribe(topic, subscriber)
		}
	}
}
