// Package core implements the Tyke framework kernel.

package core

import (
	"sync/atomic"

	"tyke-go/common"
	"tyke-go/ipc"
)

// SendDataHandler 是 Response 用于将编码后的数据发送回 IPC 客户端的回调。
type SendDataHandler func(clientId ipc.ClientId, data []byte) bool

// Response 表示一个 IPC 响应。它支持同步回复（通过 Send）
// 和异步回复（通过 SendAsync）。
type Response struct {
	protocolHeader  common.ProtocolHeader
	metadata        ResponseMetadata
	content         []byte
	isSend          atomic.Bool
	clientId        ipc.ClientId
	sendDataHandler SendDataHandler
}

// NewResponse 创建一个新的 Response。
func NewResponse() *Response {
	return &Response{
		protocolHeader: common.ProtocolHeader{Magic: common.ProtocolMagic},
		metadata:       NewResponseMetadata(),
	}
}

// GetMagic 返回协议魔数 "TYKE"。
func (r *Response) GetMagic() [4]byte {
	return r.protocolHeader.Magic
}

// SetMessageType 设置消息类型，并返回 r 以支持链式调用。
func (r *Response) SetMessageType(msgType common.MessageType) *Response {
	r.protocolHeader.MsgType = msgType
	return r
}

// GetMessageType 返回消息类型。
func (r *Response) GetMessageType() common.MessageType {
	return r.protocolHeader.MsgType
}

// SetModule 设置模块名，并返回 r 以支持链式调用。
func (r *Response) SetModule(module string) *Response {
	r.metadata.SetModule(module)
	return r
}

// GetModule 返回模块名。
func (r *Response) GetModule() string {
	return r.metadata.GetModule()
}

// SetMsgUUID 设置消息 UUID，并返回 r 以支持链式调用。
func (r *Response) SetMsgUUID(msgUuid string) *Response {
	r.metadata.SetMsgUUID(msgUuid)
	return r
}

// GetMsgUUID 返回消息 UUID。
func (r *Response) GetMsgUUID() string {
	return r.metadata.GetMsgUUID()
}

// SetRoute 设置路由路径，并返回 r 以支持链式调用。
func (r *Response) SetRoute(route string) *Response {
	r.metadata.SetRoute(route)
	return r
}

// GetRoute 返回路由路径。
func (r *Response) GetRoute() string {
	return r.metadata.GetRoute()
}

// SetContent 设置内容类型与二进制负载，并返回 r 以支持链式调用。
func (r *Response) SetContent(contentType common.ContentType, content []byte) *Response {
	r.metadata.SetContentType(common.ContentTypeMap[contentType])
	r.content = content
	return r
}

// GetContent 返回内容类型与原始负载；负载不拷贝。
func (r *Response) GetContent() (string, []byte) {
	return r.metadata.GetContentType(), r.content
}

// AddMetadata 添加自定义元数据键值对；空 key 会被拒绝。
func (r *Response) AddMetadata(key string, value common.JsonValueHolder) common.BoolResult {
	return r.metadata.AddMetadata(key, value)
}

// GetMetadata 读取自定义元数据值及是否存在。
func (r *Response) GetMetadata(key string) (common.JsonValueHolder, bool) {
	return r.metadata.GetMetadata(key)
}

// SetResult 设置状态码与原因，并返回 r 以支持链式调用。
func (r *Response) SetResult(status int, reason string) *Response {
	r.metadata.SetStatus(status).SetReason(reason)
	return r
}

// GetResult 返回状态码与原因。
func (r *Response) GetResult() (int, string) {
	return r.metadata.GetStatus(), r.metadata.GetReason()
}

func (r *Response) SetTimeout(timeout uint64) *Response {
	r.metadata.SetTimeout(timeout)
	return r
}

// GetTimeout 获取超时时间（毫秒）。
func (r *Response) GetTimeout() uint64 {
	return r.metadata.GetTimeout()
}

