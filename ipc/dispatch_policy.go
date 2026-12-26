package ipc

// 本文件是**每连接派发策略**：队列上限、字节账本、批量帧原子入队、跨连接/进程
// 容量预算计费、过载回包免预算、写预算与延迟唤醒（deferred dispatch）。
//
// 为什么它需要认识协议：批量帧的队列上限必须**按整帧判定一次**，而拆分成
// 子消息发生在排空（drain）时刻——若在入队时就拆开逐条判定，会出现"前几条
// 进队、最后一条超限"的半套消息。因此这里是传输/协议边界上唯一允许调用
// 协议解析（ParseBatchPayload）的地方，已由 arch_guard 显式豁免。
//
// 计费点与释放点（与 C++ `ipc_dispatch_queue.h`、Rust `dispatch.rs` 对齐）：
//   - 待派发：完整逻辑消息入队时按消息字节数先占服务端级预算、再占进程级预算，
//     任一失败回滚已占用的另一路；条目出队交付时、clear() 丢弃时、投递失败
//     回滚时按入队字节归还。
//   - 待写：SendToClient 把整帧（小消息 1 帧；大消息为全部分片帧总长）入队时
//     先占服务端级写预算、再占进程级预算；写 goroutine 写出后按已写字节归还，
//     连接关闭时按该连接保留额度（reserved）归还。豁免连接与过载回包不计费。

import (
	"fmt"
	"sync"
	"time"

	"github.com/cppbugboy/tyke-go/common"
	"github.com/cppbugboy/tyke-go/component"
	"github.com/cppbugboy/tyke-go/protocol"
)

