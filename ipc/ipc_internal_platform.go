// Package ipc provides an inter-process communication layer.
//
// This file defines the platform-agnostic interfaces that platform-specific
// implementations must satisfy: ClientConnection and Server.
package ipc

import "tyke-go/common"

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
}
