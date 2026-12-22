// Package core implements the Tyke framework kernel.

package core

import (
	"context"
	"fmt"

	"github.com/cppbugboy/tyke-go/common"
)

// Request 表示一个 IPC 请求，支持同步和异步
// 发送模式（发后即忘、回调、Future）。
type Request struct {
	protocolHeader common.ProtocolHeader
	metadata       RequestMetadata
	content        []byte
	// ctx 是服务端处理该请求时的上下文，带超时/取消信号。
	// 客户端侧构造的 Request 为 nil，Context() 会回落到 Background()。
	ctx context.Context
}

// NewRequest 创建一个新的 Request。
func NewRequest() *Request {
	return &Request{
		protocolHeader: common.ProtocolHeader{Magic: common.ProtocolMagic()},
		metadata:       NewRequestMetadata(),
	}
}

// Context 返回该请求的处理上下文。
//
// 服务端处理器里，它带请求元数据中声明的超时；超时后 Done() 关闭、Err()
// 为 context.DeadlineExceeded。客户端侧构造的请求、或未进入处理链的请求
// 没有上下文，此时返回 context.Background()（永不为 nil）。
//
// 业务可以用它主动放弃长任务：
//
//	select {
//	case <-request.Context().Done():
//	    return // 已超时/取消，不再继续
//	default:
//	}
func (r *Request) Context() context.Context {
	if r.ctx == nil {
		return context.Background()
	}
	return r.ctx
}

// SetContext 绑定该请求的处理上下文（由框架在分发前调用）。
// 传 nil 等价于清除上下文。
func (r *Request) SetContext(ctx context.Context) *Request {
	r.ctx = ctx
	return r
}

// GetMagic 返回协议魔数 "TYKE"。
func (r *Request) GetMagic() [4]byte {
	return r.protocolHeader.Magic
}

// GetMessageType 返回当前请求的消息类型（同步请求/异步/订阅等）。
func (r *Request) GetMessageType() common.MessageType {
	return r.protocolHeader.MsgType
}

// SetMessageType 设置消息类型
func (r *Request) SetMessageType(msgType common.MessageType) *Request {
	r.protocolHeader.MsgType = msgType
	return r
}

// SetContent 设置内容类型与二进制负载，并返回 r 以支持链式调用。
func (r *Request) SetContent(contentType common.ContentType, content []byte) *Request {
	r.metadata.SetContentType(common.ContentTypeString(contentType))
	r.content = content
	return r
}

// GetContent 返回内容类型与原始负载；负载不拷贝，调用方不应修改其内容。
func (r *Request) GetContent() (string, []byte) {
	return r.metadata.GetContentType(), r.content
}

// SetModule 设置模块名，并返回 r 以支持链式调用。
func (r *Request) SetModule(module string) *Request {
	r.metadata.SetModule(module)
	return r
}

// GetModule 返回模块名。
func (r *Request) GetModule() string {
	return r.metadata.GetModule()
}

// SetRoute 设置路由路径，并返回 r 以支持链式调用。
func (r *Request) SetRoute(route string) *Request {
	r.metadata.SetRoute(route)
	return r
}

// GetRoute 返回路由路径。
func (r *Request) GetRoute() string {
	return r.metadata.GetRoute()
}

// GetMsgUUID 返回消息 UUID；首次发送前可能为空。
func (r *Request) GetMsgUUID() string {
	return r.metadata.GetMsgUUID()
}

// SetMsgUUID 设置消息 UUID
//
// 有了它，调用方可以先确定 UUID 再注册存根，从而消除"先发送后注册"
// 的竞态——这正是 C++ 侧 Request::SetMsgUuid 存在的理由。
// 传空串等价于"清除"，下一次发送时会重新生成。
func (r *Request) SetMsgUUID(msgUuid string) *Request {
	r.metadata.SetMsgUUID(msgUuid)
	return r
}

// SetAsyncUUID 设置异步回调目标 UUID，并返回 r 以支持链式调用。
func (r *Request) SetAsyncUUID(asyncUuid string) *Request {
	r.metadata.SetAsyncUUID(asyncUuid)
	return r
}