// dispatch 把一条完整单元交给每连接派发器。
//
// batch=true 表示 data 是整条批量帧载荷：队列上限只按整帧判定一次（见
// perConnDispatcher.pushBudgeted），排空时才切分逐条交付。
func (s *serverState) dispatch(cid ClientId, ctx *connState, data []byte, batch bool) bool {
	if ctx.isClosing() {
		// 过载回包已入队：后续帧不再派发（与 C++ DispatchMessage 一致）。
		return false
	}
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
	// 同时按条数与字节做背压；跨连接预算在入队时原子占用。
	if !ctx.dispatcher.pushBudgeted(payload, opts.MaxPendingPerClient,
		opts.MaxPendingBytesPerClient, handler, schedule, batch,
		&s.budget.Dispatch, &processBudget, ctx.exempt.Load()) {
		common.LogWarn("Per-connection queue full, closing client",
			"client_id", cid,
			"max_msgs", opts.MaxPendingPerClient,
			"max_bytes", opts.MaxPendingBytesPerClient,
			"pending_bytes", ctx.dispatcher.pendingBytesTotal())
		if batch {
			// 批量帧不回调，直接失败关闭（与 C++/Rust 一致）。
			return false
		}
		// 先把原始消息交给上层：它可能回一条 kOverloaded，让对端知道
		// 是"过载可重试"而不是"服务端故障"。未注册回调时直接关闭连接。
		// 回调内同步 SendToClient 的过载回包免写预算并让连接进入 closing。
		s.notifyOverload(cid, payload)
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

// releaseWriteBudgetLocked 归还 n 字节写预算（不超过该连接已保留的额度）。
// 调用方必须持有 ctx.writeMu。
func (s *serverState) releaseWriteBudgetLocked(ctx *connState, n int) {
	released := n
	if released > ctx.reserved {
		released = ctx.reserved
	}
	if released <= 0 {
		return
	}
	ctx.reserved -= released
	s.budget.Write.Release(int64(released))
	processBudget.Release(int64(released))
}

// reserveWriteBudgetLocked 占用 total 字节写预算（先服务端级、再进程级，
// 后者失败回滚前者）。豁免连接与过载回包不计费。成功返回空串，失败返回
// Overloaded 文案。调用方必须持有 ctx.writeMu。
func (s *serverState) reserveWriteBudgetLocked(id ClientId, ctx *connState, total int, exempt bool, isOverloadReply bool) string {
	if exempt || isOverloadReply {
		return ""
	}
	if !s.budget.Write.TryReserve(int64(total)) {
		return fmt.Sprintf("server write budget exhausted: %d", id)
	}
	if !processBudget.TryReserve(int64(total)) {
		s.budget.Write.Release(int64(total))
		return fmt.Sprintf("process write budget exhausted: %d", id)
	}
	ctx.reserved += total
	return ""
}

// writeLoop 是每连接的唯一写者
//
// 设计要点：
//   - `SendToClient` 只在 writeMu 内追加 + 唤醒，绝不阻塞在 conn.Write 上；
//   - 同一连接的帧永远由这一个 goroutine 按字节顺序写出，天然不会交错；
//   - 写超时/连接关闭时清空队列并关连接，避免陈旧半帧拼入后续数据；
//   - `writeClosed` 在 writeMu 内设置，保证与 append 互斥；
//   - 写预算：写完一批且队列已空时归还该连接全部 reserved；队列非空时按已写
//     字节归还；连接关闭/写失败时归还剩余 reserved；
//   - closing（过载回包已入队）：把 pendingWrite 写空后关闭连接。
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
				if ctx.closing {
					// 过载回包已全部写出：与 C++ 侧一致先半关闭发送方向并
					// 排空对端仍在写入的数据，避免带未读数据直接 Close
					// 触发 RST 把已写出的回包丢掉；超过 linger 时限兜底关闭。
					ctx.writeMu.Unlock()
					s.lingerClose(ctx)
					s.closeClient(ctx.cid)
					return
				}
				ctx.writeMu.Unlock()
				break
			}
			buf := ctx.pendingWrite
			ctx.pendingWrite = nil
			ctx.pendingWriteBytes = 0
			ctx.writeMu.Unlock()

			// 服务端写超时固定 10s：对端不读时不能让写者永久阻塞。
			// C++ 侧靠 IOCP/epoll 的非阻塞写 + 待写队列上限达到同样效果，
			// 因此不暴露成配置项（露出来只会造成"两边参数不等价"的误用）。
			_ = ctx.conn.SetWriteDeadline(time.Now().Add(serverWriteTimeout))

			n, err := ctx.conn.Write(buf)
			if err != nil {
				ctx.writeMu.Lock()
				s.releaseWriteBudgetLocked(ctx, ctx.reserved)
				ctx.pendingWrite = nil
				ctx.pendingWriteBytes = 0
				ctx.writeClosed = true
				ctx.writeMu.Unlock()
				_ = ctx.conn.Close()
				s.closeClient(ctx.cid)
				return
			}
			if n < len(buf) {
				// 短写且无错误违反 net.Conn 契约：流状态不可继续，显式关闭并回收连接，
				// 不把残缺帧留给后续写入（与客户端写策略一致）。
				common.LogError("Server write short", "client_id", ctx.cid, "written", n, "want", len(buf))
				ctx.writeMu.Lock()
				s.releaseWriteBudgetLocked(ctx, ctx.reserved)
				ctx.pendingWrite = nil
				ctx.pendingWriteBytes = 0
				ctx.writeClosed = true
				ctx.writeMu.Unlock()
				_ = ctx.conn.Close()
				s.closeClient(ctx.cid)
				return
			}
			ctx.writeMu.Lock()
			if len(ctx.pendingWrite) == 0 {
				// 已把本连接待写缓冲写空：归还全部保留额度。
				s.releaseWriteBudgetLocked(ctx, ctx.reserved)
				if ctx.closing {
					ctx.writeMu.Unlock()
					s.lingerClose(ctx)
					s.closeClient(ctx.cid)
					return
				}
			} else {
				// 仍有待写数据：只归还刚写出的字节。
				s.releaseWriteBudgetLocked(ctx, n)
			}
			ctx.writeMu.Unlock()
		}
	}
}

// lingerCloseBudget 是过载回包写完后等待对端关闭的上限（对齐 C++ kLingerCloseTimeout）。
const lingerCloseBudget = time.Second

