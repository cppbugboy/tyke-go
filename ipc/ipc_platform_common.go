// Package ipc 提供进程间通信层。
//
// 本文件承载两个平台实现（Windows 命名管道 / Linux 抽象域套接字）共用的
// 服务端逻辑，避免同一份语义在两处各写一遍而逐渐跑偏
//
// 主要包括：
//   - ServerOptions：服务端可调参数（最大连接数、每连接队列上限、读块大小等），
//     与 C++ 侧的 tyke::ServerOptions 一一对应
//   - perConnDispatcher：每连接串行派发器
//   - PeerCredentials：对端身份
package ipc

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"tyke-go/common"
	"tyke-go/component"
)

const (
	// ServerReadChunkSize 是服务端单次读的缓冲区大小
	ServerReadChunkSize = 64 * 1024

	// DefaultMaxConnectionsPerServer 是服务端默认最大并发连接数
	//
	// 0 表示不限制。默认 1024，对应最坏内存占用约 1024 × 64KB ≈ 64MB。
	DefaultMaxConnectionsPerServer = 1024

	// DefaultMaxPendingPerClient 是每连接待派发消息队列的默认上限
	//
	// 单个客户端狂发而回调处理不过来时，队列会无限增长；超过上限就关闭
	// 那个连接，只影响它自己。
	DefaultMaxPendingPerClient = 4096

	// DefaultMaxPendingBytesPerClient 是每连接待派发消息的**总字节**默认上限
	//
	// 为什么需要它：MaxPendingPerClient 数的是"条数"，而单条逻辑消息上限
	// 是 MaxMessageSize（1MB）。于是 4096 条 = 最坏 4GB/连接；默认
	// MaxConnections 1024 时进程级最坏 4096GB。
	//
	// C++ 侧实测（默认配置、1 个客户端、20ms 慢回调、1MB 消息）：RSS 在
	// 250ms 内从 4MB 涨到 1077MB。Go 侧是同一套设计（len(d.queue) 计数），
	// 因此必然有同样的放大。
	//
	// 默认 64MB：够 64 条 1MB，也够 65536 条 1KB。
	DefaultMaxPendingBytesPerClient = 64 * 1024 * 1024

	// DefaultMaxPendingWriteBytesPerClient 是每连接**待写**数据的字节上限
	//
	// 服务端 SendToClient 把帧追加进待写缓冲；对端不读时缓冲会无限增长。
	// 超过本上限直接关闭该连接——"读不动"的客户端不该让服务端替它缓冲。
	DefaultMaxPendingWriteBytesPerClient = 4 * 1024 * 1024

	// DefaultListenBacklog 是 Windows 命名管道的并发 Accept 槽位数
	//
	// 与 C++ 侧 `kIpcDefaultListenBacklog = 128` 取同一个值：命名管道没有内核
	// backlog，客户端只有在"存在空闲实例"时才能连上，128 能吸收瞬时上百条的
	// 突发，同时每槽位只占一个句柄。Linux 上该值不生效（内核 backlog 兜底）。
	DefaultListenBacklog = 128

	// DefaultIdleTimeoutMs 是连接静默多久视为无效的默认阈值
	DefaultIdleTimeoutMs = 0

	// DefaultServerWriteTimeoutMs 是服务端写单个客户端的超时
	DefaultServerWriteTimeoutMs = 10000
)

// ServerOptions 是服务端可调参数，与 C++ 侧 tyke::ServerOptions 对齐。
type ServerOptions struct {
	// MaxConnections 是最大并发连接数，0 表示不限制。
	MaxConnections int
	// MaxPendingPerClient 是每连接待派发队列上限，超限关闭该连接；0 表示不限制。
	MaxPendingPerClient int
	// MaxPendingBytesPerClient 是每连接待派发消息的**总字节**上限
	// 超限关闭该连接；0 表示不限制（强烈不推荐）。
	MaxPendingBytesPerClient int
	// MaxPendingWriteBytesPerClient 是每连接**待写**数据的字节上限
	MaxPendingWriteBytesPerClient int
	// ReadChunkSize 是单次读缓冲大小（字节）。
	ReadChunkSize int
	// IdleTimeoutMs 是连接静默多久视为无效0 表示不设空闲超时。
	//
	// 默认 0，与 C++ 两侧服务端（Linux epoll_wait(-1) / Windows 重叠 I/O 无限等待）对齐。
	// 需要回收僵尸连接的部署可以显式打开；打开后空闲超时会以
	// DisconnectReasonIdle 上报，与"对端断开"区分开。
	IdleTimeoutMs uint32
	// ServerWriteTimeoutMs 是服务端写单个客户端的超时0 表示不设超时。
	ServerWriteTimeoutMs uint32
	// ListenBacklog 是 Windows 命名管道的并发 Accept 槽位数
	//
	// 命名管道没有内核 backlog：go-winio 的 listener 在任一时刻只维护
	// **一个**可连接实例（listenerRoutine 收到 Accept 请求才建下一个并阻塞在
	// ConnectNamedPipe）。因此"同时有 N 个客户端发起连接"时，只有 1 个能成功，
	// 其余在默认 2s 内反复撞 ERROR_PIPE_BUSY（实测 16 线程并发首连只有 2/16
	// 成功，16×20 短连接只有 75/320 成功）。
	//
	// C++ 侧的解法是预建并维持 listen_backlog 个管道实例
	// 这里用 N 个并发 Accept goroutine 达到同样效果。默认 128 与 C++ 对齐。
	//
	// 仅 Windows 生效；Linux 由内核 listen() backlog 承担。
	ListenBacklog int
}

