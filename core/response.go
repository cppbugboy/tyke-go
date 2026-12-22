// Package core implements the Tyke framework kernel.

package core

import (
	"sync"
	"sync/atomic"

	"github.com/cppbugboy/tyke-go/common"
)

// SendDataHandler 是 Response 用于将编码后的数据发送回 IPC 客户端的回调。
type SendDataHandler func(clientId common.ClientId, data []byte) bool

// Response 表示一个 IPC 响应。它支持同步回复（通过 Send）
// 和异步回复（通过 SendAsync）。
type Response struct {
	// mu 保护除 isSend 之外的全部字段。
	//
	// 必要性：请求超时后，框架的超时协程与业务处理器会**并发**访问同一个
	// Response（一个写 timeout 结果，一个写业务结果 / 编码发送）。没有锁时
	// 会构成数据竞争，并可能发出半更新的元数据。isSend 单独用原子量，
	// 因为它是"只能发送一次"的守卫，需要在锁外快速判定。
	mu              sync.Mutex
	protocolHeader  common.ProtocolHeader
	metadata        ResponseMetadata
	content         []byte
	isSend          atomic.Bool
	clientId        common.ClientId
	sendDataHandler SendDataHandler
}

// NewResponse 创建一个新的 Response。
func NewResponse() *Response {
	return &Response{
		protocolHeader: common.ProtocolHeader{Magic: common.ProtocolMagic()},
		metadata:       NewResponseMetadata(),
	}
}

// GetMagic 返回协议魔数 "TYKE"。
func (r *Response) GetMagic() [4]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.protocolHeader.Magic
}

// SetMessageType 设置消息类型，并返回 r 以支持链式调用。
func (r *Response) SetMessageType(msgType common.MessageType) *Response {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.protocolHeader.MsgType = msgType
	return r
}

// GetMessageType 返回消息类型。
func (r *Response) GetMessageType() common.MessageType {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.protocolHeader.MsgType
}

// SetModule 设置模块名，并返回 r 以支持链式调用。
func (r *Response) SetModule(module string) *Response {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.metadata.SetModule(module)
	return r
}

// GetModule 返回模块名。
func (r *Response) GetModule() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.metadata.GetModule()
}

// SetMsgUUID 设置消息 UUID，并返回 r 以支持链式调用。
func (r *Response) SetMsgUUID(msgUuid string) *Response {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.metadata.SetMsgUUID(msgUuid)
	return r
}

// GetMsgUUID 返回消息 UUID。
func (r *Response) GetMsgUUID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.metadata.GetMsgUUID()
}

// SetRoute 设置路由路径，并返回 r 以支持链式调用。
func (r *Response) SetRoute(route string) *Response {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.metadata.SetRoute(route)
	return r
}

// GetRoute 返回路由路径。
func (r *Response) GetRoute() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.metadata.GetRoute()
}

// SetContent 设置内容类型与二进制负载，并返回 r 以支持链式调用。
func (r *Response) SetContent(contentType common.ContentType, content []byte) *Response {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.metadata.SetContentType(common.ContentTypeString(contentType))
	r.content = content
	return r
}

// GetContent 返回内容类型与原始负载；负载不拷贝。
func (r *Response) GetContent() (string, []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.metadata.GetContentType(), r.content
}

// AddMetadata 添加自定义元数据键值对；空 key 会被拒绝。
func (r *Response) AddMetadata(key string, value common.JsonValueHolder) common.BoolResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.metadata.AddMetadata(key, value)
}

// GetMetadata 读取自定义元数据值及是否存在。
func (r *Response) GetMetadata(key string) (common.JsonValueHolder, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.metadata.GetMetadata(key)
}

// SetResult 设置状态码与原因，并返回 r 以支持链式调用。
//
// 参数用 common.StatusCode 而不是 int：状态码是协议的一部分，类型化后
// 编译器能拦住"传错枚举/传裸数字"这类错误（与 C++ 侧 SetResult(StatusCode) 一致）。
func (r *Response) SetResult(status common.StatusCode, reason string) *Response {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.metadata.SetStatus(int(status)).SetReason(reason)
	return r
}

// GetResult 返回状态码与原因。
func (r *Response) GetResult() (common.StatusCode, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return common.StatusCode(r.metadata.GetStatus()), r.metadata.GetReason()
}

func (r *Response) SetTimeout(timeout uint64) *Response {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.metadata.SetTimeout(timeout)
	return r
}