// lingerClose 在过载回包已全部写出后，半关闭发送方向并短暂排空对端写入，
// 直到对端关闭或超过 lingerCloseBudget。带未读数据直接 Close 会让流式套接字
// 发出 RST 并把已写出的回包丢掉；先 shutdown(SHUT_WR) 可让回包 + FIN 正常送达。
func (s *serverState) lingerClose(ctx *connState) {
	cw, ok := ctx.conn.(interface{ CloseWrite() error })
	if !ok {
		return
	}
	_ = cw.CloseWrite()
	deadline := time.Now().Add(lingerCloseBudget)
	for {
		remain := time.Until(deadline)
		if remain <= 0 {
			return
		}
		_ = ctx.conn.SetReadDeadline(time.Now().Add(remain))
		buf := ctx.readBuf
		if len(buf) == 0 {
			buf = make([]byte, 1024)
		}
		n, err := ctx.conn.Read(buf)
		if err != nil || n == 0 {
			return
		}
	}
}

// closeClient 摘除并关闭连接。写 goroutine 由 writeClosed + signal 退出。
//
// 连接级关闭：归还该连接尚保留的全部写预算；派发队列走 close(false)
// ——拒收新消息、保留已完整收到的条目由 drain 交付并归还预算。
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
		s.releaseWriteBudgetLocked(ctx, ctx.reserved)
		ctx.pendingWrite = nil
		ctx.pendingWriteBytes = 0
		ctx.writeMu.Unlock()
		signalWriterLocked(ctx)
		if ctx.conn != nil {
			ctx.conn.Close()
		}
		ctx.dispatcher.close(false)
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
		s.releaseWriteBudgetLocked(ctx, ctx.reserved)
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

// ConnectedClientCount 返回当前已建立（尚未断开）的连接数。
//
// 口径与 C++ 侧 `IpcServer::GetConnectedClientCount()`（平台实现里的
// `connected_count_`）一致：预创建但尚未被客户端连上的监听实例不计入。
// 连接到断开回调触发之间，计数会先减一——这与 C++ 的顺序相同。
func (s *serverState) ConnectedClientCount() int {
	n := s.connected.Load()
	if n < 0 {
		return 0
	}
	return int(n)
}