// DefaultServerOptions 返回推荐默认值。
func DefaultServerOptions() ServerOptions {
	return ServerOptions{
		MaxConnections:                DefaultMaxConnectionsPerServer,
		MaxPendingPerClient:           DefaultMaxPendingPerClient,
		MaxPendingBytesPerClient:      DefaultMaxPendingBytesPerClient,
		MaxPendingWriteBytesPerClient: DefaultMaxPendingWriteBytesPerClient,
		ReadChunkSize:                 ServerReadChunkSize,
		IdleTimeoutMs:                 DefaultIdleTimeoutMs,
		ServerWriteTimeoutMs:          DefaultServerWriteTimeoutMs,
		ListenBacklog:                 DefaultListenBacklog,
	}
}

// normalize 把零值补齐为推荐默认值。
//
// `MaxConnections` / `MaxPending*` 的 0 在文档与 C++ 侧都表示
// "不限制"（C++ 用 `limit != 0` 判定），所以这里**不能**把 0 改写成默认值
// —— 否则用户按 C++ 习惯写 0，Go 侧会变成"最多 1024 条"，两端语义相反
// （实测 SetOptions{MaxConnections: 0} 之后 GetOptions() 返回 1024）。
// 只有那些"0 不构成合法配置"的字段（读块大小、写超时）才补默认值。
func (o ServerOptions) normalize() ServerOptions {
	if o.ReadChunkSize <= 0 {
		o.ReadChunkSize = ServerReadChunkSize
	}
	if o.ServerWriteTimeoutMs == 0 {
		o.ServerWriteTimeoutMs = DefaultServerWriteTimeoutMs
	}
	// IdleTimeoutMs 的 0 是**有效值**（不设空闲超时），不能补默认值。
	return o
}

// PeerCredentials 是对端进程身份
type PeerCredentials struct {
	// Valid 表示是否成功取到身份。
	Valid bool
	// Pid 是对端进程 ID。
	Pid uint32
	// Uid / Gid 仅 POSIX 可用，Windows 恒为 0。
	Uid uint32
	Gid uint32
}

// isTimeoutError 判断读错误是否来自我们主动设置的 deadline
//
// 需要区分是因为两者的处置完全不同：
//   - 空闲超时：我们自己踢的，记 INFO，与"对端断开"区分开；
//   - 对端断开/读错误：记 ERROR，属于异常。
func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return netErr.Timeout()
	}
	return false
}

// connState 是一条服务端连接上**与平台无关**的全部状态。
//
// 两个平台实现（命名管道 / Unix 域套接字）各嵌入一份，读写循环、
// 帧处理、背压、写队列、关闭语义都只写一份实现在这里。
// 平台文件只保留连接建立/拆除与 I/O 原语
type connState struct {
	cid          ClientId
	conn         net.Conn
	rawRecvBuf   []byte
	writeMu      sync.Mutex
	pendingWrite []byte
	// pendingWriteBytes 是 pendingWrite 的字节数，由 writeMu 保护。
	pendingWriteBytes int
	writeNotify       chan struct{}
	// writeDone 在写 goroutine 退出后关闭，供 Stop/drainAllClients 有界等待。
	writeDone chan struct{}
	// writeClosed 标记连接已关闭：写 goroutine 看到它不再尝试排空。
	// 由 writeMu 保护（与 pendingWrite 同一临界区，避免和 append 竞争）。
	writeClosed bool
	reassembly  FragmentReassembly
	dispatcher  perConnDispatcher
	// 单次读缓冲，按 options.ReadChunkSize 分配。
	readBuf []byte
	// 对端身份在 accept 时取一次并缓存。
	creds PeerCredentials
}

// serverState 是服务端**与平台无关**的全部状态
//
// 平台实现（serverImplWin / serverImplLinux）嵌入它，并只负责：
//   - Start：校验名字、创建平台 listener、启动 accept 循环；
//   - accept 循环：Accept + 连接数上限 + 构造 connState；
//   - Stop：关闭 listener、等待 accept goroutine。
//
// 其余（handleClient / processFrames / dispatch / writeLoop /
// closeClient / SendToClient / 断开回调）全部在这里，避免两平台继续跑偏。
type serverState struct {
	// clientIdCounter 是 ClientId 分配器放下层不放进 serverBase：
	// 它必须跨 Stop/Start 单调递增，永不复用。
	clientIdCounter atomic.Uint64

	// serverBase 提供选项与三类生命周期回调
	serverBase

	mu         sync.Mutex
	clients    map[ClientId]*connState
	callbackMu sync.RWMutex
	callback   ServerRecvDataCallback
	// connected 记录"已建立连接"的数量
	connected atomic.Int64
}

