// Package ipc 为 Tyke 框架提供进程间通信层。
package ipc

import (
	"github.com/cppbugboy/tyke-go/protocol"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cppbugboy/tyke-go/common"
)

type IPCConnection struct {
	impl     ClientConnection
	lastUsed atomic.Int64
	// rwTimeoutMs 是连接池配置的读写超时（ConnectionPoolConfig.RwTimeoutMs）。
	//
	// 与 C++ 侧 IpcConnection::Connect(name, timeout, rw_timeout) 对齐：
	// 池里创建的连接以它作为默认 I/O 超时，即发即弃与批量发送路径
	// （不显式传超时的调用）使用它。0 表示沿用调用方传入的超时。
	rwTimeoutMs uint32
}

// SetRWTimeout 设置该连接池连接的默认读写超时（毫秒）。
func (c *IPCConnection) SetRWTimeout(timeoutMs uint32) {
	c.rwTimeoutMs = timeoutMs
}

// RWTimeout 返回该连接的默认读写超时（0 表示未设置）。
func (c *IPCConnection) RWTimeout() uint32 {
	return c.rwTimeoutMs
}

func NewIPCConnection() *IPCConnection {
	conn := &IPCConnection{impl: createClientConnectionImpl()}
	conn.UpdateLastUsedTime()
	common.LogDebug("IPCConnection constructed")
	return conn
}

// Connect 建立到指定名称的 IPC 服务器的连接。
func (c *IPCConnection) Connect(serverName string, timeoutMs uint32) common.BoolResult {
	common.LogDebug("Connecting to server", "server_name", serverName, "timeout", timeoutMs)
	result := c.impl.Connect(serverName, timeoutMs)
	if !result.HasValue() {
		common.LogError("Connect failed", "error", result.Err)
		return common.ErrBoolWithCode(result, common.TransportErrorConnectFailed, "connect failed: ")
	}
	common.LogDebug("Connected to server", "server_name", serverName)
	return common.OkBool(true)
}

// Write 写入一条完整逻辑消息（必要时自动分片），并发调用由内部写锁串行化。
func (c *IPCConnection) Write(data []byte, timeoutMs uint32) common.BoolResult {
	common.LogDebug("Write", "size", len(data), "timeout", timeoutMs)
	result := c.impl.Write(data, timeoutMs)
	if !result.HasValue() {
		common.LogError("Write failed", "error", result.Err)
		return common.ErrBoolWithCode(result, common.TransportErrorWriteFailed, "write failed: ")
	}
	return common.OkBool(true)
}

// WriteFrame 写入一段已构建好的传输帧字节（不再封装为数据帧）。
// 用于批量帧等已有帧格式的原始传输。
func (c *IPCConnection) WriteFrame(frame []byte, timeoutMs uint32) common.BoolResult {
	common.LogDebug("WriteFrame", "size", len(frame), "timeout", timeoutMs)
	result := c.impl.WriteFrame(frame, timeoutMs)
	if !result.HasValue() {
		common.LogError("WriteFrame failed", "error", result.Err)
		return common.ErrBoolWithCode(result, common.TransportErrorWriteFailed, "write frame failed: ")
	}
	return common.OkBool(true)
}

// ReadLoop 读取并分发消息，返回带结束原因的 ReadLoopResult
//
// 与 C++ 侧 IpcConnection::ReadLoop 语义一致：
//   - 对端有序关闭 / 本端 Close() 打断只记 INFO；
//   - 只有真正的超时与协议错误才记 ERROR。
//
// 这样做的好处是"服务端重启导致客户端断开"这种正常事件不再刷 ERROR 日志。
func (c *IPCConnection) ReadLoop(callback ClientRecvDataCallback, timeoutMs uint32) ReadLoopResult {
	common.LogDebug("ReadLoop", "timeout", timeoutMs)
	result := c.impl.ReadLoop(callback, timeoutMs)
	if result.Status() != ReadLoopStoppedByCallback {
		if result.IsPeerClosed() || result.IsClosedByLocal() {
			common.LogInfo("ReadLoop ended", "status", result.Status().String(), "error", result.Err)
		} else {
			common.LogError("ReadLoop failed", "status", result.Status().String(), "error", result.Err)
		}
	}
	return result
}