// SendToClient 向指定客户端发送一条逻辑消息：小消息走带锁快速路径，
// 大消息进入每连接的写队列；待发送缓冲超限时异步关闭连接以防止无界内存增长。
//
// 跨连接/进程写预算：非豁免连接、非过载回包在入队时按整帧字节占用，
// 预算不足返回 Overloaded（不关闭连接）；豁免连接与过载回包不计费。
// 过载回包入队后连接进入 closing：写完回包由写 goroutine 关闭。
func (s *serverState) SendToClient(id ClientId, data []byte) common.BoolResult {
	// 与编码/解码/客户端写入同一逻辑消息上限；用 64 位比较，先验边界再分配。
	if uint64(len(data)) > uint64(common.MaxMessageLen) {
		return common.ErrBoolCode(common.TransportErrorMessageTooLarge,
			fmt.Sprintf("message size %d exceeds limit %d", len(data), common.MaxMessageLen))
	}
	s.mu.Lock()
	ctx, ok := s.clients[id]
	s.mu.Unlock()
	if !ok {
		return common.ErrBoolCode(common.TransportErrorNotFound, fmt.Sprintf("client not found: %d", id))
	}

	opts := s.currentOptions()
	capBytes := opts.MaxPendingWriteBytesPerClient

	if uint64(len(data)) <= uint64(protocol.FragmentChunkSize) {
		frame := protocol.BuildFrame(protocol.MsgData, data)
		ctx.writeMu.Lock()
		if ctx.writeClosed || ctx.closing {
			ctx.writeMu.Unlock()
			return common.ErrBoolCode(common.TransportErrorPeerClosed, fmt.Sprintf("client already closed: %d", id))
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
			return common.ErrBoolCode(common.TransportErrorOverloaded, fmt.Sprintf("write queue full: %d", id))
		}
		exempt := ctx.exempt.Load()
		isOverloadReply := s.isOverloadTarget(id)
		if msg := s.reserveWriteBudgetLocked(id, ctx, len(frame), exempt, isOverloadReply); msg != "" {
			ctx.writeMu.Unlock()
			return common.ErrBoolCode(common.TransportErrorOverloaded, msg)
		}
		// 只追加 + 唤醒写 goroutine；不再在本调用方线程里 conn.Write。
		// 返回值语义因此变为"已入队"（与 C++ SendToClient 一致）。
		ctx.pendingWrite = append(ctx.pendingWrite, frame...)
		ctx.pendingWriteBytes += len(frame)
		signalWriterLocked(ctx)
		if isOverloadReply {
			// 过载回包已入队：不再接受新写入，写完由写 goroutine 关闭连接。
			ctx.closing = true
		}
		ctx.writeMu.Unlock()
		return common.OkBool(true)
	}

	// 多分片路径：整段 append 在同一个 writeMu 临界区内完成，由唯一的写
	// goroutine 顺序写出，天然避免同一 client 的分片流损坏。
	ctx.writeMu.Lock()
	if ctx.writeClosed || ctx.closing {
		ctx.writeMu.Unlock()
		return common.ErrBoolCode(common.TransportErrorPeerClosed, fmt.Sprintf("client already closed: %d", id))
	}
	// 先算总帧长，超限就别往队列里塞半截。
	fragTotal := 0
	for left := len(data); left > 0; {
		chunk := int(protocol.FragmentChunkSize)
		if left < chunk {
			chunk = left
		}
		fragTotal += int(protocol.FrameHeaderSize) + int(protocol.FragmentHeaderSize) + chunk
		left -= chunk
	}
	if capBytes > 0 && ctx.pendingWriteBytes+fragTotal > capBytes {
		common.LogWarn("Write queue full (fragmented), dropping slow client",
			"client_id", id, "pending_write_bytes", ctx.pendingWriteBytes,
			"incoming", fragTotal, "limit", capBytes)
		ctx.writeMu.Unlock()
		go s.closeClient(id)
		return common.ErrBoolCode(common.TransportErrorOverloaded, fmt.Sprintf("write queue full: %d", id))
	}
	exempt := ctx.exempt.Load()
	isOverloadReply := s.isOverloadTarget(id)
	if msg := s.reserveWriteBudgetLocked(id, ctx, fragTotal, exempt, isOverloadReply); msg != "" {
		ctx.writeMu.Unlock()
		return common.ErrBoolCode(common.TransportErrorOverloaded, msg)
	}
	offset := 0
	remaining := len(data)
	for remaining > 0 {
		chunkSize := int(protocol.FragmentChunkSize)
		if remaining < chunkSize {
			chunkSize = remaining
		}
		chunk := data[offset : offset+chunkSize]
		fragmentPayload := protocol.BuildFragmentPayload(uint32(len(data)), uint32(offset), chunk)
		frame := protocol.BuildFrame(protocol.MsgDataFragment, fragmentPayload)
		ctx.pendingWrite = append(ctx.pendingWrite, frame...)
		ctx.pendingWriteBytes += len(frame)
		offset += chunkSize
		remaining -= chunkSize
	}
	signalWriterLocked(ctx)
	if isOverloadReply {
		ctx.closing = true
	}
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
// 跨连接公平性：每次 drain 最多处理 kDrainQuantumMsgs 条或 kDrainQuantumBytes
// 字节即把剩余条目重新投到线程池队尾，让出 worker 给其他连接。
// 线程池拒绝时复位 draining、保留条目与已保留额度，并登记到进程级待唤醒表
// （由协程池每完成一个任务做一次 O(1) 唤醒尝试）。
const (
	kDrainQuantumMsgs  = 16
	kDrainQuantumBytes = 256 * 1024
)

// queuedMessage 是派发队列元素：单调序号 + 消息体 + 批量帧标志 + 预算凭证。
type queuedMessage struct {
	seq  uint64
	data []byte
	// batch 为 true 时，data 是一条批量帧载荷（多个 [4B len][msg] 子消息），
	// 排空时先切分再逐条交付。
	batch bool
	// charged 表示是否占用了跨连接预算（豁免连接为 false）。
	charged bool
	// size 是入队时的消息字节数（归还额度时用，独立于 data）。
	size          int
	serverBudget  *BudgetCounter
	processBudget *BudgetCounter
}

type perConnDispatcher struct {
	mu           sync.Mutex
	queue        []queuedMessage
	nextSeq      uint64
	unconsumed   []byte
	pendingBytes int
	// reserved 是已入队条目占用的跨连接预算字节合计（仅 charged 条目）。
	reserved int
	draining bool
	// closed 由 close()/clear() 置位：拒收新消息。
	closed bool
	// provisioned 记录首次入队时保存的 handler/scheduler（延迟唤醒复用）。
	provisioned   bool
	wakeHandler   func([]byte) *uint32
	wakeScheduler func(func()) bool
}

// 进程级待唤醒表（同一队列只保留一条，按指针去重）。
var (
	deferredMu   sync.Mutex
	deferredList []*perConnDispatcher
)

// deferRetry 登记一条待唤醒记录（去重）。
func deferRetry(d *perConnDispatcher) {
	if d == nil {
		return
	}
	deferredMu.Lock()
	for _, existing := range deferredList {
		if existing == d {
			deferredMu.Unlock()
			return
		}
	}
	deferredList = append(deferredList, d)
	deferredMu.Unlock()
}

// removeDeferred 移除一条待唤醒记录（关闭/清空时调用）。
func removeDeferred(d *perConnDispatcher) {
	if d == nil {
		return
	}
	deferredMu.Lock()
	for i, existing := range deferredList {
		if existing == d {
			deferredList = append(deferredList[:i], deferredList[i+1:]...)
			break
		}
	}
	deferredMu.Unlock()
}

// wakeDeferredDispatch 尝试重新投递一条因协程池满/停止而被推迟的排空任务。
//
// 由协程池每完成一个任务调用（单次 O(1)）：取待唤醒表头一条，若队列仍有
// 积压则尝试 kickQueue；失败时 kickQueue 自行重新登记。不在 worker 内循环
// 等待，也不引入轮询线程。
func wakeDeferredDispatch() {
	deferredMu.Lock()
	if len(deferredList) == 0 {
		deferredMu.Unlock()
		return
	}
	d := deferredList[0]
	deferredList = deferredList[1:]
	if len(deferredList) == 0 {
		deferredList = nil
	}
	deferredMu.Unlock()
	if d == nil {
		return
	}
	d.mu.Lock()
	empty := len(d.queue) == 0
	d.mu.Unlock()
	if empty {
		return
	}
	kickQueue(d)
}

// kickQueue 尝试为仍有待处理条目的队列启动 drain 任务。
//
// 返回 false 表示线程池拒绝：此时 draining 已复位，队列条目与其已保留额度
// 原样留给下一次入队或后台唤醒（登记 deferred）。
func kickQueue(d *perConnDispatcher) bool {
	d.mu.Lock()
	if d.draining || len(d.queue) == 0 {
		d.mu.Unlock()
		return true
	}
	handler := d.wakeHandler
	schedule := d.wakeScheduler
	if handler == nil || schedule == nil {
		d.mu.Unlock()
		return false
	}
	d.draining = true
	d.mu.Unlock()

	if !schedule(func() { d.drain(handler, schedule) }) {
		d.mu.Lock()
		d.draining = false
		d.mu.Unlock()
		deferRetry(d)
		return false
	}
	return true
}

// pushBudgeted 放入一条待派发单元（含跨连接预算）。
//
// 顺序：已关闭 → 每连接条数限额 → 每连接字节限额（含 unconsumed）→
// 服务端级预算 → 进程级预算；任一失败回滚已占用的额度，不留半计费状态。
func (d *perConnDispatcher) pushBudgeted(data []byte, maxPending int, maxPendingBytes int,
	handler func([]byte) *uint32, schedule func(func()) bool, batch bool,
	serverBudget *BudgetCounter, processBudget *BudgetCounter, exempt bool) bool {
	var pushSeq uint64
	var becameLeader bool

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return false
	}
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
	n := len(data)
	charged := !exempt && serverBudget != nil
	if charged {
		if !serverBudget.TryReserve(int64(n)) {
			d.mu.Unlock()
			return false
		}
		if processBudget != nil && !processBudget.TryReserve(int64(n)) {
			serverBudget.Release(int64(n))
			d.mu.Unlock()
			return false
		}
		d.reserved += n
	}
	d.pendingBytes += n
	pushSeq = d.nextSeq
	d.nextSeq++
	d.queue = append(d.queue, queuedMessage{
		seq:           pushSeq,
		data:          data,
		batch:         batch,
		charged:       charged,
		size:          n,
		serverBudget:  serverBudget,
		processBudget: processBudget,
	})
	// 记录一次唤醒所需的 handler/scheduler，供延迟唤醒复用。
	if !d.provisioned {
		d.wakeHandler = handler
		d.wakeScheduler = schedule
		d.provisioned = true
	}
	if d.draining {
		d.mu.Unlock()
		return true
	}
	becameLeader = true
	d.draining = true
	d.mu.Unlock()

	if schedule == nil || !schedule(func() { d.drain(handler, schedule) }) {
		// 投递失败。必须回滚，否则 draining 会永久保持 true，后续入队的
		// 消息既不会被排空也不会报错，队列成为静默黑洞。
		// 按序号精确删除本次追加的元素；如果本次没有成为 leader，
		// 说明已有 leader 在排空，不能把 draining 复位。
		d.rollbackPush(pushSeq, becameLeader)
		return false
	}
	return true
}

