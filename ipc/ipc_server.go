// Package ipc 提供进程间通信层。
//
// 本文件定义了 IPCServer，它包装一个平台特定的 Server 实现
// 并提供 Start/Stop/SendToClient 方法。
package ipc

import (
	"runtime"

	"tyke-go/common"
	"tyke-go/component"
)

// IPCServer 是 Tyke IPC 服务器。它接受来自 IPC 客户端的连接，
// 将传入的数据分发到回调函数，并可以将数据发送回特定客户端。
type IPCServer struct {
	impl Server
}

// NewIPCServer 使用平台特定的 Server 实现创建一个新的 IPCServer。
func NewIPCServer() *IPCServer {
	common.LogDebug("IPCServer constructed")
	return &IPCServer{impl: createServerImpl()}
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
		return common.ErrBool("server start failed: " + result.Err)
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
		return common.ErrBool("send to client failed: " + result.Err)
	}
	return common.OkBool(true)
}