func newServerState() serverState {
	return serverState{clients: make(map[ClientId]*connState)}
}

// setCallback 设置服务端数据回调（线程安全）。
func (s *serverState) setCallback(cb ServerRecvDataCallback) {
	s.callbackMu.Lock()
	s.callback = cb
	s.callbackMu.Unlock()
}

// currentCallback 读取当前数据回调（线程安全）。
func (s *serverState) currentCallback() ServerRecvDataCallback {
	s.callbackMu.RLock()
	cb := s.callback
	s.callbackMu.RUnlock()
	return cb
}

// registerClient 分配 ClientId、登记连接上下文，并触发凭据/连接建立回调。
// 返回 false 表示超过连接数上限（调用方应关闭 conn）。
func (s *serverState) registerClient(conn net.Conn, lookup func(net.Conn) PeerCredentials) (ClientId, *connState, bool) {
	opts := s.currentOptions()
	// 连接数上限的判定与占用必须是**一个原子步骤**。
	if opts.MaxConnections > 0 {
		for {
			current := s.connected.Load()
			if current >= int64(opts.MaxConnections) {
				common.LogWarn("Connection limit reached, rejecting new connection", "limit", opts.MaxConnections)
				return 0, nil, false
			}
			if s.connected.CompareAndSwap(current, current+1) {
				break
			}
		}
	} else {
		s.connected.Add(1)
	}
	ctx := &connState{
		conn: conn,
		// 读缓冲按 options.ReadChunkSize 分配（默认 64KB，非 1MB）。
		readBuf: make([]byte, opts.ReadChunkSize),
		// 写通道与退出信号在连接建立时创建，写 goroutine 在
		// 连接进入 clients 表之前启动（见下方 go s.writeLoop(ctx)）。
		writeNotify: make(chan struct{}, 1),
		writeDone:   make(chan struct{}),
	}
	cid := ClientId(s.clientIdCounter.Add(1))
	ctx.cid = cid
	s.mu.Lock()
	s.clients[cid] = ctx
	s.mu.Unlock()
	go s.writeLoop(ctx)

	// 取对端身份（Linux: SO_PEERCRED / Windows: GetNamedPipeClientProcessId，
	// 均由内核填写、对端不可伪造）。
	s.notifyCredentials(cid, func() PeerCredentials {
		creds := lookup(conn)
		ctx.creds = creds
		return creds
	})
	// 连接建立事件上抛（此时尚未收到任何业务数据）。
	s.notifyConnected(cid)
	return cid, ctx, true
}

// handleClient 是每条连接的读循环，两个平台共用。
func (s *serverState) handleClient(cid ClientId, ctx *connState, running func() bool) {
	common.LogInfo("Server handling client connection", "client_id", cid)
	for running() {
		// 空闲超时改为可配置（0 = 不设超时，与 C++ 的 Linux epoll_wait(-1) /
		// Windows 重叠 I/O 无限等待对齐）。
		if idleMs := s.currentOptions().IdleTimeoutMs; idleMs > 0 && ctx.conn != nil {
			_ = ctx.conn.SetReadDeadline(time.Now().Add(time.Duration(idleMs) * time.Millisecond))
		} else if ctx.conn != nil {
			_ = ctx.conn.SetReadDeadline(time.Time{})
		}
		if len(ctx.readBuf) == 0 {
			ctx.readBuf = make([]byte, s.currentOptions().ReadChunkSize)
		}
		n, err := ctx.conn.Read(ctx.readBuf)
		if err != nil {
			// 区分"我们主动踢的空闲超时"与"对端断开/读错误"。
			if isTimeoutError(err) {
				common.LogInfo("Client idle timeout, disconnecting",
					"client_id", cid, "idle_ms", s.currentOptions().IdleTimeoutMs)
				s.closeClient(cid)
				return
			}
			// 对端有序关闭（EOF / net.ErrClosed）是正常生命周期，不该记 ERROR。
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
				common.LogDebug("Client closed connection", "client_id", cid)
				s.closeClient(cid)
				return
			}
			common.LogError("Server read error for client", "client_id", cid, "error", err)
			s.closeClient(cid)
			return
		}
		common.LogDebug("Server read from client", "client_id", cid, "bytes", n)
		ctx.rawRecvBuf = append(ctx.rawRecvBuf, ctx.readBuf[:n]...)
		if !s.processFrames(cid, ctx) {
			common.LogError("Server processFrames failed for client", "client_id", cid)
			s.closeClient(cid)
			return
		}
	}
	// running 已置 false：Stop() 负责关闭与回调，这里直接退出。
}