// rollbackPush 回滚一条投递失败的入队条目：按序号精确删除、归还预算、
// 扣减账本；成为 leader 时复位 draining。不自动重投（与 C++ RollbackPush 一致）。
func (d *perConnDispatcher) rollbackPush(seq uint64, becameLeader bool) {
	d.mu.Lock()
	for i, item := range d.queue {
		if item.seq == seq {
			if item.charged {
				if item.serverBudget != nil {
					item.serverBudget.Release(int64(item.size))
				}
				if item.processBudget != nil {
					item.processBudget.Release(int64(item.size))
				}
				d.reserved -= item.size
				if d.reserved < 0 {
					d.reserved = 0
				}
			}
			d.pendingBytes -= item.size
			if d.pendingBytes < 0 {
				d.pendingBytes = 0
			}
			d.queue = append(d.queue[:i], d.queue[i+1:]...)
			if len(d.queue) == 0 {
				d.queue = nil
			}
			break
		}
	}
	if becameLeader {
		d.draining = false
	}
	d.mu.Unlock()
}

// releaseAllLocked 归还所有已入队条目占用的跨连接预算并清空队列（调用方持锁）。
func (d *perConnDispatcher) releaseAllLocked() {
	for _, item := range d.queue {
		if !item.charged {
			continue
		}
		if item.serverBudget != nil {
			item.serverBudget.Release(int64(item.size))
		}
		if item.processBudget != nil {
			item.processBudget.Release(int64(item.size))
		}
	}
	d.queue = nil
	d.reserved = 0
	d.pendingBytes = 0
}