// Close 关闭底层连接并唤醒读循环；可重复调用。
func (c *IPCConnection) Close() {
	common.LogDebug("Closing connection")
	c.impl.Close()
}

// IsValid 返回连接是否仍处于已建立状态。
func (c *IPCConnection) IsValid() bool {
	return c.impl.IsValid()
}

// UpdateLastUsedTime 将最后使用时间戳设置为当前时间。
func (c *IPCConnection) UpdateLastUsedTime() {
	c.lastUsed.Store(time.Now().UnixNano())
}

// GetLastUsedTime 返回此连接上最近活动的时间戳。
func (c *IPCConnection) GetLastUsedTime() time.Time {
	return time.Unix(0, c.lastUsed.Load())
}

func IPCClientSend(serverName string, request []byte, callback ClientRecvDataCallback, timeoutMs ...uint32) common.BoolResult {
	tm := uint32(IPCDefaultTimeoutMs)
	if len(timeoutMs) > 0 {
		tm = timeoutMs[0]
	}
	common.LogDebug("IPC client sending data", "server_name", serverName, "request_size", len(request))

	// 同步响应必须按 msg_uuid 精确配对，而不是"读到的第一条"。
	expectedUuid := ""
	if len(request) >= 28 {
		// 28B 头之后紧跟 metadata JSON；用轻量解析取 msg_uuid 即可，
		// 不引入对 core 包的依赖（ipc 是 core 的下层）。
		if metaLen := int(protocol.DecodeU32(request[20:24])); metaLen > 0 && 28+metaLen <= len(request) {
			expectedUuid = extractMsgUuid(string(request[28 : 28+metaLen]))
		}
	}

	conn := NewIPCConnection()
	// defer 关闭，保证 panic / 任意错误路径都不会泄漏连接。
	defer conn.Close()

	if connectResult := conn.Connect(serverName, tm); !connectResult.HasValue() {
		common.LogError("IPC client sending data connect failed", "error", connectResult.Err)
		return common.ErrBoolCode(common.TransportErrorConnectFailed, "send: "+connectResult.Err)
	}
	if writeResult := conn.Write(request, tm); !writeResult.HasValue() {
		common.LogError("IPC client sending data write failed", "error", writeResult.Err)
		return common.ErrBoolWithCode(writeResult, common.TransportErrorWriteFailed, "send: ")
	}
	// 把"是否已收到匹配响应"编码进回调：不匹配时返回 false，ReadLoop 继续读。
	wrapped := callback
	if expectedUuid != "" && callback != nil {
		wrapped = func(data []byte) bool {
			if !messageMatchesUuid(data, expectedUuid) {
				common.LogDebug("Sync response uuid mismatch, ignoring", "expected", expectedUuid)
				return false
			}
			return callback(data)
		}
	}
	if readResult := conn.ReadLoop(wrapped, tm); readResult.Status() != ReadLoopStoppedByCallback {
		common.LogError("IPC client sending data read failed", "error", readResult.Err)
		// 把读循环的结束原因映射成传输错误码，调用方可据此决定是否重试。
		code := common.TransportErrorProtocol
		switch readResult.Status() {
		case ReadLoopTimeout:
			code = common.TransportErrorReadTimeout
		case ReadLoopPeerClosed:
			code = common.TransportErrorPeerClosed
		case ReadLoopClosedByLocal:
			code = common.TransportErrorNotConnected
		}
		return common.ErrBoolCode(code, "send: "+readResult.Err)
	}

	common.LogDebug("IPC client sending data completed successfully")
	return common.OkBool(true)
}

func IPCClientSendAsync(serverName string, request []byte, timeoutMs ...uint32) common.BoolResult {
	tm := uint32(IPCDefaultTimeoutMs)
	if len(timeoutMs) > 0 {
		tm = timeoutMs[0]
	}
	common.LogDebug("IPC client sending dataAsync", "server_name", serverName, "request_size", len(request))

	pool := GetConnectionPoolFactory().GetPool(serverName)
	conn, err := pool.Acquire()
	if err != nil {
		common.LogError("IPC client sending dataAsync acquire connection failed", "error", err)
		return common.ErrBoolCode(common.TransportErrorPoolExhausted, "send async: "+err.Error())
	}

	if writeResult := conn.Write(request, effectiveIOTimeout(conn, tm)); !writeResult.HasValue() {
		common.LogError("IPC client sending dataAsync write failed", "error", writeResult.Err)
		pool.Release(conn, true)
		return common.ErrBoolWithCode(writeResult, common.TransportErrorWriteFailed, "send async: ")
	}

	// 成功路径归还连接以复用（与 C++ RAII Release(conn,false) 行为对齐）
	pool.Release(conn, false)

	common.LogDebug("IPC client sending dataAsync completed successfully")
	return common.OkBool(true)
}