func (s *serverState) processFrames(cid ClientId, ctx *connState) bool {
	for {
		before := len(ctx.rawRecvBuf)
		frameType, payload, err := ExtractFrame(&ctx.rawRecvBuf)
		if err != nil {
			if len(ctx.rawRecvBuf) != before {
				// 坏帧头：ExtractFrame 已丢弃 4 字节，立即重试以恢复坏帧之后
				// 的合法帧。
				continue
			}
			// 半帧：一个字节都没消费，等下一次读。
			break
		}
		common.LogDebug("Server processing frame", "client_id", cid,
			"frame_type", fmt.Sprintf("0x%02X", frameType), "payload_len", len(payload))
		switch frameType {
		case MsgData:
			if !s.dispatch(cid, ctx, payload) {
				return false
			}
		case MsgDataFragment:
			totalSize, offset, chunkData, parseErr := ParseFragmentHeader(payload)
			if parseErr != nil {
				common.LogError("Server fragment parse failed", "error", parseErr)
				return false
			}
			// 与客户端共用同一套强制校验（PROTOCOL.md §5）：total_size 不得
			// 中途变化、offset 必须连续、不得越过 total_size。
			complete, fragErr := applyFragment(&ctx.reassembly, totalSize, offset, chunkData)
			if fragErr != nil {
				common.LogError("Server fragment invalid", "client_id", cid, "error", fragErr)
				return false
			}
			if complete {
				whole := ctx.reassembly.Buffer
				ctx.reassembly = FragmentReassembly{}
				if !s.dispatch(cid, ctx, whole) {
					return false
				}
			}
		case MsgBatch:
			subMsgs, parseErr := ParseBatchPayload(payload)
			if parseErr != nil {
				common.LogError("Server batch parse failed", "error", parseErr)
				return false
			}
			for _, sub := range subMsgs {
				// 同一批量帧内的子消息同属一个连接，必须按顺序派发
				if !s.dispatch(cid, ctx, sub) {
					return false
				}
			}
		default:
			common.LogError("Server received unknown frame type",
				"frame_type", fmt.Sprintf("0x%02X", frameType))
			return false
		}
	}
	return true
}

// dispatch 把一条已完整的逻辑消息交给每连接派发器
func (s *serverState) dispatch(cid ClientId, ctx *connState, data []byte) bool {
	payload := make([]byte, len(data))
	copy(payload, data)

	handler := func(msg []byte) *uint32 {
		callback := s.currentCallback()
		if callback == nil {
			n := uint32(len(msg))
			return &n
		}
		cbSend := func(id ClientId, buf []byte) bool {
			return s.SendToClient(id, buf).HasValue()
		}
		return callback(cid, msg, cbSend)
	}
	// schedule 必须回报投递结果，让派发器能回滚 draining。
	schedule := func(task func()) bool {
		if !component.GetCoroutinePoolInstance().Enqueue(task) {
			common.LogWarn("Coroutine pool rejected dispatch task", "client_id", cid)
			return false
		}
		return true
	}
	opts := s.currentOptions()
	// 同时按条数与字节做背压。
	if !ctx.dispatcher.push(payload, opts.MaxPendingPerClient,
		opts.MaxPendingBytesPerClient, handler, schedule) {
		common.LogWarn("Per-connection queue full, closing client",
			"client_id", cid,
			"max_msgs", opts.MaxPendingPerClient,
			"max_bytes", opts.MaxPendingBytesPerClient,
			"pending_bytes", ctx.dispatcher.pendingBytesTotal())
		return false
	}
	return true
}

// signalWriterLocked 唤醒每连接写 goroutine。调用方必须持有 ctx.writeMu。
// 通道容量 1：已有待处理信号时直接丢弃本次通知即可（写者会一次性排空队列）。
func signalWriterLocked(ctx *connState) {
	select {
	case ctx.writeNotify <- struct{}{}:
	default:
	}
}

// writeLoop 是每连接的唯一写者
//
// 设计要点：
//   - `SendToClient` 只在 writeMu 内追加 + 唤醒，绝不阻塞在 conn.Write 上；
//   - 同一连接的帧永远由这一个 goroutine 按字节顺序写出，天然不会交错；
//   - 写超时/连接关闭时清空队列并关连接，避免陈旧半帧拼入后续数据；
//   - `writeClosed` 在 writeMu 内设置，保证与 append 互斥。
func (s *serverState) writeLoop(ctx *connState) {
	defer close(ctx.writeDone)
	for {
		// 等待"有数据"或"连接已关闭"的通知。closeClient 会写 writeClosed
		// 并 signal，所以这里不会在关闭后永久阻塞。
		<-ctx.writeNotify

		for {
			ctx.writeMu.Lock()
			if ctx.writeClosed {
				ctx.writeMu.Unlock()
				return
			}
			if len(ctx.pendingWrite) == 0 {
				ctx.writeMu.Unlock()
				break
			}
			buf := ctx.pendingWrite
			ctx.pendingWrite = nil
			ctx.pendingWriteBytes = 0
			ctx.writeMu.Unlock()

			timeoutMs := s.currentOptions().ServerWriteTimeoutMs
			if timeoutMs > 0 {
				_ = ctx.conn.SetWriteDeadline(time.Now().Add(time.Duration(timeoutMs) * time.Millisecond))
			} else {
				_ = ctx.conn.SetWriteDeadline(time.Time{})
			}

			n, err := ctx.conn.Write(buf)
			if err != nil {
				ctx.writeMu.Lock()
				ctx.pendingWrite = nil
				ctx.pendingWriteBytes = 0
				ctx.writeClosed = true
				ctx.writeMu.Unlock()
				_ = ctx.conn.Close()
				s.closeClient(ctx.cid)
				return
			}
			if n < len(buf) {
				// 部分写：剩余字节放回队首，继续由本 goroutine 写。
				ctx.writeMu.Lock()
				if !ctx.writeClosed {
					rest := make([]byte, 0, len(buf)-n+len(ctx.pendingWrite))
					rest = append(rest, buf[n:]...)
					rest = append(rest, ctx.pendingWrite...)
					ctx.pendingWrite = rest
					ctx.pendingWriteBytes = len(rest)
				}
				ctx.writeMu.Unlock()
			}
		}
	}
}

