// Package core implements the Tyke framework kernel.
//
// This file defines Request: the IPC request object supporting sync send (Send),
// fire-and-forget (SendAsync), callback (SendAsyncWithFunc), Future
// (SendAsyncWithFuture), and pub/sub (Subscribe/Unsubscribe/PublishContent).
// After the R2 refactor instances are constructed via NewRequest() and managed
// by the GC (no object pool).

package core

import (
	"fmt"

	"tyke-go/common"
	"tyke-go/component"
	"tyke-go/ipc"
)

// Request 表示一个 IPC 请求，支持同步和异步
// 发送模式（发后即忘、回调、Future）。
//
// R2 重构：不再使用对象池。Go 的 GC 对短生命周期对象开销极低，
// 手动 Acquire/Release 只带来所有权追踪负担与 double-release 风险
// （见 CODE_REVIEW_REPORT G2）。新代码直接 NewRequest()，用完即弃。
type Request struct {
	protocolHeader common.ProtocolHeader
	metadata       RequestMetadata
	content        []byte
	context        component.Context
}

// NewRequest 创建一个新的 Request。
func NewRequest() *Request {
	return &Request{
		protocolHeader: common.ProtocolHeader{Magic: common.ProtocolMagic},
		metadata:       NewRequestMetadata(),
	}
}

// Reset 将 Request 恢复为零值状态。
func (r *Request) Reset() {
	r.protocolHeader = common.ProtocolHeader{Magic: common.ProtocolMagic}
	r.metadata = NewRequestMetadata()
	r.content = nil
	// 必须释放 context：若保留旧上下文，旧 TimerContext 引用无法释放
	// （定时器残留），且新请求 GetContext() 会拿到上一条请求的上下文（状态污染）。
	r.context = nil
}

func (r *Request) GetMagic() [4]byte {
	return r.protocolHeader.Magic
}

func (r *Request) GetMessageType() common.MessageType {
	return r.protocolHeader.MsgType
}

func (r *Request) SetContent(contentType common.ContentType, content []byte) *Request {
	r.metadata.SetContentType(common.ContentTypeMap[contentType])
	r.content = content
	return r
}

func (r *Request) GetContent() (string, []byte) {
	return r.metadata.GetContentType(), r.content
}

func (r *Request) SetModule(module string) *Request {
	r.metadata.SetModule(module)
	return r
}

func (r *Request) GetModule() string {
	return r.metadata.GetModule()
}

func (r *Request) SetRoute(route string) *Request {
	r.metadata.SetRoute(route)
	return r
}

func (r *Request) GetRoute() string {
	return r.metadata.GetRoute()
}

func (r *Request) GetMsgUUID() string {
	return r.metadata.GetMsgUUID()
}

func (r *Request) SetAsyncUUID(asyncUuid string) *Request {
	r.metadata.SetAsyncUUID(asyncUuid)
	return r
}

func (r *Request) GetAsyncUUID() string {
	return r.metadata.GetAsyncUUID()
}

func (r *Request) AddMetadata(key string, value common.JsonValueHolder) common.BoolResult {
	return r.metadata.AddMetadata(key, value)
}

func (r *Request) GetMetadata(key string) (common.JsonValueHolder, bool) {
	return r.metadata.GetMetadata(key)
}

func (r *Request) SetTimeout(timeout uint64) *Request {
	r.metadata.SetTimeout(timeout)
	return r
}

func (r *Request) GetTimeout() uint64 {
	return r.metadata.GetTimeout()
}

func (r *Request) SetTopic(topic string) *Request {
	r.metadata.SetTopic(topic)
	return r
}

func (r *Request) GetTopic() string {
	return r.metadata.GetTopic()
}

func (r *Request) SetContext(ctx component.Context) *Request {
	r.context = ctx
	return r
}

func (r *Request) GetContext() component.Context {
	return r.context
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
	r.metadata.SetMsgUUID(common.GenerateUUID()).SetTimestamp(common.GenerateTimestamp())

	dataVec, err := EncodeRequest(r)
	if err != nil {
		common.LogError("Encode request failed", "error", err)
		return common.ErrBool("encode request failed")
	}

	sendResult := ipc.IPCClientSend(sendUuid, dataVec, func(recvData []byte) bool {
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
	// 预生成消息 UUID 并先注册回调，再发送。encodeAndSend 检测到已预设 UUID 时
	// 不会覆盖，因此发送所用 UUID 与注册条目严格一致；同时避免响应先于注册到达
	// 而被 stub 判定未找到条目而丢弃（X-1，与 C++ 端修复对齐）。
	r.metadata.SetMsgUUID(common.GenerateUUID())
	RequestStubAddFunc(r.metadata.GetMsgUUID(), fn, tm)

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
	// 确保发送所用 UUID 与 future 条目一致，且响应先于注册到达时不会丢（X-1）。
	r.metadata.SetMsgUUID(common.GenerateUUID())
	ch := make(chan *Response, 1)
	RequestStubAddFuture(r.metadata.GetMsgUUID(), ch, tm)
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
	r.metadata.SetMsgUUID(common.GenerateUUID()).SetTimestamp(common.GenerateTimestamp())

	var response Response
	dataVec, err := EncodeRequest(r)
	if err != nil {
		common.LogError("Encode subscribe request failed", "error", err)
		return common.ErrBool("encode subscribe request failed")
	}
	sendResult := ipc.IPCClientSend(serverUuid, dataVec, func(recvData []byte) bool {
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
	r.metadata.SetMsgUUID(common.GenerateUUID()).SetTimestamp(common.GenerateTimestamp())

	var response Response
	dataVec, err := EncodeRequest(r)
	if err != nil {
		common.LogError("Encode unsubscribe request failed", "error", err)
		return common.ErrBool("encode unsubscribe request failed")
	}
	sendResult := ipc.IPCClientSend(serverUuid, dataVec, func(recvData []byte) bool {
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
	// UUID 与注册条目的 UUID 严格一致，避免先发后注册竞态丢响应（X-1）。
	if r.metadata.GetMsgUUID() == "" {
		r.metadata.SetMsgUUID(common.GenerateUUID())
	}
	r.metadata.SetTimestamp(common.GenerateTimestamp())

	dataVec, err := EncodeRequest(r)
	if err != nil {
		common.LogError("Encode request failed", "error", err)
		return common.ErrBool("encode request failed")
	}

	sendResult := ipc.IPCClientSendAsync(sendUuid, dataVec, tm)
	if !sendResult.HasValue() {
		common.LogError("Send request failed", "error", sendResult.Err)
		return common.ErrBool("send request failed: " + sendResult.Err)
	}

	common.LogDebug("Request sent successfully", "msg_uuid", r.GetMsgUUID())
	return common.OkBool(true)
}