func IPCClientSendBatch(serverName string, msgs [][]byte, timeoutMs ...uint32) common.BoolResult {
	tm := uint32(IPCDefaultTimeoutMs)
	if len(timeoutMs) > 0 {
		tm = timeoutMs[0]
	}
	common.LogDebug("IPC client sending batch", "server_name", serverName, "count", len(msgs))

	batchPayload, err := protocol.BuildBatchPayload(msgs)
	if err != nil {
		common.LogError("IPC client batch build failed", "error", err)
		code := common.TransportErrorInvalidArgument
		msg := err.Error()
		if strings.Contains(msg, "size") || strings.Contains(msg, "exceeds") {
			code = common.TransportErrorMessageTooLarge
		}
		return common.ErrBoolCode(code, "send batch: "+msg)
	}
	frame := protocol.BuildFrame(protocol.MsgBatch, batchPayload)

	pool := GetConnectionPoolFactory().GetPool(serverName)
	conn, err := pool.Acquire()
	if err != nil {
		common.LogError("IPC client batch acquire failed", "error", err)
		return common.ErrBoolCode(common.TransportErrorPoolExhausted, "send batch: "+err.Error())
	}

	// 用 WriteFrame 直接写批量帧本身（不经 Write 再封一层 protocol.MsgData 帧），
	// 否则服务端收到的是内容为批量帧字节的普通数据帧而非 protocol.MsgBatch 帧。
	if writeResult := conn.WriteFrame(frame, effectiveIOTimeout(conn, tm)); !writeResult.HasValue() {
		common.LogError("IPC client batch write failed", "error", writeResult.Err)
		pool.Release(conn, true)
		return common.ErrBoolWithCode(writeResult, common.TransportErrorWriteFailed, "send batch: ")
	}

	// 即发即弃：写完后归还连接复用。
	pool.Release(conn, false)
	common.LogDebug("IPC client batch sent successfully")
	return common.OkBool(true)
}

// extractMsgUuid 从 metadata JSON 里取 msg_uuid。
//
// 刻意不引入 encoding/json：这里只需要一个字段，且 ipc 是 core 的下层，
// 不能为了它把 core 的元数据结构引进来。实际元数据由本库自己生成，
// 字段顺序与转义都受控，简单扫描即可。
func extractMsgUuid(meta string) string {
	const key = `"msg_uuid"`
	i := strings.Index(meta, key)
	if i < 0 {
		return ""
	}
	j := i + len(key)
	for j < len(meta) && (meta[j] == ' ' || meta[j] == ':') {
		j++
	}
	if j >= len(meta) || meta[j] != '"' {
		return ""
	}
	j++
	start := j
	for j < len(meta) && meta[j] != '"' {
		j++
	}
	if j >= len(meta) {
		return ""
	}
	return meta[start:j]
}

// messageMatchesUuid 判断一条完整的逻辑消息（28B 头 + metadata）的 msg_uuid
// 是否等于期望值。无法解析时返回 true（宁可交给上层回调，也不吞掉数据）。
func messageMatchesUuid(msg []byte, expected string) bool {
	if len(msg) < 28 {
		return true
	}
	metaLen := int(protocol.DecodeU32(msg[20:24]))
	if metaLen <= 0 || 28+metaLen > len(msg) {
		return true
	}
	got := extractMsgUuid(string(msg[28 : 28+metaLen]))
	if got == "" {
		return true
	}
	return got == expected
}

// effectiveIOTimeout 解析池连接的实际 I/O 超时。
func effectiveIOTimeout(conn *IPCConnection, callerTimeoutMs uint32) uint32 {
	if conn == nil {
		return callerTimeoutMs
	}
	if rw := conn.RWTimeout(); rw > 0 {
		return rw
	}
	return callerTimeoutMs
}
