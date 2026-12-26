// Package ipc 客户端共享状态与读循环。
//
// 与 C++ 侧 ipc_platform_{linux,win}.cpp 的 IClientConnectionImpl 对齐：
//   - rawBuf / plainBuf / frameState 跨 ReadLoop 调用保留（半帧不丢）；
//   - read_in_use_ 拒绝并发读；
//   - closed_ 用来区分"本端 Close 打断"与"对端关闭"。
//
// 代际不变量（v1.6）：
//   - 物理连接、读保护（readInUse）、半帧缓冲（rawBuf/plainBuf/gotMessage）、
//     协议帧/分片状态（frames/frameState）与关闭标记（closed）同属一个
//     clientGeneration，由 clientConnState 原子发布/替换；
//   - Connect 成功后发布新代并关闭旧代；失败时旧代原样保留；
//   - 旧代读循环只持有旧代指针，晚到的 I/O 只能修改旧代，且旧代标记关闭后
//     不再向回调交付任何字节（不会挂到新连接上）。
package ipc

import (
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cppbugboy/tyke-go/common"
	"github.com/cppbugboy/tyke-go/protocol"
)

// clientGeneration 是一次 Connect 对应的完整客户端状态。
// 除 conn 外，所有字段只由该代的读循环（readInUse 串行化）访问。
type clientGeneration struct {
	id   uint64
	conn net.Conn
	// readInUse 拒绝并发 ReadLoop（与 C++ 侧 read_in_use_ 对齐）。
	readInUse atomic.Bool
	// closed 由 Close()/替换旧代时置位，用于把"本端主动关闭"从普通读错误中
	// 区分出来，并阻止旧代继续向回调交付数据。
	closed atomic.Bool
	// rawBuf 是尚未解析成帧的原始字节：一次读超时返回时不得丢弃，
	// 否则跨读边界的半帧会永久丢失。
	rawBuf []byte
	// plainBuf 是已解析出、尚未交付给上层回调的完整逻辑消息字节。
	plainBuf []byte
	// gotMessage 标记本轮是否解析出过逻辑消息（空消息也要交付）。
	gotMessage bool
	// frameState 是协议层私有的读循环状态（半帧/分片重组），跨调用保留。
	frameState common.FrameState
	// frames 是协议层帧消费者（进程级无状态实现）。
	frames common.FrameConsumer
}

// clientConnState 持有当前代，并负责原子发布/替换。
type clientConnState struct {
	mu     sync.Mutex
	nextID uint64
	gen    *clientGeneration
}

func (st *clientConnState) newGenLocked(conn net.Conn) *clientGeneration {
	st.nextID++
	return &clientGeneration{id: st.nextID, conn: conn}
}

// activate 切换新连接对应的新代，标记旧代为关闭并返回旧代（调用方负责
// 关闭旧代的物理连接）。旧代状态文件（缓冲/分片进度）随旧代整体丢弃。
func (st *clientConnState) activate(conn net.Conn) *clientGeneration {
	st.mu.Lock()
	old := st.gen
	st.gen = st.newGenLocked(conn)
	st.mu.Unlock()
	if old != nil {
		old.closed.Store(true)
	}
	return old
}

// current 返回当前代（可能为 nil，表示未连接）。
func (st *clientConnState) current() *clientGeneration {
	st.mu.Lock()
	g := st.gen
	st.mu.Unlock()
	return g
}

// detach 摘除当前代并标记关闭，返回它（调用方负责关闭物理连接）。
func (st *clientConnState) detach() *clientGeneration {
	st.mu.Lock()
	g := st.gen
	st.gen = nil
	st.mu.Unlock()
	if g != nil {
		g.closed.Store(true)
	}
	return g
}

// abort 仅当 g 仍是当前代时摘除并标记关闭；用于写失败/部分写后显式关闭
// "不可继续的流状态"。旧代晚到的写错误绝不能影响新代。
func (st *clientConnState) abort(g *clientGeneration) {
	if g == nil {
		return
	}
	st.mu.Lock()
	if st.gen == g {
		st.gen = nil
	}
	st.mu.Unlock()
	g.closed.Store(true)
}