// GetAsyncUUID 返回异步回调目标 UUID。
func (r *Request) GetAsyncUUID() string {
	return r.metadata.GetAsyncUUID()
}

// AddMetadata 添加自定义元数据键值对；空 key 会被拒绝。
func (r *Request) AddMetadata(key string, value common.JsonValueHolder) common.BoolResult {
	return r.metadata.AddMetadata(key, value)
}

// GetMetadata 读取自定义元数据值及是否存在。
func (r *Request) GetMetadata(key string) (common.JsonValueHolder, bool) {
	return r.metadata.GetMetadata(key)
}

// SetTimeout 设置超时提示（毫秒），并返回 r 以支持链式调用。
func (r *Request) SetTimeout(timeout uint64) *Request {
	r.metadata.SetTimeout(timeout)
	return r
}

// GetTimeout 返回超时提示（毫秒）。
func (r *Request) GetTimeout() uint64 {
	return r.metadata.GetTimeout()
}

// SetTopic 设置发布订阅主题名，并返回 r 以支持链式调用。
func (r *Request) SetTopic(topic string) *Request {
	r.metadata.SetTopic(topic)
	return r
}

// GetTopic 返回发布订阅主题名。
func (r *Request) GetTopic() string {
	return r.metadata.GetTopic()
}

// applyDefaultModule 在请求未显式设置 module 时填入进程级默认值。
func (r *Request) applyDefaultModule() {
	if r.metadata.GetModule() == "" {
		if module := common.GetModuleName(); module != "" {
			r.metadata.SetModule(module)
		}
	}
}

// Send 向指定的 UUID 发送同步请求，并阻塞直到收到响应
// 或超时到期。解码后的响应写入提供的 Response 指针中。
func (r *Request) Send(sendUuid string, response *Response, timeoutMs ...uint32) common.BoolResult {
	tm := uint32(common.DefaultTimeoutMs)
	if len(timeoutMs) > 0 {
		tm = timeoutMs[0]
	}
	common.LogDebug("Send", "send_uuid", sendUuid, "route", r.GetRoute(), "timeout", tm)

	r.metadata.SetTimeout(uint64(tm))
	r.protocolHeader.MsgType = common.MessageTypeRequest
	// 与异步路径一致：仅在未预设 UUID 时生成，让调用方能预先确定 UUID
	// 做关联（SetMsgUUID 的注释承诺了这一点）。时间戳仍每次刷新。
	if r.metadata.GetMsgUUID() == "" {
		r.metadata.SetMsgUUID(common.GenerateUUID())
	}
	r.metadata.SetTimestamp(common.GenerateTimestamp())

	r.applyDefaultModule()
	dataVec, err := EncodeRequest(r)
	if err != nil {
		common.LogError("Encode request failed", "error", err)
		return common.ErrBool("encode request failed")
	}

	sendResult := GetTransceiver().Send(sendUuid, dataVec, func(recvData []byte) bool {
		var dataSize uint32
		decodeResult := DecodeResponse(recvData, response, &dataSize)
		return decodeResult
	}, tm)
	if !sendResult.HasValue() {
		common.LogError("Send request failed", "error", sendResult.Err)
		return common.ErrBool("send request failed: " + sendResult.Err)
	}

	common.LogDebug("Sync request completed", "msg_uuid", r.GetMsgUUID())
	return common.OkBool(true)
}

// SendAsync 发送一个发后即忘的异步请求。响应到达时
// 由服务器的 ResponseRouter 进行分发。
func (r *Request) SendAsync(sendUuid string, timeoutMs ...uint32) common.BoolResult {
	return r.encodeAndSend(sendUuid, common.MessageTypeRequestAsync, timeoutMs...)
}

