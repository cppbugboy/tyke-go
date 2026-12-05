// Package core implements the Tyke framework kernel.
//
// This file implements the IPC data callback entry and request/response handlers:
// DataCallback parses the protocol header and dispatches to sync/async request
// handlers, response handlers, and pub/sub handlers by message type. Timeout
// callbacks are driven by stdlib context.WithTimeout (R3); responses are managed
// by the GC

package core

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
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

// replyVersionMismatch 在版本不兼容时回发一条 kVersionMismatch(14) 响应
//
// 元数据段始终是 JSON（版本号只约束语义，不改变 JSON 编码方式），因此仍能
// 尽力解出 msg_uuid / async_uuid，把错误精确匹配到触发它的那次调用：
//   - 同步请求   → 沿原连接回 kResponse
//   - 异步请求   → 按 async_uuid 回对应的 kResponseAsync*
//
// 只对"请求方向"回包；响应 / 订阅 / 事件一律不回，避免回声风暴。
// 解不出 msg_uuid 时降级为只记日志（回一条对不上号的响应没有价值）。
func replyVersionMismatch(header common.ProtocolHeader, metadata string,
	clientId ipc.ClientId, sendDataHandler SendDataHandler) {
	peerVersion := header.Reserved[0]

	var replyType common.MessageType
	switch header.MsgType {
	case common.MessageTypeRequest:
		replyType = common.MessageTypeResponse
	case common.MessageTypeRequestAsync:
		replyType = common.MessageTypeResponseAsync
	case common.MessageTypeRequestAsyncFunc:
		replyType = common.MessageTypeResponseAsyncFunc
	case common.MessageTypeRequestAsyncFuture:
		replyType = common.MessageTypeResponseAsyncFuture
	default:
		common.LogWarn("Protocol version mismatch on non-request type, not replying",
			"peer", peerVersion, "type", int(header.MsgType))
		return
	}

	var payload struct {
		MsgUUID   string `json:"msg_uuid"`
		AsyncUUID string `json:"async_uuid"`
	}
	if metadata != "" {
		if err := json.Unmarshal([]byte(metadata), &payload); err != nil {
			common.LogWarn("Version-mismatch reply: metadata not parseable, cannot correlate", "error", err)
		}
	}
	if payload.MsgUUID == "" {
		common.LogWarn("Protocol version mismatch, no msg_uuid in metadata, cannot send correlated reply",
			"peer", peerVersion, "local", common.ProtocolVersion)
		return
	}

	response := NewResponse()
	response.SetMessageType(replyType).
		SetMsgUUID(payload.MsgUUID).
		SetResult(int(common.StatusVersionMismatch),
			fmt.Sprintf("protocol version mismatch: peer v%d, local v%d", peerVersion, common.ProtocolVersion))

	if replyType == common.MessageTypeResponse {
		if sendDataHandler == nil {
			common.LogWarn("Version-mismatch reply has no send handler, dropping")
			return
		}
		response.SetClientId(clientId).SetSendDataHandler(sendDataHandler)
		if r := response.Send(); !r.HasValue() {
			common.LogWarn("Failed to send version-mismatch response", "error", r.Err)
		}
		return
	}
	if payload.AsyncUUID == "" {
		common.LogWarn("Version-mismatch async reply has no async_uuid, dropping", "msg_uuid", payload.MsgUUID)
		return
	}
	response.SetAsyncUUID(payload.AsyncUUID)
	if r := response.SendAsync(); !r.HasValue() {
		common.LogWarn("Failed to send async version-mismatch response", "error", r.Err)
	}
}