// readLoop 在该代物理连接上执行读循环。
func (g *clientGeneration) readLoop(callback ClientRecvDataCallback, timeoutMs uint32) ReadLoopResult {
	if !g.readInUse.CompareAndSwap(false, true) {
		return NewReadLoopResult(ReadLoopError, "read loop: connection busy (concurrent read detected)")
	}
	defer g.readInUse.Store(false)

	chunk := make([]byte, ServerReadChunkSize)
	infinite := timeoutMs == IPCInfiniteTimeout
	for {
		if g.closed.Load() {
			return NewReadLoopResult(ReadLoopClosedByLocal, "read loop: connection closed by local side")
		}
		if infinite {
			_ = g.conn.SetReadDeadline(time.Time{})
		} else {
			_ = g.conn.SetReadDeadline(time.Now().Add(time.Duration(timeoutMs) * time.Millisecond))
		}
		n, err := g.conn.Read(chunk)
		if n > 0 {
			// 按 Go io.Reader 契约：同时返回数据与错误时，先消费全部有效字节。
			g.rawBuf = append(g.rawBuf, chunk[:n]...)
			if result, done := g.processFrames(callback); done {
				return result
			}
		}
		if err != nil {
			if g.closed.Load() || errors.Is(err, net.ErrClosed) {
				return NewReadLoopResult(ReadLoopClosedByLocal, "read loop: connection closed by local side")
			}
			if errors.Is(err, io.EOF) {
				return NewReadLoopResult(ReadLoopPeerClosed, "read loop: peer closed the connection")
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
	}
}

// processFrames 尽量多地从当前代 rawBuf 提取帧并处理，返回是否应结束读循环。
func (g *clientGeneration) processFrames(callback ClientRecvDataCallback) (ReadLoopResult, bool) {
	if g.closed.Load() {
		return NewReadLoopResult(ReadLoopClosedByLocal, "read loop: connection closed by local side"), true
	}
	if g.frames == nil {
		g.frames = protocol.NewClientFrameConsumer()
	}
	if g.frameState == nil {
		g.frameState = g.frames.NewConnection()
	}
	outcome := g.frames.ConsumeClient(g.frameState, &g.rawBuf, &g.plainBuf)
	// 逐条交付本轮解析出的逻辑消息（批量帧按子消息边界拆分）。
	// 若随后遇到协议错误，错误前已完整解析的消息仍然先交付，再结束读循环。
	for _, msg := range outcome.Messages {
		if g.closed.Load() {
			g.plainBuf = nil
			g.gotMessage = false
			return NewReadLoopResult(ReadLoopClosedByLocal, "read loop: connection closed by local side"), true
		}
		delivered := callback(msg)
		if delivered {
			g.plainBuf = nil
			g.gotMessage = false
			return NewReadLoopResult(ReadLoopStoppedByCallback, ""), true
		}
	}
	g.plainBuf = nil
	g.gotMessage = false
	if outcome.Error != nil {
		return NewReadLoopResult(ReadLoopError, outcome.Error.Error()), true
	}
	return ReadLoopResult{}, false
}

// clientConnBase 是 Unix 套接字（Linux 与 Windows AF_UNIX 共用）和 Windows
// 命名管道共用的客户端连接实现，保证两种传输走同一代际不变量与同一写策略。
//
// 写策略（v1.6）：整条逻辑消息（含全部分片）独占 writeMu；任一帧发生写错误、
// 写超时或无法取得进展的短写，都意味着底层字节流可能只写出了半帧、已不可继续，
// 此时显式关闭该代（若仍是当前代则同时摘除）并返回 WriteFailed，绝不把残缺流
// 留给后续写入。部分写且无错误时在同一截止时间内续写剩余字节。
type clientConnBase struct {
	writeMu sync.Mutex
	state   clientConnState
}

// activateConn 在新连接上切换新代，关闭并标记旧代（旧代晚到的 I/O 只能修改旧代）。
func (b *clientConnBase) activateConn(conn net.Conn) {
	old := b.state.activate(conn)
	if old != nil && old.conn != nil {
		_ = old.conn.Close()
	}
}

// Write 写入一条完整逻辑消息，超过分片阈值时自动拆片。
func (b *clientConnBase) Write(data []byte, timeoutMs uint32) common.BoolResult {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()

	g := b.state.current()
	if g == nil {
		return common.ErrBoolCode(common.TransportErrorNotConnected, "write failed: not connected")
	}
	if uint64(len(data)) > uint64(common.MaxMessageLen) {
		return common.ErrBoolCode(common.TransportErrorMessageTooLarge,
			fmt.Sprintf("write failed: message size %d exceeds limit %d", len(data), common.MaxMessageLen))
	}

	if len(data) <= int(protocol.FragmentChunkSize) {
		frame := protocol.BuildFrame(protocol.MsgData, data)
		if err := b.writeAll(g, frame, timeoutMs); err != nil {
			return common.ErrBoolCode(common.TransportErrorWriteFailed, "write failed: "+err.Error())
		}
		return common.OkBool(true)
	}

	remaining := len(data)
	offset := 0
	for remaining > 0 {
		chunkSize := int(protocol.FragmentChunkSize)
		if remaining < chunkSize {
			chunkSize = remaining
		}
		chunk := data[offset : offset+chunkSize]
		payload := protocol.BuildFragmentPayload(uint32(len(data)), uint32(offset), chunk)
		frame := protocol.BuildFrame(protocol.MsgDataFragment, payload)
		if err := b.writeAll(g, frame, timeoutMs); err != nil {
			return common.ErrBoolCode(common.TransportErrorWriteFailed, "write fragment failed: "+err.Error())
		}
		offset += chunkSize
		remaining -= chunkSize
	}
	return common.OkBool(true)
}

// WriteFrame 写入一段已构建好的传输帧，不再封帧（批量帧等原始传输）。
func (b *clientConnBase) WriteFrame(frame []byte, timeoutMs uint32) common.BoolResult {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()

	g := b.state.current()
	if g == nil {
		return common.ErrBoolCode(common.TransportErrorNotConnected, "write frame failed: not connected")
	}
	if err := b.writeAll(g, frame, timeoutMs); err != nil {
		return common.ErrBoolCode(common.TransportErrorWriteFailed, "write frame failed: "+err.Error())
	}
	return common.OkBool(true)
}

// writeAll 在单个截止时间内把 frame 全部写完；任何不可继续的状态都会关闭
// 该代并返回错误，调用方据此报告 WriteFailed。
func (b *clientConnBase) writeAll(g *clientGeneration, frame []byte, timeoutMs uint32) error {
	if timeoutMs == IPCInfiniteTimeout {
		_ = g.conn.SetWriteDeadline(time.Time{})
	} else {
		_ = g.conn.SetWriteDeadline(time.Now().Add(time.Duration(timeoutMs) * time.Millisecond))
	}
	written := 0
	for written < len(frame) {
		if g.closed.Load() {
			b.abortAndClose(g)
			return errors.New("connection closed")
		}
		n, err := g.conn.Write(frame[written:])
		if n > 0 {
			written += n
		}
		if err != nil {
			b.abortAndClose(g)
			return err
		}
		if n <= 0 {
			b.abortAndClose(g)
			return io.ErrShortWrite
		}
	}
	return nil
}

func (b *clientConnBase) abortAndClose(g *clientGeneration) {
	b.state.abort(g)
	if g.conn != nil {
		_ = g.conn.Close()
	}
}

// ReadLoop 在当前代的物理连接上读取并分发消息。
func (b *clientConnBase) ReadLoop(callback ClientRecvDataCallback, timeoutMs uint32) ReadLoopResult {
	g := b.state.current()
	if g == nil || g.conn == nil {
		return NewReadLoopResult(ReadLoopError, "read loop: connection not established")
	}
	return g.readLoop(callback, timeoutMs)
}

// Close 摘除并关闭当前代；旧代读循环只看到旧代关闭标记。
func (b *clientConnBase) Close() {
	g := b.state.detach()
	if g != nil && g.conn != nil {
		_ = g.conn.Close()
	}
}

// IsValid 返回当前是否持有可用连接。
func (b *clientConnBase) IsValid() bool {
	return b.state.current() != nil
}