// SendAsyncWithFunc 发送一个异步请求并注册一个回调函数，
// 该回调在响应到达时被调用。回调在请求存根表中跟踪，
// 并在过期时清理。
func (r *Request) SendAsyncWithFunc(sendUuid string, fn func(*Response), timeoutMs ...uint32) common.BoolResult {
	tm := uint32(common.DefaultTimeoutMs)
	if len(timeoutMs) > 0 {
		tm = timeoutMs[0]
	}
	common.LogDebug("SendAsyncWithFunc", "send_uuid", sendUuid, "route", r.GetRoute(), "timeout", tm)
	r.metadata.SetMsgUUID(common.GenerateUUID())
	RequestStubAddFunc(r.metadata.GetMsgUUID(), fn, tm, NoOwner)

	result := r.encodeAndSend(sendUuid, common.MessageTypeRequestAsyncFunc, timeoutMs...)
	if !result.HasValue() {
		// 发送失败：清理已注册的回调，避免残留条目直到超时。
		RequestStubDeleteFunc(r.metadata.GetMsgUUID())
		return result
	}
	common.LogDebug("Async callback registered", "msg_uuid", r.GetMsgUUID())
	return result
}

// SendAsyncWithFuture 发送一个异步请求并返回一个 ResponseFuture，
// 可用于阻塞直到响应到达。Future 在请求存根表中跟踪，
// 如果服务器未及时回复，将收到一个超时响应。
func (r *Request) SendAsyncWithFuture(sendUuid string, timeoutMs ...uint32) (ResponseFuture, error) {
	tm := uint32(common.DefaultTimeoutMs)
	if len(timeoutMs) > 0 {
		tm = timeoutMs[0]
	}
	common.LogDebug("SendAsyncWithFuture", "send_uuid", sendUuid, "route", r.GetRoute(), "timeout", tm)
	// 与 SendAsyncWithFunc 同理：预生成 UUID、先注册 future，再发送。
	// 确保发送所用 UUID 与 future 条目一致，且响应先于注册到达时不会丢。
	r.metadata.SetMsgUUID(common.GenerateUUID())
	ch := make(chan *Response, 1)
	RequestStubAddFuture(r.metadata.GetMsgUUID(), ch, tm, NoOwner)
	future := NewResponseFuture(r.metadata.GetMsgUUID(), ch)

	result := r.encodeAndSend(sendUuid, common.MessageTypeRequestAsyncFuture, timeoutMs...)
	if !result.HasValue() {
		// 发送失败：删除已注册的 future 条目，避免残留占用 stub 表。
		RequestStubDeleteFuture(r.metadata.GetMsgUUID())
		return ResponseFuture{}, fmt.Errorf("%s", result.Err)
	}
	common.LogDebug("Future registered", "msg_uuid", r.GetMsgUUID())
	return future, nil
}

// Subscribe 订阅主题。发送一条 MessageTypeSubscribe 请求并阻塞等待服务端确认。
// listenerUuid 是订阅方自己的监听器 UUID，服务端将事件推送到该地址。
func (r *Request) Subscribe(serverUuid, listenerUuid, topic string, timeoutMs ...uint32) common.BoolResult {
	tm := uint32(common.DefaultTimeoutMs)
	if len(timeoutMs) > 0 {
		tm = timeoutMs[0]
	}
	common.LogDebug("Subscribe", "server_uuid", serverUuid, "listener_uuid", listenerUuid, "topic", topic, "timeout", tm)
	r.metadata.SetTimeout(uint64(tm)).SetTopic(topic).SetAsyncUUID(listenerUuid)
	r.protocolHeader.MsgType = common.MessageTypeSubscribe
	if r.metadata.GetMsgUUID() == "" {
		r.metadata.SetMsgUUID(common.GenerateUUID())
	}
	r.metadata.SetTimestamp(common.GenerateTimestamp())

	var response Response
	r.applyDefaultModule()
	dataVec, err := EncodeRequest(r)
	if err != nil {
		common.LogError("Encode subscribe request failed", "error", err)
		return common.ErrBool("encode subscribe request failed")
	}
	sendResult := GetTransceiver().Send(serverUuid, dataVec, func(recvData []byte) bool {
		var dataSize uint32
		return DecodeResponse(recvData, &response, &dataSize)
	}, tm)
	if !sendResult.HasValue() {
		common.LogError("Subscribe request failed", "error", sendResult.Err)
		return common.ErrBool("subscribe failed: " + sendResult.Err)
	}
	common.LogDebug("Subscribe completed", "topic", topic)
	return common.OkBool(true)
}

