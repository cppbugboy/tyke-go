// Package ipc provides an inter-process communication layer.
//
// This file defines IPC-specific types: constants, client/server IDs, and callback signatures.
package ipc

const (
	IPCDefaultTimeoutMs      = 5000
	IPCDefaultMaxConnections = 4
	IPCDefaultIdleTimeoutMs  = 30000

	// Passing 0 is NOT "infinite": Go's net.Conn deadline is absolute, so
	// time.Now().Add(0) means "already expired", which makes the very first
	// Read fail immediately. ReadLoop treats this sentinel value as
	// "do not set a read deadline".
	//
	// The concrete value mirrors the C++ constant so that the two
	// implementations stay byte-for-byte comparable in configuration and logs.
	IPCInfiniteTimeout uint32 = 0xFFFFFFFF
)

// ClientId uniquely identifies a connected client.
type ClientId uint64

// ReadLoopStatus 是读循环的结束原因
type ReadLoopStatus int

const (
	// ReadLoopStoppedByCallback 回调返回 true，主动停止（已交付数据，属于成功）。
	ReadLoopStoppedByCallback ReadLoopStatus = iota
	// ReadLoopPeerClosed 对端有序关闭（EOF / 0 字节读）。这是正常生命周期，不是 IO 错误。
	ReadLoopPeerClosed
	// ReadLoopTimeout 单次读超时（对端仍在线，但在 timeout 内没有发来数据）。
	ReadLoopTimeout
	// ReadLoopClosedByLocal 本端 Close() 打断了读循环。
	ReadLoopClosedByLocal
	// ReadLoopError 协议错误（坏帧/分片不连续/批量帧非法）或其它 IO 错误。
	ReadLoopError
)

// String 返回状态的可读名称（与 C++ ReadLoopResult::StatusName 的措辞一致）。
func (s ReadLoopStatus) String() string {
	switch s {
	case ReadLoopStoppedByCallback:
		return "stopped_by_callback"
	case ReadLoopPeerClosed:
		return "peer_closed"
	case ReadLoopTimeout:
		return "timeout"
	case ReadLoopClosedByLocal:
		return "closed_by_local"
	default:
		return "error"
	}
}

// ReadLoopResult 是 ReadLoop 的返回值
//
// 用 `Status()` / `IsPeerClosed()` / `IsClosedByLocal()` 做分支，不要用错误串
// 做匹配。Err 是失败原因的可读描述（成功时为空串）。
type ReadLoopResult struct {
	status ReadLoopStatus
	// Err 是失败原因的可读描述（成功时为空串）。
	Err string
}

// NewReadLoopResult 构造一个指定状态的读循环结果。
func NewReadLoopResult(status ReadLoopStatus, message string) ReadLoopResult {
	return ReadLoopResult{status: status, Err: message}
}

// Status 返回结束原因。
func (r ReadLoopResult) Status() ReadLoopStatus { return r.status }

// IsPeerClosed 是否为"对端正常关闭"（正常生命周期，不是异常）。
func (r ReadLoopResult) IsPeerClosed() bool { return r.status == ReadLoopPeerClosed }

// IsClosedByLocal 是否为"本端主动 Close 打断"。
func (r ReadLoopResult) IsClosedByLocal() bool { return r.status == ReadLoopClosedByLocal }

// Error 实现 error 接口，便于直接作为错误返回。
func (r ReadLoopResult) Error() string {
	if r.status == ReadLoopStoppedByCallback {
		return ""
	}
	if r.Err != "" {
		return r.Err
	}
	return "read loop: " + r.status.String()
}

// ClientRecvDataCallback is invoked when a client receives data. Return true to stop the read loop.
type ClientRecvDataCallback = func(data []byte) bool

// ServerSendDataCallback is invoked by the server to send data to a specific client.
type ServerSendDataCallback = func(clientId ClientId, data []byte) bool

// ServerRecvDataCallback is invoked when the server receives data from a client.
// Returns the number of bytes consumed, or nil if more data is needed.
type ServerRecvDataCallback = func(clientId ClientId, data []byte, sendCallback ServerSendDataCallback) *uint32