// pendingBytesTotal 返回当前待派发消息的总字节数
//
// pendingBytes 已包含 unconsumed，这里不再重复相加。
func (d *perConnDispatcher) pendingBytesTotal() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pendingBytes
}

// drain 是 leader 循环：处理直到队列为空或达到一次 quantum 上限。
//
// 同连接严格 FIFO（同一时刻只有一个 drain），每处理约 kDrainQuantumMsgs 条或
// kDrainQuantumBytes 字节即把剩余条目重新投到线程池队尾，让出 worker 给其他连接。
// 不看 closed：连接关闭后已完整收到的条目仍应交付（clear 才丢弃）。
func (d *perConnDispatcher) drain(handler func([]byte) *uint32, schedule func(func()) bool) {
	processedMsgs := 0
	processedBytes := 0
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
		isBatch := queued.batch
		item := queued.data
		// 出队交付时归还跨连接预算并扣减账本。
		if queued.charged {
			if queued.serverBudget != nil {
				queued.serverBudget.Release(int64(queued.size))
			}
			if queued.processBudget != nil {
				queued.processBudget.Release(int64(queued.size))
			}
			d.reserved -= queued.size
			if d.reserved < 0 {
				d.reserved = 0
			}
		}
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

		processedMsgs++
		processedBytes += len(item)

		if isBatch {
			// 批量帧：整帧已在入队时判定过一次上限，这里切分后逐条交付。
			subMsgs, err := protocol.ParseBatchPayload(item)
			if err != nil {
				common.LogWarn("Batch payload invalid in dispatcher, dropping whole frame", "error", err)
			} else {
				for _, sub := range subMsgs {
					// 单条子消息 panic 不影响后续子消息。
					_, _ = safeRunHandler(handler, sub)
				}
			}
		} else {
			consumed, panicked := safeRunHandler(handler, item)
			if !panicked {
				if consumed == nil {
					// 数据不完整：保留全部字节等待后续拼接。
					// 保留的字节必须计入 pendingBytes，否则可无限增长。
					d.mu.Lock()
					d.pendingBytes += len(item)
					d.unconsumed = append(d.unconsumed, item...)
					d.mu.Unlock()
				} else if *consumed != 0 && int(*consumed) <= len(item) {
					if int(*consumed) < len(item) {
						d.mu.Lock()
						remain := item[*consumed:]
						d.pendingBytes += len(remain)
						d.unconsumed = append(d.unconsumed[:0], remain...)
						d.mu.Unlock()
					}
				}
				// *consumed == 0 或 > size：数据不合法，整段丢弃。
				// panicked：回调 panic，这条消息整条丢弃，不写入 unconsumed
				// （与 C++ Drain 的 catch (...) { continue; } 语义一致）。
			}
		}

		if processedMsgs < kDrainQuantumMsgs && processedBytes < kDrainQuantumBytes {
			continue
		}
		// 达到一次 quantum 上限：还有积压就把剩余条目重新排队，让出 worker。
		d.mu.Lock()
		more := len(d.queue) > 0
		if !more {
			d.draining = false
			d.mu.Unlock()
			return
		}
		d.mu.Unlock()
		if schedule == nil {
			// 没有可用的调度器：复位 draining 并登记延迟唤醒，避免队列永久卡死。
			d.mu.Lock()
			d.draining = false
			d.mu.Unlock()
			deferRetry(d)
			return
		}
		if !schedule(func() { d.drain(handler, schedule) }) {
			d.mu.Lock()
			d.draining = false
			d.mu.Unlock()
			deferRetry(d)
		}
		return
	}
}

