// Package core implements the Tyke framework kernel.
//
// This file implements the IPC data callback entry and request/response handlers:
// DataCallback parses the protocol header and dispatches to sync/async request
// handlers and response handlers by message type. Timeout callbacks are driven
// by stdlib context.WithTimeout; responses are managed by the GC.

package core

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"time"

	"github.com/cppbugboy/tyke-go/common"
)

// replyTypeFor 把请求类型映射为对应的响应类型。
//
// 只有"请求方向"才有可配对的响应类型；响应 / 未知消息返回 MessageTypeNone，
// 调用方据此放弃回包（避免回声风暴）。
func replyTypeFor(requestType common.MessageType) common.MessageType {
	switch requestType {
	case common.MessageTypeRequest:
		return common.MessageTypeResponse
	case common.MessageTypeRequestAsync:
		return common.MessageTypeResponseAsync
	case common.MessageTypeRequestAsyncFunc:
		return common.MessageTypeResponseAsyncFunc
	case common.MessageTypeRequestAsyncFuture:
		return common.MessageTypeResponseAsyncFuture
	default:
		return common.MessageTypeNone
	}
}

// replyErrorTo 尽力回一条带状态码的错误响应。
//
// 版本不匹配与背压过载共用：元数据段始终是 JSON，因此总能尽力解出
// msg_uuid（配对）与 async_uuid（异步回包地址）；只对请求方向回包；
// 回包失败只记日志（对端可能已经断开）。
func replyErrorTo(clientId common.ClientId, requestType common.MessageType, metadata []byte,
	status common.StatusCode, reason string, send SendDataHandler, logTag string) {
	replyType := replyTypeFor(requestType)
	if replyType == common.MessageTypeNone {
		common.LogWarn(logTag+": non-request type, not replying", "type", int(requestType))
		return
	}

	var payload struct {
		MsgUUID   string `json:"msg_uuid"`
		AsyncUUID string `json:"async_uuid"`
	}
	if len(metadata) > 0 {
		if err := json.Unmarshal(metadata, &payload); err != nil {
			common.LogWarn(logTag+": metadata not parseable, cannot correlate", "error", err)
		}
	}
	if payload.MsgUUID == "" {
		common.LogWarn(logTag + ": no msg_uuid, cannot send correlated reply")
		return
	}

	response := NewResponse()
	response.SetMessageType(replyType).SetMsgUUID(payload.MsgUUID).SetResult(status, reason)

	if replyType == common.MessageTypeResponse {
		if send == nil {
			common.LogWarn(logTag + ": no send handler, dropping sync reply")
			return
		}
		response.SetClientId(clientId).SetSendDataHandler(send)
		if r := response.Send(); !r.HasValue() {
			common.LogWarn(logTag+": sync reply not delivered", "error", r.Err)
		}
		return
	}
	if payload.AsyncUUID == "" {
		common.LogWarn(logTag+": async reply has no async_uuid, dropping", "msg_uuid", payload.MsgUUID)
		return
	}
	response.SetAsyncUUID(payload.AsyncUUID)
	if r := response.SendAsync(); !r.HasValue() {
		common.LogWarn(logTag+": async reply failed", "error", r.Err)
	}
}

// rawMetadata 从原始报文里截取元数据 JSON 段。
//
// 回包时需要用原始元数据里的 msg_uuid 做配对；Request 对象面向字段访问，
// 这里直接从报文按头部声明长度截取。
func rawMetadata(rawMsg []byte, header common.ProtocolHeader) []byte {
	if header.MetadataLen == 0 || common.ProtocolHeaderSize+int(header.MetadataLen) > len(rawMsg) {
		return nil
	}
	return rawMsg[common.ProtocolHeaderSize : common.ProtocolHeaderSize+header.MetadataLen]
}

// replyVersionMismatch 在版本不兼容时回发一条 kVersionMismatch(10) 响应
//
// 元数据段始终是 JSON（版本号只约束语义，不改变 JSON 编码方式），因此仍能
// 尽力解出 msg_uuid / async_uuid，把错误精确匹配到触发它的那次调用：
//   - 同步请求   → 沿原连接回 kResponse
//   - 异步请求   → 按 async_uuid 回对应的 kResponseAsync*
//
// 只对"请求方向"回包；响应 / 未知消息一律不回，避免回声风暴。
// 解不出 msg_uuid 时降级为只记日志（回一条对不上号的响应没有价值）。
func replyVersionMismatch(header common.ProtocolHeader, metadata string,
	clientId common.ClientId, sendDataHandler SendDataHandler) {
	reason := fmt.Sprintf("protocol version mismatch: peer v%d, local v%d",
		header.Reserved[0], common.ProtocolVersion)
	replyErrorTo(clientId, header.MsgType, []byte(metadata), common.StatusVersionMismatch,
		reason, sendDataHandler, "version-mismatch reply")
}

