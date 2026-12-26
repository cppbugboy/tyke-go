// Package ipc 提供进程间通信层。
//
// 本文件定义了 IPCServer，它包装一个平台特定的 Server 实现
// 并提供 Start/Stop/SendToClient 方法。
package ipc

import (
	"runtime"
	"sync"

	"github.com/cppbugboy/tyke-go/common"
	"github.com/cppbugboy/tyke-go/component"
)

// IPCServer 是 Tyke IPC 服务器。它接受来自 IPC 客户端的连接，
// 将传入的数据分发到回调函数，并可以将数据发送回特定客户端。
type IPCServer struct {
	impl Server
}

// NewIPCServer 使用平台特定的 Server 实现创建一个新的 IPCServer。
//
// @note 经 `core.Framework` 使用时，进程内应当只有一个服务端：
// 用 `GetGlobalIPCServer()` 取得它（与 C++ 侧 `GetGlobalIpcServer()` 同构）。
// 本构造函数仍允许直接创建独立实例（低层 API / 测试 / 确实需要第二个监听地址
// 且自行管理其生命周期的场景），但不要用多个 Framework 实例来达到该目的。
func NewIPCServer() *IPCServer {
	common.LogDebug("IPCServer constructed")
	return &IPCServer{impl: createServerImpl()}
}

var (
	globalIPCServer *IPCServer
	globalIPCOnce   sync.Once
)

// GetGlobalIPCServer 返回进程级 IPCServer 单例。
//
// 一个进程只有一个 IPC 服务端——与 C++ 侧 `GetGlobalIpcServer()` 同一模型。
// `Framework` 内部使用的就是本实例；"多监听地址"需要绕过 Framework 直接管理
// 独立的 `IPCServer` 实例（各自负责 Start/Stop）。
func GetGlobalIPCServer() *IPCServer {
	globalIPCOnce.Do(func() {
		globalIPCServer = NewIPCServer()
	})
	return globalIPCServer
}

// optionSetter 返回平台实现的能力视图
//
// 用类型断言而不是把方法塞进 Server 接口：第三方实现 Server 时不应因为
// 多出可选方法而编译失败。
func (s *IPCServer) optionSetter() (OptionSetter, bool) {
	setter, ok := s.impl.(OptionSetter)
	return setter, ok
}

// SetOptions 设置服务端参数，须在 Start 前调用。
func (s *IPCServer) SetOptions(opts ServerOptions) {
	if setter, ok := s.optionSetter(); ok {
		setter.SetOptions(opts)
		return
	}
	common.LogWarn("Server implementation does not support SetOptions, ignored")
}

// GetOptions 读取当前服务端参数
func (s *IPCServer) GetOptions() ServerOptions {
	if setter, ok := s.optionSetter(); ok {
		return setter.GetOptions()
	}
	return DefaultServerOptions()
}

// SetConnectedCallback 注册连接建立回调
func (s *IPCServer) SetConnectedCallback(cb func(ClientId)) {
	if setter, ok := s.optionSetter(); ok {
		setter.SetConnectedCallback(cb)
		return
	}
	common.LogWarn("Server implementation does not support SetConnectedCallback, ignored")
}

// SetDisconnectedCallback 注册连接断开回调
//
// 语义与 C++ 完全一致：连接被销毁后触发，主动 Stop() 也会为每个存量连接
// 触发一次。这是上层清理"连接绑定状态"的唯一可靠时机。
func (s *IPCServer) SetDisconnectedCallback(cb func(ClientId)) {
	if setter, ok := s.optionSetter(); ok {
		setter.SetDisconnectedCallback(cb)
		return
	}
	common.LogWarn("Server implementation does not support SetDisconnectedCallback, ignored")
}

// SetOverloadCallback 注册背压回调
//
// 服务端因每连接派发队列超限而准备关闭连接时，先把原始逻辑消息交给该回调；
// 上层可据此回一条 StatusOverloaded 响应。未注册时直接关闭连接（旧行为）。
func (s *IPCServer) SetOverloadCallback(cb ClientOverloadCallback) {
	if setter, ok := s.optionSetter(); ok {
		setter.SetOverloadCallback(cb)
		return
	}
	common.LogWarn("Server implementation does not support SetOverloadCallback, ignored")
}

