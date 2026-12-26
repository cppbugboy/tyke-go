// Package ipc provides an inter-process communication layer.
//
// This file defines the platform-agnostic interfaces that platform-specific
// implementations must satisfy: ClientConnection and Server.
package ipc

import "github.com/cppbugboy/tyke-go/common"

// ClientConnection is the interface for platform-specific client connections.
type ClientConnection interface {
	Connect(serverName string, timeoutMs uint32) common.BoolResult
	Write(data []byte, timeoutMs uint32) common.BoolResult
	// WriteFrame 写入一段已构建好的传输帧字节（不再包装为数据帧）。
	// 用于批量帧等已有帧格式的原始传输，避免 Write 的再封帧。
	WriteFrame(frame []byte, timeoutMs uint32) common.BoolResult
	// ReadLoop 读取并分发消息。返回值带结束原因，与 C++ 侧同构。
	//
	// 半帧（已收到但未拼完整的字节）与分片重组进度**跨调用保留**：一次
	// 读超时返回后再次进入 ReadLoop 必须能接着上次的位置继续，否则跨读
	// 边界的大消息会被误判为"分片乱序"并断连（C++ 侧一直是这个语义）。
	ReadLoop(callback ClientRecvDataCallback, timeoutMs uint32) ReadLoopResult
	Close()
	IsValid() bool
}

// Server is the interface for platform-specific server implementations.
type Server interface {
	Start(serverName string, callback ServerRecvDataCallback) common.BoolResult
	Stop()
	SendToClient(id ClientId, data []byte) common.BoolResult
}

// OptionSetter 由支持"服务端参数/生命周期回调"的实现满足
type OptionSetter interface {
	SetOptions(opts ServerOptions)
	GetOptions() ServerOptions
	SetConnectedCallback(cb func(ClientId))
	SetDisconnectedCallback(cb func(ClientId))
	SetCredentialsCallback(cb func(ClientId, PeerCredentials))
	SetOverloadCallback(cb ClientOverloadCallback)
}

// ConnectedCounter 由能报告"当前已建立连接数"的实现满足（可选能力）。
//
// 与 OptionSetter 同样用类型断言访问：第三方实现 Server 时不应因为多出
// 这个方法而编译失败。
type ConnectedCounter interface {
	ConnectedClientCount() int
}

// RunningReporter 由能报告"是否正在监听"的实现满足（可选能力）。
//
// 供 IPCServer.IsListening() 与上层健康检查使用：Start 成功后为 true，
// Stop 之后立即为 false。
type RunningReporter interface {
	IsRunning() bool
}

// BudgetController 由支持服务端级容量预算的实现满足（可选能力）。
//
// SetConnectionExempt 设置某连接是否豁免跨连接/进程预算（逃生路径，仍受
// 每连接限额约束），连接不存在返回 false；GetBudgetSnapshot 返回服务端级
// 待派发 / 待写预算快照（审计/诊断用）。与 C++ `IpcServer::SetConnectionExempt`
// / `GetBudgetSnapshot`、Rust `Server::set_connection_exempt` 同构。
type BudgetController interface {
	SetConnectionExempt(id ClientId, exempt bool) bool
	GetBudgetSnapshot() ServerBudgetSnapshot
}

// ClientOverloadCallback 是背压回调：一条消息因队列超限无法派发时调用。
//
// 参数为"原始逻辑消息字节"（28B 头 + 元数据 + 内容）。ipc 层不能依赖 core，
// 无法自己构造带 msg_uuid 配对的 kOverloaded 响应；上层注册回调后可解析
// 元数据并回一条 StatusCode=StatusOverloaded 的响应，让对端知道"稍后重试"。
//
// 未注册回调时直接关闭该连接。
type ClientOverloadCallback = func(clientId ClientId, rawMsg []byte)