// ReplyOverloaded 是背压回复：把一条因队列超限未被派发的原始消息，
// 回一条 StatusOverloaded 响应，让对端知道"过载可重试"而不是"服务端故障"。
//
// 注册给 ipc.IPCServer.SetOverloadCallback 使用。只对请求方向回包；
// 响应/未知消息不回复，避免回声风暴。
func ReplyOverloaded(clientId common.ClientId, rawMsg []byte, send SendDataHandler) {
	if len(rawMsg) < common.ProtocolHeaderSize {
		common.LogWarn("ReplyOverloaded: message too short", "size", len(rawMsg))
		return
	}

	var header common.ProtocolHeader
	copy(header.Magic[:], rawMsg[0:4])
	header.MsgType = common.MessageType(binary.LittleEndian.Uint32(rawMsg[4:8]))
	header.MetadataLen = binary.LittleEndian.Uint32(rawMsg[20:24])
	if header.Magic != common.ProtocolMagic() {
		common.LogWarn("ReplyOverloaded: bad magic, dropping")
		return
	}

	// 元数据按头部声明长度截取；长度非法时不解析（解不出来就放弃回包）。
	var metadata []byte
	if header.MetadataLen > 0 &&
		common.ProtocolHeaderSize+int(header.MetadataLen) <= len(rawMsg) {
		metadata = rawMsg[common.ProtocolHeaderSize : common.ProtocolHeaderSize+header.MetadataLen]
	}

	replyErrorTo(clientId, header.MsgType, metadata, common.StatusOverloaded,
		"overloaded: per-connection queue full, retry later", send, "overloaded reply")
}