// close 关闭队列：拒收新消息；dropQueued=true 时连同已入队条目一起丢弃并
// 归还其占用的跨连接预算。
//
// dropQueued=false（连接级关闭）保留已完整收到的条目，仍由 drain 交付并在
// 出队时归还额度；半条残留 unconsumed 无论如何都清掉。若此时没有 leader
// 在排空，则尝试启动一次 drain（线程池拒绝时登记延迟唤醒），避免保留条目
// 与已占额度永久泄漏。
func (d *perConnDispatcher) close(dropQueued bool) {
	d.mu.Lock()
	d.closed = true
	if len(d.unconsumed) > 0 {
		d.pendingBytes -= len(d.unconsumed)
		if d.pendingBytes < 0 {
			d.pendingBytes = 0
		}
		d.unconsumed = nil
	}
	if dropQueued {
		d.releaseAllLocked()
	}
	needKick := !dropQueued && len(d.queue) > 0 && !d.draining
	d.mu.Unlock()
	if dropQueued {
		removeDeferred(d)
		return
	}
	if needKick {
		kickQueue(d)
	}
}

// clear 在**服务端自身停止**（Stop）时清空全部内部状态并归还全部跨连接预算。
//
// 连接级关闭请用 close(false)：那才是"对端走了，但我已经收到的消息仍应
// 交付"的正确语义（与 C++ 侧 PerConnectionDispatcher::Clear / Close 的
// 区分一致）。
func (d *perConnDispatcher) clear() {
	d.mu.Lock()
	d.closed = true
	d.releaseAllLocked()
	d.unconsumed = nil
	d.nextSeq = 0
	d.wakeHandler = nil
	d.wakeScheduler = nil
	d.provisioned = false
	d.mu.Unlock()
	removeDeferred(d)
}

// pending 返回当前待派发消息数（诊断用）。
func (d *perConnDispatcher) pending() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.queue)
}