// SetCredentialsCallback 注册对端身份回调
func (s *IPCServer) SetCredentialsCallback(cb func(ClientId, PeerCredentials)) {
	if setter, ok := s.optionSetter(); ok {
		setter.SetCredentialsCallback(cb)
		return
	}
	common.LogWarn("Server implementation does not support SetCredentialsCallback, ignored")
}

// Start 启动 IPC 服务器监听指定名称。回调函数在
// 从客户端收到每条完整消息时被调用。
func (s *IPCServer) Start(serverName string, callback ServerRecvDataCallback) common.BoolResult {
	common.LogInfo("IPC server starting", "server_name", serverName)

	// 低层 IPCServer 自足性:processFrames 依赖全局协程池派发回调。
	// 高层 core.App().Start() 会显式 Init 该池;直接使用本低层 API 时
	// 若池仍处于 StateIdle(未初始化),Enqueue 会返回 false 导致
	// 服务端关闭所有连接。这里惰性初始化,保证低层 API 开箱即用。
	tp := component.GetCoroutinePoolInstance()
	if !tp.IsRunning() {
		tp.Init(runtime.NumCPU())
		common.LogDebug("Coroutine pool lazily initialized by IPC server", "workers", runtime.NumCPU())
	}

	result := s.impl.Start(serverName, callback)
	if !result.HasValue() {
		common.LogError("IPC server start failed", "error", result.Err)
		return common.ErrBoolWithCode(result, common.TransportErrorInternal, "server start failed: ")
	}
	common.LogInfo("IPC server started successfully")
	return common.OkBool(true)
}

// Stop 优雅地关闭 IPC 服务器并关闭所有客户端连接。
func (s *IPCServer) Stop() {
	common.LogInfo("IPC server stopping")
	s.impl.Stop()
	common.LogInfo("IPC server stopped")
}

// SendToClient 向由给定 ClientId 标识的客户端发送数据。
func (s *IPCServer) SendToClient(id ClientId, data []byte) common.BoolResult {
	common.LogDebug("SendToClient", "client_id", id, "data_size", len(data))
	result := s.impl.SendToClient(id, data)
	if !result.HasValue() {
		common.LogError("SendToClient failed", "client_id", id, "error", result.Err)
		return common.ErrBoolWithCode(result, common.TransportErrorInternal, "send to client failed: ")
	}
	return common.OkBool(true)
}

// IsListening 报告服务端当前是否处于监听状态。
//
// Start 成功后为 true，Stop 之后立即为 false。用于健康检查 / 就绪探针：
// 进程活着不代表服务端在监听，这个值能区分两者。
//
// 平台实现不支持该能力时返回 false。
//
// 与 C++ 侧 IpcServer::IsListening() 同构。
func (s *IPCServer) IsListening() bool {
	if reporter, ok := s.impl.(RunningReporter); ok {
		return reporter.IsRunning()
	}
	return false
}

// ConnectedClientCount 返回当前已建立的连接数。
//
// 与 C++ 侧 `IpcServer::GetConnectedClientCount()` 对齐，供运维自检
// （例如"健康检查里暴露活跃连接数"）。平台实现不支持该能力时返回 0。
func (s *IPCServer) ConnectedClientCount() int {
	if counter, ok := s.impl.(ConnectedCounter); ok {
		return counter.ConnectedClientCount()
	}
	return 0
}

// SetConnectionExempt 设置某连接是否豁免服务端级/进程级容量预算（逃生路径）。
//
// 豁免只跳过跨连接与进程级预算，仍受每连接条数/字节/写队列限额约束。
// 返回 false 表示连接不存在或实现不支持预算控制。
// 与 C++ `IpcServer::SetConnectionExempt`、Rust `Server::set_connection_exempt` 同构。
func (s *IPCServer) SetConnectionExempt(id ClientId, exempt bool) bool {
	if ctl, ok := s.impl.(BudgetController); ok {
		return ctl.SetConnectionExempt(id, exempt)
	}
	common.LogWarn("Server implementation does not support SetConnectionExempt, ignored")
	return false
}

// GetBudgetSnapshot 返回服务端级容量预算快照（待派发 / 待写分开计费）。
//
// 审计/诊断用；实现不支持预算控制时返回零值快照（Limit 0 表示不限制）。
func (s *IPCServer) GetBudgetSnapshot() ServerBudgetSnapshot {
	if ctl, ok := s.impl.(BudgetController); ok {
		return ctl.GetBudgetSnapshot()
	}
	return ServerBudgetSnapshot{}
}