// DataCallback 是服务器接收 IPC 数据的入口点。它解析
// 协议头，根据消息类型分发到相应的处理器，并
// 返回已消费的字节数（如果需要更多数据则返回 nil）。
func DataCallback(clientId common.ClientId, dataVec []byte, sendDataHandler SendDataHandler) *uint32 {
	common.LogDebug("DataCallback invoked", "client_id", clientId, "data_size", len(dataVec))

	// SendDataHandler 是**具体函数类型**，不是接口。调用方若传 nil，后续直接
	// 调用会 panic。这里统一替换成"发送失败"的占位函数，版本不匹配回复等
	// 路径就能安全地降级为丢弃。
	if sendDataHandler == nil {
		common.LogWarn("DataCallback called with nil send handler; replies will be dropped",
			"client_id", clientId)
		sendDataHandler = func(common.ClientId, []byte) bool { return false }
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

	if header.Magic != common.ProtocolMagic() {
		common.LogWarn("Protocol magic mismatch, expected=TYKE, discarding", "bytes", len(dataVec))
		zero := uint32(0)
		return &zero
	}

	common.LogDebug("Received message", "type", int(header.MsgType),
		"metadata_len", header.MetadataLen, "content_len", header.ContentLen)

	// 版本不兼容时主动回一条 kVersionMismatch 响应，而不是静默丢帧。
	// 判断放在解码之前：decode() 只返回 bool，无法区分"版本不兼容"与"其它失败"。
	if !common.AcceptableProtocolVersion(header.Reserved[0]) {
		common.LogError("Protocol version mismatch, replying kVersionMismatch",
			"peer", header.Reserved[0], "local", common.ProtocolVersion)
		metadata := ""
		if header.MetadataLen > 0 &&
			common.ProtocolHeaderSize+int(header.MetadataLen) <= len(dataVec) {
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
			// 内容类型非法是**调用方错误**：重试同样的字节不会有不同结果，
			// 因此用不可重试的 StatusContentError，让对端直接报错而不是盲重试。
			if contentType, _ := request.GetContent(); !common.IsKnownContentType(contentType) {
				common.LogWarn("Request has unknown content_type, replying StatusContentError",
					"content_type", contentType)
				replyErrorTo(clientId, header.MsgType, rawMetadata(dataVec, header),
					common.StatusContentError,
					"unknown content_type '"+contentType+"': expected text/json/binary",
					sendDataHandler, "content-type reply")
				zero := uint32(0)
				return &zero
			}
			RequestHandler(clientId, request, sendDataHandler)
		} else {
			if used == 0 {
				common.LogWarn("Decode request failed, data incomplete, waiting for more data")
				return nil
			}
			// 元数据已损坏时无法配对 msg_uuid，回包不成立，只能丢弃整帧。
			common.LogWarn("Decode request failed, invalid data, discarding")
			zero := uint32(0)
			return &zero
		}

	case common.MessageTypeRequestAsync, common.MessageTypeRequestAsyncFunc,
		common.MessageTypeRequestAsyncFuture:
		request := NewRequest()
		if DecodeRequest(dataVec, request, &used) {
			common.LogDebug("Processing async request", "route", request.GetRoute(),
				"msg_type", int(header.MsgType))
			if contentType, _ := request.GetContent(); !common.IsKnownContentType(contentType) {
				common.LogWarn("Async request has unknown content_type, replying StatusContentError",
					"content_type", contentType)
				replyErrorTo(clientId, header.MsgType, rawMetadata(dataVec, header),
					common.StatusContentError,
					"unknown content_type '"+contentType+"': expected text/json/binary",
					sendDataHandler, "content-type reply")
				zero := uint32(0)
				return &zero
			}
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

	case common.MessageTypeResponseAsync, common.MessageTypeResponseAsyncFunc,
		common.MessageTypeResponseAsyncFuture:
		response := NewResponse()
		if DecodeResponse(dataVec, response, &used) {
			common.LogDebug("Processing async response", "route", response.GetRoute(),
				"msg_uuid", response.GetMsgUUID())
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

	default:
		common.LogWarn("Unknown message type rejected and discarded (no reply)",
			"type", int(header.MsgType))
		// 未知消息类型：消息头已消费，丢弃整帧并返回 len(dataVec)，
		// 避免 used==0 让调用方误以为"需要更多数据"而等待下一帧。
		discard := uint32(len(dataVec))
		return &discard
	}

	return &used
}

// RequestHandler 处理同步请求。它创建响应、设置
// 超时上下文、通过请求路由器进行分发，并将响应
// 发送回客户端。
func RequestHandler(clientId common.ClientId, request *Request, sendDataHandler SendDataHandler) {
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
	// 把超时上下文交给业务：处理器可通过 request.Context().Done() 感知超时，
	// 主动放弃长任务（与 C++ 侧 request.GetContext() 的语义一致）。
	request.SetContext(ctx)

	// 超时协程与主协程都会访问 response（SetResult / EncodeResponse），
	// 必须保证二者不并发。done 用于通知超时协程"业务已处理完"，
	// timeoutExited 用于等待它真正退出后再由主协程发送响应。
	done := make(chan struct{})
	timeoutExited := make(chan struct{})
	go func() {
		defer close(timeoutExited)
		select {
		case <-ctx.Done():
			response.SetResult(common.StatusTimeout, "timeout")
			if sendResult := response.Send(); !sendResult.HasValue() {
				common.LogError("Send timeout response failed", "error", sendResult.Err)
			}
		case <-done:
		}
	}()

	DispatchRequest(request, response)

	// 先通知超时协程退出，并等它退出（它可能已在写 response），
	// 之后主协程独占 response，不再有并发访问。
	close(done)
	<-timeoutExited

	if !response.IsSent() {
		// 业务未发送响应且未超时：由主协程发送。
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
	// 同同步路径：异步处理器也能通过 request.Context() 感知超时。
	request.SetContext(ctx)

	// 同同步路径：超时协程与主协程不能并发访问 response。
	done := make(chan struct{})
	timeoutExited := make(chan struct{})
	go func() {
		defer close(timeoutExited)
		select {
		case <-ctx.Done():
			response.SetResult(common.StatusTimeout, "timeout")
			if sendResult := response.SendAsync(); !sendResult.HasValue() {
				common.LogError("Send async timeout response failed", "error", sendResult.Err)
			}
		case <-done:
		}
	}()

	DispatchRequest(request, response)

	close(done)
	<-timeoutExited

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
		execFuncEntry(response)
	case common.MessageTypeResponseAsyncFuture:
		setFutureEntry(response)
	default:
		common.LogWarn("Unknown response type", "type", int(response.GetMessageType()))
	}
}