// Unsubscribe 取消订阅主题。发送一条 MessageTypeUnsubscribe 请求并阻塞等待服务端确认。
// listenerUuid 是订阅方自己的监听器 UUID（与订阅时一致）。
func (r *Request) Unsubscribe(serverUuid, listenerUuid, topic string, timeoutMs ...uint32) common.BoolResult {
	tm := uint32(common.DefaultTimeoutMs)
	if len(timeoutMs) > 0 {
		tm = timeoutMs[0]
	}
	common.LogDebug("Unsubscribe", "server_uuid", serverUuid, "listener_uuid", listenerUuid, "topic", topic, "timeout", tm)
	r.metadata.SetTimeout(uint64(tm)).SetTopic(topic).SetAsyncUUID(listenerUuid)
	r.protocolHeader.MsgType = common.MessageTypeUnsubscribe
	if r.metadata.GetMsgUUID() == "" {
		r.metadata.SetMsgUUID(common.GenerateUUID())
	}
	r.metadata.SetTimestamp(common.GenerateTimestamp())

	var response Response
	r.applyDefaultModule()
	dataVec, err := EncodeRequest(r)
	if err != nil {
		common.LogError("Encode unsubscribe request failed", "error", err)
		return common.ErrBool("encode unsubscribe request failed")
	}
	sendResult := GetTransceiver().Send(serverUuid, dataVec, func(recvData []byte) bool {
		var dataSize uint32
		return DecodeResponse(recvData, &response, &dataSize)
	}, tm)
	if !sendResult.HasValue() {
		common.LogError("Unsubscribe request failed", "error", sendResult.Err)
		return common.ErrBool("unsubscribe failed: " + sendResult.Err)
	}
	common.LogDebug("Unsubscribe completed", "topic", topic)
	return common.OkBool(true)
}

// PublishContent 向主题发布内容（即发即弃，服务端广播给订阅者）。
func (r *Request) PublishContent(serverUuid, topic string, contentType common.ContentType, content []byte, timeoutMs ...uint32) common.BoolResult {
	common.LogDebug("PublishContent", "server_uuid", serverUuid, "topic", topic, "content_size", len(content))
	r.SetTopic(topic)
	r.SetContent(contentType, content)
	return r.encodeAndSend(serverUuid, common.MessageTypePublish, timeoutMs...)
}

// encodeAndSend 将请求编码为传输格式并通过 IPC 发送。
// 被所有 send 方法内部使用。
func (r *Request) encodeAndSend(sendUuid string, msgType common.MessageType, timeoutMs ...uint32) common.BoolResult {
	tm := uint32(common.DefaultTimeoutMs)
	if len(timeoutMs) > 0 {
		tm = timeoutMs[0]
	}
	common.LogDebug("EncodeAndSend", "send_uuid", sendUuid, "route", r.GetRoute(), "msg_type", int(msgType), "timeout", tm)
	r.metadata.SetTimeout(uint64(tm))
	r.protocolHeader.MsgType = msgType
	// 仅在未预设消息 UUID 时生成新 UUID（时间戳始终刷新）。
	// 异步回调/Future 路径会预先设置 UUID 并先注册 stub，保证发送所用
	// UUID 与注册条目的 UUID 严格一致，避免先发后注册的竞态导致响应丢失。
	if r.metadata.GetMsgUUID() == "" {
		r.metadata.SetMsgUUID(common.GenerateUUID())
	}
	r.metadata.SetTimestamp(common.GenerateTimestamp())

	r.applyDefaultModule()
	dataVec, err := EncodeRequest(r)
	if err != nil {
		common.LogError("Encode request failed", "error", err)
		return common.ErrBool("encode request failed")
	}

	sendResult := GetTransceiver().SendAsync(sendUuid, dataVec, tm)
	if !sendResult.HasValue() {
		common.LogError("Send request failed", "error", sendResult.Err)
		return common.ErrBool("send request failed: " + sendResult.Err)
	}

	common.LogDebug("Request sent successfully", "msg_uuid", r.GetMsgUUID())
	return common.OkBool(true)
}
