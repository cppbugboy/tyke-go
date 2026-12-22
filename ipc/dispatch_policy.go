package ipc

// 本文件是**每连接派发策略**：队列上限、字节账本、批量帧原子入队。
//
// 为什么它需要认识协议：批量帧的队列上限必须**按整帧判定一次**，而拆分成
// 子消息发生在排空（drain）时刻——若在入队时就拆开逐条判定，会出现"前几条
// 进队、最后一条超限"的半套消息。因此这里是传输/协议边界上唯一允许调用
// 协议解析（ParseBatchPayload）的地方，已由 arch_guard 显式豁免。

import (
	"sync"
	"time"

	"github.com/cppbugboy/tyke-go/common"
	"github.com/cppbugboy/tyke-go/component"
	"github.com/cppbugboy/tyke-go/protocol"
)

// dispatch 把一条完整单元交给每连接派发器。
//
// batch=true 表示 data 是整条批量帧载荷：队列上限只按整帧判定一次（见
// perConnDispatcher.push），排空时才切分逐条交付。
func (s *serverState) dispatch(cid ClientId, ctx *connState, data []byte, batch bool) bool {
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
		opts.MaxPendingBytesPerClient, handler, schedule, batch) {
		common.LogWarn("Per-connection queue full, closing client",
			"client_id", cid,
			"max_msgs", opts.MaxPendingPerClient,
			"max_bytes", opts.MaxPendingBytesPerClient,
			"pending_bytes", ctx.dispatcher.pendingBytesTotal())
		// 先把原始消息交给上层：它可能回一条 kOverloaded，让对端知道
		// 是"过载可重试"而不是"服务端故障"。未注册回调时直接关闭连接。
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

			// 服务端写超时固定 10s：对端不读时不能让写者永久阻塞。
			// C++ 侧靠 IOCP/epoll 的非阻塞写 + 待写队列上限达到同样效果，
			// 因此不暴露成配置项（露出来只会造成"两边参数不等价"的误用）。
			_ = ctx.conn.SetWriteDeadline(time.Now().Add(serverWriteTimeout))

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
func (s *serverState) SendToClient(id ClientId, data []byte) common.BoolResult {
	s.mu.Lock()
	ctx, ok := s.clients[id]
	s.mu.Unlock()
	if !ok {
		return common.ErrBool("client not found")
	}

	opts := s.currentOptions()
	capBytes := opts.MaxPendingWriteBytesPerClient

	if uint32(len(data)) <= protocol.FragmentChunkSize {
		frame := protocol.BuildFrame(protocol.MsgData, data)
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
		return common.ErrBool("write queue full")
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
// queuedMessage 是派发队列元素：单调序号 + 消息体 + 批量帧标志。
type queuedMessage struct {
	seq  uint64
	data []byte
	// batch 为 true 时，data 是一条批量帧载荷（多个 [4B len][msg] 子消息），
	// 排空时先切分再逐条交付。
	batch bool
}

type perConnDispatcher struct {
	mu           sync.Mutex
	queue        []queuedMessage
	nextSeq      uint64
	unconsumed   []byte
	pendingBytes int
	draining     bool
}

// push 放入一条待派发单元。
//
// 同一连接严格 FIFO；返回 false 表示队列超限或投递失败，调用方应关闭该连接。
//
// batch=true 时 data 是"整条批量帧载荷"：队列上限**只按整帧判定一次**，
// 排空时再切分逐条交付。若拆成子消息逐条入队，前面几条被接受、最后一条
// 超限时，对端只会收到半套批量消息。
func (d *perConnDispatcher) push(data []byte, maxPending int, maxPendingBytes int,
	handler func([]byte) *uint32, schedule func(func()) bool, batch bool) bool {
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
	d.queue = append(d.queue, queuedMessage{seq: pushSeq, data: data, batch: batch})
	if d.draining {
		d.mu.Unlock()
		return true
	}
	becameLeader = true
	d.draining = true
	d.mu.Unlock()

	if !schedule(func() { d.drain(handler) }) {
		// 投递失败。必须回滚，否则 draining 会永久保持 true，后续入队的
		// 消息既不会被排空也不会报错，队列成为静默黑洞。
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
		isBatch := queued.batch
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

		// 批量帧：整帧已在入队时判定过一次上限，这里切分后逐条交付。
		if isBatch {
			subMsgs, err := protocol.ParseBatchPayload(item)
			if err != nil {
				common.LogWarn("Batch payload invalid in dispatcher, dropping whole frame", "error", err)
				continue
			}
			for _, sub := range subMsgs {
				if _, panicked := safeRunHandler(handler, sub); panicked {
					// 单条子消息 panic 不影响后续子消息。
					continue
				}
			}
			continue
		}

		consumed, panicked := safeRunHandler(handler, item)
		if panicked {
			// 回调 panic。这条消息已经完整收到，但处理失败，只能整条
			// 丢弃；**绝不能**按"数据不完整"把它塞进 unconsumed —— 那会让
			// 后续每一条消息都拼上这段垃圾。与 C++ 侧 Drain 的
			// `catch (...) { continue; }` 语义一致。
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