// GetTimeout 获取超时时间（毫秒）。
func (r *Response) GetTimeout() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.metadata.GetTimeout()
}

// SetAsyncUUID 设置异步响应目标 UUID，并返回 r 以支持链式调用。
func (r *Response) SetAsyncUUID(asyncUuid string) *Response {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.metadata.AsyncUUID = asyncUuid
	return r
}

// GetAsyncUUID 返回异步响应目标 UUID。
func (r *Response) GetAsyncUUID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.metadata.AsyncUUID
}

// SetSendDataHandler 设置发送回调，并返回 r 以支持链式调用。
func (r *Response) SetSendDataHandler(handler SendDataHandler) *Response {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sendDataHandler = handler
	return r
}

// SetTopic 设置发布订阅主题名，并返回 r 以支持链式调用。
func (r *Response) SetTopic(topic string) *Response {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.metadata.SetTopic(topic)
	return r
}

// GetTopic 返回发布订阅主题名。
func (r *Response) GetTopic() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.metadata.GetTopic()
}

// SetClientId 设置目标客户端 ID，并返回 r 以支持链式调用。
func (r *Response) SetClientId(clientId common.ClientId) *Response {
	r.mu.Lock()
	defer r.mu.Unlock()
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
	// 整个发送过程持锁：编码读取元数据/内容，必须与并发的 SetResult
	// （超时协程）互斥；同时保证 isSend 的 CAS 与后续编码是一体的。
	r.mu.Lock()
	defer r.mu.Unlock()

	// 注意：以下直接读字段而不是调用 GetRoute()/GetMsgUUID()——
	// 那些 getter 会再次加 r.mu，形成自死锁。
	msgUuid := r.metadata.GetMsgUUID()
	common.LogDebug("Send", "route", r.metadata.GetRoute(), "msg_uuid", msgUuid)
	if !r.isSend.CompareAndSwap(false, true) {
		common.LogWarn("Response already sent", "msg_uuid", msgUuid)
		return common.ErrBool("response already sent")
	}
	if r.sendDataHandler == nil {
		common.LogError("Send data handler is not set", "msg_uuid", msgUuid)
		r.isSend.Store(false)
		return common.ErrBool("send data handler is not set")
	}
	r.metadata.SetTimestamp(common.GenerateTimestamp())
	dataVec, err := encodeResponseLocked(r)
	if err != nil {
		common.LogError("Encode response failed", "error", err)
		r.isSend.Store(false)
		return common.ErrBool("encode response failed")
	}
	if !r.sendDataHandler(r.clientId, dataVec) {
		common.LogError("Send data handler failed", "msg_uuid", msgUuid)
		r.isSend.Store(false)
		return common.ErrBool("send data handler failed")
	}
	common.LogDebug("Response sent successfully", "msg_uuid", msgUuid)
	return common.OkBool(true)
}

// SendAsync 通过 IPC 异步地将响应发送到异步 UUID。
// 用于发后即忘的异步响应模式。
func (r *Response) SendAsync() common.BoolResult {
	// 同 Send：整段持锁，避免与超时协程并发改写元数据。
	r.mu.Lock()
	defer r.mu.Unlock()

	msgUuid := r.metadata.GetMsgUUID()
	common.LogDebug("SendAsync", "route", r.metadata.GetRoute(), "msg_uuid", msgUuid, "asyncUuid", r.metadata.AsyncUUID)
	if !r.isSend.CompareAndSwap(false, true) {
		common.LogWarn("Response already sent", "msg_uuid", msgUuid)
		return common.ErrBool("response already sent")
	}
	r.metadata.SetTimestamp(common.GenerateTimestamp())
	dataVec, err := encodeResponseLocked(r)
	if err != nil {
		common.LogError("Encode response failed", "error", err)
		r.isSend.Store(false)
		return common.ErrBool("encode response failed")
	}
	sendResult := GetTransceiver().SendAsync(r.metadata.AsyncUUID, dataVec, uint32(common.DefaultTimeoutMs))
	if !sendResult.HasValue() {
		common.LogError("Send async failed", "error", sendResult.Err)
		r.isSend.Store(false)
		return common.ErrBool("send async failed: " + sendResult.Err)
	}
	common.LogDebug("Async response sent successfully", "msg_uuid", msgUuid)
	return common.OkBool(true)
}