// closeClient 摘除并关闭连接。写 goroutine 由 writeClosed + signal 退出。
func (s *serverState) closeClient(cid ClientId) {
	s.mu.Lock()
	ctx, ok := s.clients[cid]
	if ok {
		delete(s.clients, cid)
	}
	s.mu.Unlock()
	if ok {
		// 先置 writeClosed 并唤醒写者（它会在锁内看到标志直接退出，
		// 不会尝试把剩余队列排空——对端已经走了），再关连接解除阻塞。
		ctx.writeMu.Lock()
		ctx.writeClosed = true
		ctx.pendingWrite = nil
		ctx.pendingWriteBytes = 0
		ctx.writeMu.Unlock()
		signalWriterLocked(ctx)
		if ctx.conn != nil {
			ctx.conn.Close()
		}
		ctx.dispatcher.dropPartial()
		s.connected.Add(-1)
		// 与 C++ 侧语义一致——连接销毁后触发断开回调。
		s.notifyDisconnected(cid)
	}
}

// drainAllClients 在**服务端自身停止**时摘除并关闭全部连接。
//
// 与 closeClient 的区别：这里对每个连接调 dispatcher.clear()（线程池即将
// 停摆，排队任务不可能再执行，留着队列只会延长对象的生命周期），
// 与 C++ 侧 Stop 路径的 Clear 语义一致。
// 返回被关闭的 ClientId 列表（供调用方在锁外触发断开回调）。
func (s *serverState) drainAllClients() []ClientId {
	s.mu.Lock()
	closedIDs := make([]ClientId, 0, len(s.clients))
	contexts := make([]*connState, 0, len(s.clients))
	for cid, ctx := range s.clients {
		closedIDs = append(closedIDs, cid)
		contexts = append(contexts, ctx)
		delete(s.clients, cid)
	}
	s.mu.Unlock()
	for _, ctx := range contexts {
		// 先置 writeClosed 并唤醒写者，让它跳过排空立即退出；再关连接
		// 解除可能正在进行的 conn.Write 阻塞（Read 由 handleClient 的
		// running() 检查走 closeClient 路径）。
		ctx.writeMu.Lock()
		ctx.writeClosed = true
		ctx.pendingWrite = nil
		ctx.pendingWriteBytes = 0
		ctx.writeMu.Unlock()
		signalWriterLocked(ctx)
		if ctx.conn != nil {
			ctx.conn.Close()
		}
		ctx.dispatcher.clear()
	}
	// 等待写 goroutine 退出，但有界——连接关闭后它们应当立即返回
	// （writeNotify 已 signal，conn 已 Close），超时只用于防御平台层 Close
	// 不唤醒阻塞写的极端情况，绝不因为一个连接拖住整个 Stop。
	waitStart := time.Now()
	timeout := stopWriterWaitTimeout
	for _, ctx := range contexts {
		remaining := timeout - time.Since(waitStart)
		if remaining <= 0 {
			common.LogWarn("Stop: timed out waiting for per-connection writer goroutines")
			break
		}
		timer := time.NewTimer(remaining)
		select {
		case <-ctx.writeDone:
			timer.Stop()
		case <-timer.C:
			common.LogWarn("Stop: timed out waiting for per-connection writer goroutines")
		}
	}
	s.connected.Store(0)
	return closedIDs
}

// stopWriterWaitTimeout 是 Stop 等待写 goroutine 退出的上限。
const stopWriterWaitTimeout = 2 * time.Second

// notifyStopDisconnected 在锁外为 drainAllClients 摘除的连接补发断开回调。
func (s *serverState) notifyStopDisconnected(closedIDs []ClientId) {
	// Stop 也触发断开回调（锁外调用，避免上层在回调里再进 SendToClient 死锁）。
	for _, cid := range closedIDs {
		s.notifyDisconnected(cid)
	}
}

