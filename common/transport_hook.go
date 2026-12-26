// Package common 提供共享类型定义。
//
// 本文件把"连接标识"与"传输钩子"这两个**跨层词汇**收敛到 common：
// core 的公开 API 只要用到它们，就不必 import ipc（也就不会把传输层实现
// 拖进业务层的依赖图）。与 C++ 侧 `tyke/common/conn_id.h` +
// `tyke/common/transport_hook.h` 一一对应。
package common

// ClientId 唯一标识一条已建立的连接，由服务端在 accept 时分配。
//
// 为什么放在 common：协议层、传输层、业务层都要用，它属于"跨层词汇"。
// ipc 包通过类型别名（`type ClientId = common.ClientId`）保持既有 API 不变。
type ClientId uint64

// ByteRecvCallback 是"收到一段逻辑消息字节"的回调：返回 true 表示已拿到
// 想要的响应，可以停止读取。
type ByteRecvCallback = func(data []byte) bool

// 传输钩子：由 ipc 包在 init 时填入实现（见 ipc/transport_hook.go）。
//
// 依赖方向是单向的：
//
//	core ──调用──▶ common 的变量  ◀──赋值── ipc(传输层)
//
// 这样 core 的实现文件不需要 import ipc。未链接传输实现时这些变量为 nil，
// 调用方必须走下面的 Safe* 包装（返回零值/失败），而不是直接解引用。
var (
	// TransportSendBytes 同步发送协议字节并等待响应（回调返回 true 停止）。
	TransportSendBytes func(serverName string, request []byte, callback ByteRecvCallback, timeoutMs uint32) BoolResult
	// TransportSendBytesAsync 异步即发即弃发送。
	TransportSendBytesAsync func(serverName string, request []byte, timeoutMs uint32) BoolResult
	// TransportSendBatch 把多条逻辑消息作为一整条批量帧发出（一次 write）。
	TransportSendBatch func(serverName string, msgs [][]byte, timeoutMs uint32) BoolResult
	// TransportConnectedClients 读取当前已建立连接数。
	TransportConnectedClients func() int64
	// TransportWakeDeferredDispatch 尝试重新投递一条因协程池满/停止而被推迟的
	// 排空任务（单次 O(1)）。由组件协程池每完成一个任务调用，不得阻塞。
	TransportWakeDeferredDispatch func()
)

// SafeTransportConnectedClients 读取连接数；未链接传输实现时返回 0。
func SafeTransportConnectedClients() int64 {
	if TransportConnectedClients == nil {
		return 0
	}
	return TransportConnectedClients()
}

// SafeTransportWakeDeferredDispatch 是 TransportWakeDeferredDispatch 的 nil 安全包装。
func SafeTransportWakeDeferredDispatch() {
	if TransportWakeDeferredDispatch != nil {
		TransportWakeDeferredDispatch()
	}
}

// SafeTransportSendBytes 是 TransportSendBytes 的 nil 安全包装。
func SafeTransportSendBytes(serverName string, request []byte, callback ByteRecvCallback, timeoutMs uint32) BoolResult {
	if TransportSendBytes == nil {
		return ErrBool("transport not linked: SendBytes unavailable")
	}
	return TransportSendBytes(serverName, request, callback, timeoutMs)
}

// SafeTransportSendBytesAsync 是 TransportSendBytesAsync 的 nil 安全包装。
func SafeTransportSendBytesAsync(serverName string, request []byte, timeoutMs uint32) BoolResult {
	if TransportSendBytesAsync == nil {
		return ErrBool("transport not linked: SendBytesAsync unavailable")
	}
	return TransportSendBytesAsync(serverName, request, timeoutMs)
}

// SafeTransportSendBatch 是 TransportSendBatch 的 nil 安全包装。
func SafeTransportSendBatch(serverName string, msgs [][]byte, timeoutMs uint32) BoolResult {
	if TransportSendBatch == nil {
		return ErrBool("transport not linked: SendBatch unavailable")
	}
	return TransportSendBatch(serverName, msgs, timeoutMs)
}
