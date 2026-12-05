// Package ipc 客户端共享状态与读循环。
//
// 与 C++ 侧 ipc_platform_{linux,win}.cpp 的 IClientConnectionImpl 对齐：
//   - raw_buf_ / plain_buf_ / reassembly 跨 ReadLoop 调用保留（半帧不丢）；
//   - read_in_use_ 拒绝并发读；
//   - closed_ 用来区分"本端 Close 打断"与"对端关闭"。
package ipc

import (
	"errors"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"time"
)

// clientConnState 是平台无关的客户端接收状态。
//
// 嵌进平台实现后，ReadLoop 只需把 net.Conn 交给 readLoop()。
type clientConnState struct {
	// rawBuf 是尚未解析成帧的原始字节：一次读超时返回时不得丢弃，
	// 否则跨读边界的半帧会永久丢失（C++ 侧 raw_buf_ 一直是这个语义）。
	rawBuf []byte
	// plainBuf 是已解析出、尚未交付给上层回调的完整逻辑消息字节。
	plainBuf []byte
	// gotMessage 标记本轮是否解析出过逻辑消息。不能用 len(plainBuf)>0 代替：
	// 空逻辑消息（0 字节载荷）同样要交付给回调。
	gotMessage bool
	// reassembly 是分片重组进度，同样跨调用保留。
	reassembly FragmentReassembly
	// readInUse 拒绝并发 ReadLoop（与 C++ 侧 read_in_use_ 对齐）。
	readInUse atomic.Bool
	// closed 由 Close() 置位、Connect() 复位，用于把"本端主动关闭"从
	// 普通读错误中区分出来（C++ 侧 closed_）。
	closed atomic.Bool
}

// reset 在建立新连接时清空全部接收状态。
func (st *clientConnState) reset() {
	st.rawBuf = nil
	st.plainBuf = nil
	st.gotMessage = false
	st.reassembly = FragmentReassembly{}
	st.closed.Store(false)
}

// markClosed 标记本端已主动关闭。
func (st *clientConnState) markClosed() {
	st.closed.Store(true)
}

// readLoop 在给定 net.Conn 上执行读循环。
//
// 结束原因通过 ReadLoopResult 返回：对端关闭 / 本端关闭 / 超时 /
// 协议错误四种情况不再挤成同一条错误串。
func (st *clientConnState) readLoop(conn net.Conn, callback ClientRecvDataCallback, timeoutMs uint32) ReadLoopResult {
	if !st.readInUse.CompareAndSwap(false, true) {
		return NewReadLoopResult(ReadLoopError, "read loop: connection busy (concurrent read detected)")
	}
	defer st.readInUse.Store(false)

	// 缓冲按读块大小分配，与 C++ 客户端 128KB / Go 服务端 64KB 的取舍一致：
	// ExtractFrame 是增量提取，块大小只影响系统调用次数，不影响正确性。
	chunk := make([]byte, ServerReadChunkSize)
	infinite := timeoutMs == IPCInfiniteTimeout
	for {
		if infinite {
			_ = conn.SetReadDeadline(time.Time{})
		} else {
			_ = conn.SetReadDeadline(time.Now().Add(time.Duration(timeoutMs) * time.Millisecond))
		}
		n, err := conn.Read(chunk)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return NewReadLoopResult(ReadLoopPeerClosed, "read loop: peer closed the connection")
			}
			if st.closed.Load() || errors.Is(err, net.ErrClosed) {
				return NewReadLoopResult(ReadLoopClosedByLocal, "read loop: connection closed by local side")
			}
			if isTimeoutError(err) {
				return NewReadLoopResult(ReadLoopTimeout,
					fmt.Sprintf("read loop: timeout after %dms", timeoutMs))
			}
			return NewReadLoopResult(ReadLoopError, "read loop: read failed: "+err.Error())
		}
		if n == 0 {
			return NewReadLoopResult(ReadLoopPeerClosed, "read loop: peer closed the connection")
		}
		st.rawBuf = append(st.rawBuf, chunk[:n]...)
		if result, done := st.processFrames(callback); done {
			return result
		}
	}
}

// processFrames 尽量多地从 rawBuf 提取帧并处理，返回是否应当结束读循环。
func (st *clientConnState) processFrames(callback ClientRecvDataCallback) (ReadLoopResult, bool) {
	for {
		before := len(st.rawBuf)
		frameType, payload, err := ExtractFrame(&st.rawBuf)
		if err != nil {
			if len(st.rawBuf) != before {
				// 坏帧头：已消费 4 字节，继续尝试。
				continue
			}
			// 半帧：一个字节都没消费，等下一次读。
			break
		}

		switch frameType {
		case MsgData:
			// 空载荷也是一条完整的逻辑消息：先置标记，再按需追加字节。
			st.gotMessage = true
			if len(payload) > 0 {
				st.plainBuf = append(st.plainBuf, payload...)
			}
		case MsgDataFragment:
			totalSize, offset, chunkData, parseErr := ParseFragmentHeader(payload)
			if parseErr != nil {
				return NewReadLoopResult(ReadLoopError, "read loop: fragment parse failed: "+parseErr.Error()), true
			}
			complete, fragErr := applyFragment(&st.reassembly, totalSize, offset, chunkData)
			if fragErr != nil {
				return NewReadLoopResult(ReadLoopError, "read loop: "+fragErr.Error()), true
			}
			if complete {
				st.plainBuf = append(st.plainBuf, st.reassembly.Buffer...)
				st.reassembly = FragmentReassembly{}
				st.gotMessage = true
			}
		case MsgBatch:
			subMsgs, parseErr := ParseBatchPayload(payload)
			if parseErr != nil {
				return NewReadLoopResult(ReadLoopError, "read loop: batch parse failed: "+parseErr.Error()), true
			}
			for _, sub := range subMsgs {
				st.plainBuf = append(st.plainBuf, sub...)
			}
			st.gotMessage = true
		default:
			return NewReadLoopResult(ReadLoopError,
				fmt.Sprintf("read loop: unknown frame type: 0x%02X", frameType)), true
		}
	}

	if st.gotMessage {
		// 交付后无论回调返回什么都必须清空，否则已交付字节会残留到下一次
		// ReadLoop 的第一次回调
		msg := st.plainBuf
		delivered := callback(msg)
		st.plainBuf = nil
		st.gotMessage = false
		if delivered {
			return NewReadLoopResult(ReadLoopStoppedByCallback, ""), true
		}
	}
	return ReadLoopResult{}, false
}