// SendToClient 向指定客户端发送一条逻辑消息：小消息走带锁快速路径，
// 大消息进入每连接的写队列；待发送缓冲超限时异步关闭连接以防止无界内存增长。
func (s *serverState) SendToClient(id ClientId, data []byte) common.BoolResult {
	s.mu.Lock()
	ctx, ok := s.clients[id]
	s.mu.Unlock()
	if !ok {
		return common.ErrBool("client not found")
	}

	opts := s.currentOptions()
	capBytes := opts.MaxPendingWriteBytesPerClient

	if uint32(len(data)) <= FragmentChunkSize {
		frame := BuildFrame(MsgData, data)
		ctx.writeMu.Lock()
		if ctx.writeClosed {
			ctx.writeMu.Unlock()
			return common.ErrBool("client already closed")
		}
		// 写队列字节上限。超限直接关掉慢读者，而不是无限缓冲。
		if capBytes > 0 && ctx.pendingWriteBytes+len(frame) > capBytes {
			common.LogWarn("Write queue full, dropping slow client",
				"client_id", id, "pending_write_bytes", ctx.pendingWriteBytes,
				"incoming", len(frame), "limit", capBytes)
			ctx.writeMu.Unlock()
			// closeClient 会取 writeMu（设置 writeClosed），必须解锁后
			// 再调用；异步化避免在调用方线程里做可能阻塞的 Close。
			go s.closeClient(id)
			return common.ErrBool("write queue full")
		}
		// 只追加 + 唤醒写 goroutine；不再在本调用方线程里 conn.Write。
		// 返回值语义因此变为"已入队"（与 C++ SendToClient 一致）。
		ctx.pendingWrite = append(ctx.pendingWrite, frame...)
		ctx.pendingWriteBytes += len(frame)
		signalWriterLocked(ctx)
		ctx.writeMu.Unlock()
		return common.OkBool(true)
	}

	// 多分片路径：整段 append 在同一个 writeMu 临界区内完成，由唯一的写
	// goroutine 顺序写出，天然避免同一 client 的分片流损坏。
	ctx.writeMu.Lock()
	if ctx.writeClosed {
		ctx.writeMu.Unlock()
		return common.ErrBool("client already closed")
	}
	// 先算总帧长，超限就别往队列里塞半截。
	fragTotal := 0
	for left := len(data); left > 0; {
		chunk := int(FragmentChunkSize)
		if left < chunk {
			chunk = left
		}
		fragTotal += int(FrameHeaderSize) + int(FragmentHeaderSize) + chunk
		left -= chunk
	}
	if capBytes > 0 && ctx.pendingWriteBytes+fragTotal > capBytes {
		common.LogWarn("Write queue full (fragmented), dropping slow client",
			"client_id", id, "pending_write_bytes", ctx.pendingWriteBytes,
			"incoming", fragTotal, "limit", capBytes)
		ctx.writeMu.Unlock()
		go s.closeClient(id)
		return common.ErrBool("write queue full")
	}
	offset := 0
	remaining := len(data)
	for remaining > 0 {
		chunkSize := int(FragmentChunkSize)
		if remaining < chunkSize {
			chunkSize = remaining
		}
		chunk := data[offset : offset+chunkSize]
		fragmentPayload := BuildFragmentPayload(uint32(len(data)), uint32(offset), chunk)
		frame := BuildFrame(MsgDataFragment, fragmentPayload)
		ctx.pendingWrite = append(ctx.pendingWrite, frame...)
		ctx.pendingWriteBytes += len(frame)
		offset += chunkSize
		remaining -= chunkSize
	}
	signalWriterLocked(ctx)
	ctx.writeMu.Unlock()
	return common.OkBool(true)
}

// perConnDispatcher 是每连接串行派发器
//
// 这里用 leader/follower 模型保证**同一连接严格 FIFO**、不同连接完全并行，
// 并按 ServerRecvDataCallback 的文档语义处理返回值：
//   - nil        -> 数据不完整，保留字节等待后续拼接；
//   - *0         -> 数据不合法，整段丢弃；
//   - *n (n<len) -> 消费 n 字节，剩余保留。
//
// queuedMessage 是派发队列元素：单调序号 + 消息体。
type queuedMessage struct {
	seq  uint64
	data []byte
}

type perConnDispatcher struct {
	mu           sync.Mutex
	queue        []queuedMessage
	nextSeq      uint64
	unconsumed   []byte
	pendingBytes int
	draining     bool
}