// SetAsyncUUID 设置异步响应目标 UUID，并返回 r 以支持链式调用。
func (r *Response) SetAsyncUUID(asyncUuid string) *Response {
	r.metadata.AsyncUUID = asyncUuid
	return r
}

// GetAsyncUUID 返回异步响应目标 UUID。
func (r *Response) GetAsyncUUID() string {
	return r.metadata.AsyncUUID
}

// SetSendDataHandler 设置发送回调，并返回 r 以支持链式调用。
func (r *Response) SetSendDataHandler(handler SendDataHandler) *Response {
	r.sendDataHandler = handler
	return r
}

// SetTopic 设置发布订阅主题名，并返回 r 以支持链式调用。
func (r *Response) SetTopic(topic string) *Response {
	r.metadata.SetTopic(topic)
	return r
}

// GetTopic 返回发布订阅主题名。
func (r *Response) GetTopic() string {
	return r.metadata.GetTopic()
}

// SetClientId 设置目标客户端 ID，并返回 r 以支持链式调用。
func (r *Response) SetClientId(clientId ipc.ClientId) *Response {
	r.clientId = clientId
	return r
}

// IsSent 返回该响应是否已成功发送（原子读取）。
func (r *Response) IsSent() bool {
	return r.isSend.Load()
}

// Send 使用配置的 sendDataHandler 同步地将响应发送回原始客户端。
// 如果响应已发送过或编码/传输失败则返回错误。
func (r *Response) Send() common.BoolResult {
	common.LogDebug("Send", "route", r.GetRoute(), "msg_uuid", r.GetMsgUUID())
	if !r.isSend.CompareAndSwap(false, true) {
		common.LogWarn("Response already sent", "msg_uuid", r.GetMsgUUID())
		return common.ErrBool("response already sent")
	}
	if r.sendDataHandler == nil {
		common.LogError("Send data handler is not set", "msg_uuid", r.GetMsgUUID())
		r.isSend.Store(false)
		return common.ErrBool("send data handler is not set")
	}
	r.metadata.SetTimestamp(common.GenerateTimestamp())
	dataVec, err := EncodeResponse(r)
	if err != nil {
		common.LogError("Encode response failed", "error", err)
		r.isSend.Store(false)
		return common.ErrBool("encode response failed")
	}
	if !r.sendDataHandler(r.clientId, dataVec) {
		common.LogError("Send data handler failed", "msg_uuid", r.GetMsgUUID())
		r.isSend.Store(false)
		return common.ErrBool("send data handler failed")
	}
	common.LogDebug("Response sent successfully", "msg_uuid", r.GetMsgUUID())
	return common.OkBool(true)
}

// SendAsync 通过 IPC 异步地将响应发送到异步 UUID。
// 用于发后即忘的异步响应模式。
func (r *Response) SendAsync() common.BoolResult {
	common.LogDebug("SendAsync", "route", r.GetRoute(), "msg_uuid", r.GetMsgUUID(), "asyncUuid", r.metadata.AsyncUUID)
	if !r.isSend.CompareAndSwap(false, true) {
		common.LogWarn("Response already sent", "msg_uuid", r.GetMsgUUID())
		return common.ErrBool("response already sent")
	}
	r.metadata.SetTimestamp(common.GenerateTimestamp())
	dataVec, err := EncodeResponse(r)
	if err != nil {
		common.LogError("Encode response failed", "error", err)
		r.isSend.Store(false)
		return common.ErrBool("encode response failed")
	}
	sendResult := ipc.IPCClientSendAsync(r.metadata.AsyncUUID, dataVec)
	if !sendResult.HasValue() {
		common.LogError("Send async failed", "error", sendResult.Err)
		r.isSend.Store(false)
		return common.ErrBool("send async failed: " + sendResult.Err)
	}
	common.LogDebug("Async response sent successfully", "msg_uuid", r.GetMsgUUID())
	return common.OkBool(true)
}