// DataCallback 是服务器接收 IPC 数据的入口点。它解析
// 协议头，根据消息类型分发到相应的处理器，并
// 返回已消费的字节数（如果需要更多数据则返回 nil）。
func DataCallback(clientId ipc.ClientId, dataVec []byte, sendDataHandler SendDataHandler) *uint32 {
	common.LogDebug("DataCallback invoked", "client_id", clientId, "data_size", len(dataVec))

	// SendDataHandler 是**具体函数类型**，不是
	// 接口。调用方若传 nil 命名函数值，`sendDataHandler == nil` 为真；但
	// 一旦被赋值进 Response 的字段，再与 nil 比较仍是 nil（具体类型不会像
	// 接口那样出现 typed-nil 非 nil 的问题）——真正的风险是后续直接调用
	// 空函数导致 panic。这里统一替换成"发送失败"的占位函数，版本不匹配
	// 回复等路径就能安全地降级为丢弃，而不是崩溃。
	if sendDataHandler == nil {
		common.LogWarn("DataCallback called with nil send handler; replies will be dropped",
			"client_id", clientId)
		sendDataHandler = func(ipc.ClientId, []byte) bool { return false }
	}

	if len(dataVec) < common.ProtocolHeaderSize {
		common.LogWarn("Data too short for protocol header, discarding", "size", len(dataVec))
		zero := uint32(0)
		return &zero
	}

	var header common.ProtocolHeader
	copy(header.Magic[:], dataVec[0:4])
	header.MsgType = common.MessageType(binary.LittleEndian.Uint32(dataVec[4:8]))
	for i := 0; i < 3; i++ {
		header.Reserved[i] = binary.LittleEndian.Uint32(dataVec[8+i*4 : 12+i*4])
	}
	header.MetadataLen = binary.LittleEndian.Uint32(dataVec[20:24])
	header.ContentLen = binary.LittleEndian.Uint32(dataVec[24:28])

	if header.Magic != common.ProtocolMagic {
		common.LogWarn("Protocol magic mismatch, expected=TYKE, discarding", "bytes", len(dataVec))
		zero := uint32(0)
		return &zero
	}

	common.LogDebug("Received message", "type", int(header.MsgType), "metadata_len", header.MetadataLen, "content_len", header.ContentLen)

	// 版本不兼容时主动回一条 kVersionMismatch 响应，而不是静默丢帧。
	// 判断放在解码之前：decode() 只返回 bool，无法区分"版本不兼容"与"其它失败"。
	if !common.AcceptableProtocolVersion(header.Reserved[0]) {
		common.LogError("Protocol version mismatch, replying kVersionMismatch",
			"peer", header.Reserved[0], "local", common.ProtocolVersion)
		metadata := ""
		if header.MetadataLen > 0 && common.ProtocolHeaderSize+int(header.MetadataLen) <= len(dataVec) {
			metadata = string(dataVec[common.ProtocolHeaderSize : common.ProtocolHeaderSize+header.MetadataLen])
		}
		replyVersionMismatch(header, metadata, clientId, sendDataHandler)
		zero := uint32(0)
		return &zero
	}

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
		// 未知消息类型:消息头已消费,丢弃整帧返回 used = 头大小,
		// 避免 used==0 让调用方误以为"需要更多数据"而等待下一帧。
		discard := uint32(len(dataVec))
		return &discard
	}

	return &used
}

// RequestHandler 处理同步请求。它创建响应、设置
// 超时上下文、通过请求路由器进行分发，并将响应
// 发送回客户端。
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
		// IPC 上收到的订阅请求几乎总是走**短命控制连接**
		// （Request.Subscribe 用同步发送，每条请求独占一条连接、读完即关），
		// 而真正收事件的地址是请求里的 listener async_uuid，不是这条连接。
		// 若仍按连接回收，订阅会在 ACK 之后立刻被清掉。因此这里把该 owner
		// 标记为"控制连接"：连接断开时订阅转为进程级而不是删除。
		owner := SubscriberOwner(clientId)
		GetGlobalPubSub().MarkOwnerClosed(owner)
		ok = GetGlobalPubSub().Subscribe(topic, request.GetAsyncUUID(), owner)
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

	// 扇出说明：Go 的 SetContent 只保存切片头（不复制内容），EncodeResponse
	// 对每帧只做协议层必需的一次拷贝；各订阅者的 event 共享同一份 content
	// 底层数组，不会随订阅者数量产生额外的内容副本。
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