// push 放入一条待派发消息。
//
// 同一连接严格 FIFO；返回 false 表示队列超限或投递失败，调用方应关闭该连接。
func (d *perConnDispatcher) push(data []byte, maxPending int, maxPendingBytes int,
	handler func([]byte) *uint32, schedule func(func()) bool) bool {
	var pushSeq uint64
	var becameLeader bool

	d.mu.Lock()
	if maxPending > 0 && len(d.queue) >= maxPending {
		d.mu.Unlock()
		return false
	}
	// 按字节限。maxPending 数的是"条数"，而单条最大 1MB。
	// pendingBytes 是"队列 + unconsumed"的总账本，
	// 入队判定必须包含 unconsumed，否则回调反复返回 nil 时可无限增长。
	if maxPendingBytes > 0 && d.pendingBytes+len(data) > maxPendingBytes {
		d.mu.Unlock()
		return false
	}
	d.pendingBytes += len(data)
	pushSeq = d.nextSeq
	d.nextSeq++
	d.queue = append(d.queue, queuedMessage{seq: pushSeq, data: data})
	if d.draining {
		d.mu.Unlock()
		return true
	}
	becameLeader = true
	d.draining = true
	d.mu.Unlock()

	if !schedule(func() { d.drain(handler) }) {
		// 投递失败。必须回滚，否则 draining 永久为 true、队列成静默黑洞
		// （实测 push#1=true push#2=true pending=2 executed=0）。
		// 按序号精确删除本次追加的元素；如果本次没有成为 leader，
		// 说明已有 leader 在排空，不能把 draining 复位。
		d.mu.Lock()
		for i, item := range d.queue {
			if item.seq == pushSeq {
				d.pendingBytes -= len(item.data)
				if d.pendingBytes < 0 {
					d.pendingBytes = 0
				}
				d.queue = append(d.queue[:i], d.queue[i+1:]...)
				break
			}
		}
		if becameLeader {
			d.draining = false
		}
		d.mu.Unlock()
		return false
	}
	return true
}

// pendingBytesTotal 返回当前待派发消息的总字节数
//
// pendingBytes 已包含 unconsumed，这里不再重复相加。
func (d *perConnDispatcher) pendingBytesTotal() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pendingBytes
}

// drain 是 leader 循环：一直处理到队列为空才放弃 leader 身份。
func (d *perConnDispatcher) drain(handler func([]byte) *uint32) {
	for {
		d.mu.Lock()
		if len(d.queue) == 0 {
			d.draining = false
			d.mu.Unlock()
			return
		}
		queued := d.queue[0]
		d.queue = d.queue[1:]
		// 防止 d.queue[1:] 长期持有底层数组、让已处理消息的字节无法回收。
		if len(d.queue) == 0 {
			d.queue = nil
		}
		item := queued.data
		// 出队时同步扣减字节计数，否则计数器只增不减。
		d.pendingBytes -= len(item)
		if d.pendingBytes < 0 {
			d.pendingBytes = 0
		}
		if len(d.unconsumed) > 0 {
			merged := make([]byte, 0, len(d.unconsumed)+len(item))
			merged = append(merged, d.unconsumed...)
			merged = append(merged, item...)
			// unconsumed 已并入本次处理，必须从账本移除，否则会与
			// 下文的重新记账重复计算。
			d.pendingBytes -= len(d.unconsumed)
			if d.pendingBytes < 0 {
				d.pendingBytes = 0
			}
			d.unconsumed = nil
			item = merged
		}
		d.mu.Unlock()

		consumed, panicked := safeRunHandler(handler, item)
		if panicked {
			// 回调 panic。这条消息已经完整收到，但处理失败，只能整条
			// 丢弃；**绝不能**按"数据不完整"把它塞进 unconsumed —— 那会让
			// 后续每一条消息都拼上这段垃圾（实测下一条变成 "panic-megood"）。
			// 与 C++ 侧 Drain 的 `catch (...) { continue; }` 语义一致。
			continue
		}
		if consumed == nil {
			// 数据不完整：保留全部字节等待后续拼接。
			// 保留的字节必须计入 pendingBytes，否则可无限增长。
			d.mu.Lock()
			d.pendingBytes += len(item)
			d.unconsumed = append(d.unconsumed, item...)
			d.mu.Unlock()
			continue
		}
		if *consumed == 0 || int(*consumed) > len(item) {
			// 数据不合法（含 consumed > size 的非法返回值）：整段丢弃。
			continue
		}
		if int(*consumed) < len(item) {
			d.mu.Lock()
			remain := item[*consumed:]
			d.pendingBytes += len(remain)
			d.unconsumed = append(d.unconsumed[:0], remain...)
			d.mu.Unlock()
		}
	}
}

// clear 在**服务端自身停止**（Stop）时清空全部内部状态。
//
// 连接级关闭请用 dropPartial()：那才是"对端走了，但我已经收到的消息仍应
// 交付"的正确语义（与 C++ 侧 PerConnectionDispatcher::Clear / DropPartial
// 的区分一致）。
func (d *perConnDispatcher) clear() {
	d.mu.Lock()
	d.queue = nil
	d.unconsumed = nil
	d.pendingBytes = 0
	d.nextSeq = 0
	d.mu.Unlock()
}

// dropPartial 只丢弃"未消费的残缺字节"，**保留队列里已完整收到的消息**。
func (d *perConnDispatcher) dropPartial() {
	d.mu.Lock()
	if len(d.unconsumed) > 0 {
		d.pendingBytes -= len(d.unconsumed)
		if d.pendingBytes < 0 {
			d.pendingBytes = 0
		}
		d.unconsumed = nil
	}
	d.mu.Unlock()
}

// pending 返回当前待派发消息数（诊断用）。
func (d *perConnDispatcher) pending() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.queue)
}

// applyFragment 校验并写入一个分片，返回重组是否已完成。
//
// PROTOCOL.md §5 的强制要求在这里统一实现，客户端与两个平台的服务端共用：
//   - 同一消息的 total_size 中途不得变化；
//   - offset 必须精确等于已接收字节数（拒绝重复分片与空洞分片）；
//   - offset + chunk 不得越过 total_size。
func applyFragment(r *FragmentReassembly, totalSize, offset uint32, chunk []byte) (bool, error) {
	if offset == 0 {
		r.Reset(totalSize)
	} else if r.Total != totalSize {
		return false, fmt.Errorf("fragment total_size changed mid-stream: %d -> %d", r.Total, totalSize)
	}
	if !r.ValidateOffset(offset, len(chunk)) {
		return false, fmt.Errorf("fragment offset out of order or overflow: offset=%d next=%d chunk=%d",
			offset, r.NextOffset, len(chunk))
	}
	copy(r.Buffer[offset:], chunk)
	r.Received += uint32(len(chunk))
	r.NextOffset = offset + uint32(len(chunk))
	return r.IsComplete(), nil
}

// safeRunHandler 调用用户回调并吞掉 panic——用户的 bug 不该掀翻服务端。
func safeRunHandler(handler func([]byte) *uint32, data []byte) (consumed *uint32, panicked bool) {
	if handler == nil {
		return nil, false
	}
	defer func() {
		if r := recover(); r != nil {
			common.LogError("Server data callback panicked", "panic", r)
			consumed = nil
			panicked = true
		}
	}()
	return handler(data), false
}

// serverBase 承载两个平台实现共用的服务端状态与回调
type serverBase struct {
	optMu   sync.RWMutex
	options ServerOptions

	cbMu       sync.RWMutex
	onConn     func(ClientId)
	onDisc     func(ClientId)
	onCreds    func(ClientId, PeerCredentials)
	peerLookup func(any) PeerCredentials
}

// initBase 初始化内嵌的共用状态。
func (b *serverBase) initBase() {
	b.options = DefaultServerOptions()
}

// SetOptions 设置服务端参数须在 Start 前调用。
func (b *serverBase) SetOptions(opts ServerOptions) {
	b.optMu.Lock()
	b.options = opts.normalize()
	b.optMu.Unlock()
}

// GetOptions 读取当前服务端参数。
func (b *serverBase) GetOptions() ServerOptions {
	b.optMu.RLock()
	defer b.optMu.RUnlock()
	return b.options
}

func (b *serverBase) currentOptions() ServerOptions {
	return b.GetOptions()
}

// SetConnectedCallback 注册连接建立回调
func (b *serverBase) SetConnectedCallback(cb func(ClientId)) {
	b.cbMu.Lock()
	b.onConn = cb
	b.cbMu.Unlock()
}

// SetDisconnectedCallback 注册连接断开回调
//
// 主动 Stop 也会为每个存量连接触发一次。
func (b *serverBase) SetDisconnectedCallback(cb func(ClientId)) {
	b.cbMu.Lock()
	b.onDisc = cb
	b.cbMu.Unlock()
}

// SetCredentialsCallback 注册对端身份回调
func (b *serverBase) SetCredentialsCallback(cb func(ClientId, PeerCredentials)) {
	b.cbMu.Lock()
	b.onCreds = cb
	b.cbMu.Unlock()
}

// notifyConnected 触发连接建立回调，带 recover 保护。
func (b *serverBase) notifyConnected(cid ClientId) {
	b.cbMu.RLock()
	cb := b.onConn
	b.cbMu.RUnlock()
	if cb == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			common.LogError("Connected callback panicked", "client_id", cid, "panic", r)
		}
	}()
	cb(cid)
}

// notifyDisconnected 触发断开回调，带 recover 保护。
func (b *serverBase) notifyDisconnected(cid ClientId) {
	b.cbMu.RLock()
	cb := b.onDisc
	b.cbMu.RUnlock()
	if cb == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			common.LogError("Disconnected callback panicked", "client_id", cid, "panic", r)
		}
	}()
	cb(cid)
}

// notifyCredentials 触发对端身份回调，带 recover 保护。
//
// 只有注册了回调才调用 peerLookup——避免在没人关心时付系统调用的代价。
func (b *serverBase) notifyCredentials(cid ClientId, lookup func() PeerCredentials) {
	b.cbMu.RLock()
	cb := b.onCreds
	b.cbMu.RUnlock()
	if cb == nil {
		return
	}
	var creds PeerCredentials
	if lookup != nil {
		creds = lookup()
	}
	defer func() {
		if r := recover(); r != nil {
			common.LogError("Credentials callback panicked", "client_id", cid, "panic", r)
		}
	}()
	cb(cid, creds)
}
