package ipc

import (
	"bytes"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tyke-go/component"
)

// =========================================================================
// 发送不阻塞在 conn.Write 上
// =========================================================================

func TestG1_SendToClientDoesNotBlockOnSlowReader(t *testing.T) {
	name := testServerName()
	cidCh := make(chan ClientId, 1)
	srv := startTestServer(t, name, func(ClientId, []byte, ServerSendDataCallback) *uint32 {
		return nil
	}, func(s *IPCServer) {
		s.SetOptions(ServerOptions{
			MaxConnections:                DefaultMaxConnectionsPerServer,
			MaxPendingPerClient:           DefaultMaxPendingPerClient,
			MaxPendingBytesPerClient:      DefaultMaxPendingBytesPerClient,
			MaxPendingWriteBytesPerClient: 64 * 1024 * 1024, // 足够容纳全部测试数据
			ReadChunkSize:                 ServerReadChunkSize,
			ServerWriteTimeoutMs:          5000,
		})
		s.SetConnectedCallback(func(cid ClientId) { cidCh <- cid })
	})

	conn := NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	defer conn.Close()

	var cid ClientId
	select {
	case cid = <-cidCh:
	case <-time.After(3 * time.Second):
		t.Fatal("did not get connected callback")
	}

	// 每条 64KB+1（走两帧分片），100 条并发；对端完全不读，socket 缓冲很快填满，
	// 写 goroutine 会阻塞在 conn.Write 上。此时 SendToClient 仍必须只是入队。
	// （消息不宜再大：-race 下 100 x 200KB 的拷贝/GC 会把单次调用拖到 100ms 级，
	// 那是测试负载噪声，不是"阻塞在写"。）
	const senders = 100
	const size = int(FragmentChunkSize) + 1
	payload := bytes.Repeat([]byte{'q'}, size)

	var slow atomic.Int32
	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; i < senders; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			perStart := time.Now()
			r := srv.SendToClient(cid, payload)
			if time.Since(perStart) > 200*time.Millisecond {
				slow.Add(1)
				t.Logf("SendToClient took %v (should be enqueue-only)", time.Since(perStart))
			}
			if !r.HasValue() {
				t.Logf("SendToClient rejected: %s", r.Err)
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)

	// Stop 必须有界返回：写 goroutine 在写阻塞时必须能被唤醒退出。
	stopStart := time.Now()
	srv.Stop()
	stopElapsed := time.Since(stopStart)

	if slow.Load() > 0 {
		t.Fatalf("G-1 regression: %d/%d SendToClient calls blocked >200ms", slow.Load(), senders)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("G-1 regression: %d concurrent SendToClient took %v", senders, elapsed)
	}
	if stopElapsed > stopWriterWaitTimeout+time.Second {
		t.Fatalf("G-1 regression: Stop took %v with an unresponsive reader", stopElapsed)
	}
	t.Logf("G-1 ok: %d x %dKB enqueued in %v, Stop in %v", senders, size/1024, elapsed, stopElapsed)
}

// TestG1_WriteGoroutineDeliversIntactFrames 验证由唯一写 goroutine 顺序写出时，
// 并发发送的分片消息在接收端完整重组（不撕裂、不丢）。
func TestG1_WriteGoroutineDeliversIntactFrames(t *testing.T) {
	name := testServerName()
	cidCh := make(chan ClientId, 1)
	srv := startTestServer(t, name, func(ClientId, []byte, ServerSendDataCallback) *uint32 {
		return nil
	}, func(s *IPCServer) {
		s.SetOptions(ServerOptions{
			MaxConnections:                DefaultMaxConnectionsPerServer,
			MaxPendingPerClient:           DefaultMaxPendingPerClient,
			MaxPendingBytesPerClient:      DefaultMaxPendingBytesPerClient,
			MaxPendingWriteBytesPerClient: 64 * 1024 * 1024,
			ReadChunkSize:                 ServerReadChunkSize,
			ServerWriteTimeoutMs:          5000,
		})
		s.SetConnectedCallback(func(cid ClientId) { cidCh <- cid })
	})

	conn := NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	defer conn.Close()
	var cid ClientId
	select {
	case cid = <-cidCh:
	case <-time.After(3 * time.Second):
		t.Fatal("did not get connected callback")
	}

	const senders = 16
	const size = 150 * 1024
	errCh := make(chan error, 1)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		got := 0
		// ReadLoop 阻塞直到 got>=senders 或 20s 读超时。
		conn.ReadLoop(func(data []byte) bool {
			if len(data) != size {
				select {
				case errCh <- fmt.Errorf("torn frame: got %d bytes, want %d", len(data), size):
				default:
				}
				return true
			}
			for _, b := range data {
				if b != 'w' {
					select {
					case errCh <- fmt.Errorf("corrupted payload byte %q", b):
					default:
					}
					return true
				}
			}
			got++
			return got >= senders
		}, 20000)
		if got < senders {
			select {
			case errCh <- fmt.Errorf("only %d/%d fragmented messages delivered intact", got, senders):
			default:
			}
		}
	}()

	var sendWG sync.WaitGroup
	for i := 0; i < senders; i++ {
		sendWG.Add(1)
		go func() {
			defer sendWG.Done()
			if r := srv.SendToClient(cid, bytes.Repeat([]byte{'w'}, size)); !r.HasValue() {
				select {
				case errCh <- fmt.Errorf("send rejected: %s", r.Err):
				default:
				}
			}
		}()
	}
	sendWG.Wait()
	select {
	case <-readerDone:
	case <-time.After(25 * time.Second):
		t.Fatal("reader did not finish in time")
	}
	select {
	case err := <-errCh:
		t.Fatal(err)
	default:
	}
	srv.Stop()
	t.Logf("G-1 ok: %d concurrent %dKB fragmented messages delivered intact", senders, size/1024)
}

// TestG1_SlowReaderDroppedWhenWriteQueueFull 验证写队列字节上限：不读的客户端
// 在累积数据超过上限后会被断开（发送返回错误），而不是无限缓冲。
func TestG1_SlowReaderDroppedWhenWriteQueueFull(t *testing.T) {
	name := testServerName()
	cidCh := make(chan ClientId, 1)
	var disconnected atomic.Int32
	srv := startTestServer(t, name, func(ClientId, []byte, ServerSendDataCallback) *uint32 {
		return nil
	}, func(s *IPCServer) {
		s.SetOptions(ServerOptions{
			MaxConnections:                DefaultMaxConnectionsPerServer,
			MaxPendingPerClient:           DefaultMaxPendingPerClient,
			MaxPendingBytesPerClient:      DefaultMaxPendingBytesPerClient,
			MaxPendingWriteBytesPerClient: 1 << 20,
			ReadChunkSize:                 ServerReadChunkSize,
			ServerWriteTimeoutMs:          5000,
		})
		s.SetConnectedCallback(func(cid ClientId) { cidCh <- cid })
		s.SetDisconnectedCallback(func(ClientId) { disconnected.Add(1) })
	})

	conn := NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	defer conn.Close()
	var cid ClientId
	select {
	case cid = <-cidCh:
	case <-time.After(3 * time.Second):
		t.Fatal("did not get connected callback")
	}

	// 每条 64KB 走分片，每个分片帧都计入写队列上限。
	payload := bytes.Repeat([]byte{'z'}, 64*1024)
	failed := false
	deadline := time.Now().Add(10 * time.Second)
	for i := 0; i < 200 && time.Now().Before(deadline); i++ {
		if !srv.SendToClient(cid, payload).HasValue() {
			failed = true
			break
		}
	}
	if !failed {
		t.Fatal("G-1 regression: write queue overflow was never reported for a client that never reads")
	}
	if !waitUntil(func() bool { return disconnected.Load() >= 1 }, 5*time.Second) {
		t.Fatal("G-1 regression: slow reader was not disconnected after queue overflow")
	}
	srv.Stop()
	t.Logf("G-1 ok: slow reader dropped after queue overflow")
}

// =========================================================================
// 派发回滚按序号精确删除
// =========================================================================

func TestG3_RollbackRemovesOwnMessageNotTail(t *testing.T) {
	handlerNoop := func(b []byte) *uint32 { n := uint32(len(b)); return &n }

	// 场景一（draining=true 时 schedule 失败，此路径不触发回滚）：
	// A 执行中，B 走"已有 leader"分支——B 必须保留、A 不受影响，
	// 且 A 结束后 B 仍会被 leader 处理。
	d := &perConnDispatcher{}
	releaseA := make(chan struct{})
	aRan := make(chan struct{})
	var mu sync.Mutex
	var queuedA bool
	scheduleHoldA := func(task func()) bool {
		mu.Lock()
		first := !queuedA
		queuedA = true
		mu.Unlock()
		if first {
			go task() // A 成为 leader；handler 阻塞直到 releaseA。
		}
		return true
	}
	handlerA := func(b []byte) *uint32 {
		close(aRan)
		<-releaseA
		n := uint32(len(b))
		return &n
	}
	if !d.push([]byte("A"), 0, 0, handlerA, scheduleHoldA) {
		t.Fatal("push A failed")
	}
	<-aRan // A 已开始执行，draining = true
	if !d.push([]byte("B"), 0, 0, handlerNoop, func(func()) bool {
		t.Fatal("schedule must not be called while a leader is draining")
		return false
	}) {
		t.Fatal("push B failed")
	}
	close(releaseA)
	if !waitUntil(func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return !d.draining && len(d.queue) == 0
	}, 2*time.Second) {
		t.Fatal("scenario 1: B was not drained by leader A")
	}

	// 场景二（真正命中回滚）：A 的 schedule 调用被阻塞、尚未返回 false，
	// 此时 draining 已置 true；B push 成功；A 的 schedule 随后失败 → 只能删除
	// 本次 push 的 A，B 必须保留，draining 不能复位。
	d2 := &perConnDispatcher{}
	entered := make(chan struct{})
	failNow := make(chan struct{})
	blockingFailSchedule := func(task func()) bool {
		close(entered)
		<-failNow
		return false
	}
	pushA2 := make(chan bool, 1)
	go func() { pushA2 <- d2.push([]byte("A2"), 0, 0, handlerNoop, blockingFailSchedule) }()
	<-entered // schedule 已进入、尚未返回 false；d2.draining 为 true
	if !d2.push([]byte("B2"), 0, 0, handlerNoop, func(func()) bool { return true }) {
		t.Fatal("push B2 failed")
	}
	close(failNow)
	if !waitUntil(func() bool {
		d2.mu.Lock()
		defer d2.mu.Unlock()
		return len(d2.queue) == 1
	}, 2*time.Second) {
		d2.mu.Lock()
		n := len(d2.queue)
		d2.mu.Unlock()
		t.Fatalf("G-3 regression: after rollback pending=%d, want 1 (B2 kept, A2 removed)", n)
	}
	d2.mu.Lock()
	var kept []byte
	if len(d2.queue) == 1 {
		kept = append(kept, d2.queue[0].data...)
	}
	draining := d2.draining
	d2.mu.Unlock()
	if string(kept) != "B2" {
		t.Fatalf("G-3 regression: rollback removed the wrong message; kept %q, want \"B2\"", kept)
	}
	if ok := <-pushA2; ok {
		t.Fatal("scenario 2: push whose schedule failed must return false")
	}
	if string(kept) != "B2" {
		t.Fatalf("G-3 regression: rollback removed the wrong message; kept %q, want \"B2\"", kept)
	}
	if draining {
		t.Fatal("G-3 regression: rollback left draining=true although the leader task was never scheduled")
	}
	// B2 必须仍能被后续 push 触发执行（不能被卡死）。
	var ranB atomic.Int32
	handlerB := func(b []byte) *uint32 { ranB.Add(1); n := uint32(len(b)); return &n }
	okSchedule := func(task func()) bool { go task(); return true }
	if !d2.push([]byte("C2"), 0, 0, handlerB, okSchedule) {
		t.Fatal("push after rollback failed")
	}
	if !waitUntil(func() bool { return ranB.Load() >= 2 }, 2*time.Second) {
		t.Fatalf("messages after rollback only executed %d times, want 2 (B2 then C2)", ranB.Load())
	}
}

func TestG3_UnconsumedCountsAgainstByteCap(t *testing.T) {
	d := &perConnDispatcher{}
	sched := func(task func()) bool { go task(); return true }

	// 第 1 条 10 字节，回调返回 nil（不完整）→ unconsumed 10 字节。
	incomplete := func([]byte) *uint32 { return nil }
	if !d.push(bytes.Repeat([]byte{'a'}, 10), 0, 1000, incomplete, sched) {
		t.Fatal("push 1 failed")
	}
	if !waitUntil(func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return len(d.unconsumed) == 10 && !d.draining
	}, 2*time.Second) {
		t.Fatal("unconsumed bytes not retained")
	}
	// unconsumed=10，再推 991 字节必须被拒（10+991 > 1000）。
	if d.push(bytes.Repeat([]byte{'b'}, 991), 0, 1000, incomplete, sched) {
		t.Fatal("C-3 regression: unconsumed bytes were not counted against the byte cap")
	}
	// 990 字节恰好等于上限，应当接受；但会与 unconsumed 合并后交给 handler，
	// 这里用正常消费的回调清账。
	consumeAll := func(b []byte) *uint32 { n := uint32(len(b)); return &n }
	if !d.push(bytes.Repeat([]byte{'c'}, 990), 0, 1000, consumeAll, sched) {
		t.Fatal("C-3 regression: exactly-at-cap push was rejected")
	}
	if !waitUntil(func() bool { return d.pendingBytesTotal() == 0 }, 2*time.Second) {
		t.Fatalf("pendingBytesTotal after full consumption = %d, want 0", d.pendingBytesTotal())
	}

	// consumed > size 视为非法：必须整段丢弃，不得写入 unconsumed。
	d2 := &perConnDispatcher{}
	bogus := func(b []byte) *uint32 { n := uint32(len(b) + 1); return &n }
	d2.push([]byte("1234567890"), 0, 1000, bogus, sched)
	if !waitUntil(func() bool {
		d2.mu.Lock()
		defer d2.mu.Unlock()
		return !d2.draining
	}, 2*time.Second) {
		t.Fatal("dispatcher stuck after illegal consumed value")
	}
	d2.mu.Lock()
	leftover := len(d2.unconsumed)
	pending := d2.pendingBytes
	d2.mu.Unlock()
	if leftover != 0 || pending != 0 {
		t.Fatalf("C-3 regression: illegal consumed value left unconsumed=%d pendingBytes=%d", leftover, pending)
	}
}

// =========================================================================
// 优先级常量
// =========================================================================

func TestG5_PriorityConstantsDistinct(t *testing.T) {
	vals := map[component.TaskPriority]string{
		component.PriorityLow:    "Low",
		component.PriorityMedium: "Medium",
		component.PriorityHigh:   "High",
	}
	if len(vals) != 3 {
		t.Fatalf("G-5 regression: priority constants collide: Low=%d Medium=%d High=%d",
			component.PriorityLow, component.PriorityMedium, component.PriorityHigh)
	}
	if !(component.PriorityLow < component.PriorityMedium && component.PriorityMedium < component.PriorityHigh) {
		t.Fatalf("G-5 regression: expected Low<Medium<High, got %d %d %d",
			component.PriorityLow, component.PriorityMedium, component.PriorityHigh)
	}
}

func TestG5_HighRunsBeforeQueuedMedium(t *testing.T) {
	cfg := component.DefaultCoroutinePoolConfig()
	cfg.InitialWorkers = 1
	cfg.InitialQueue = 4096
	cfg.Scaling.EnableAutoScale = false // 固定 1 个 worker，保证任务在队列里排队
	pool := component.NewCoroutinePool(cfg)
	defer pool.Stop(true)

	// 先占住唯一的 worker，使后续任务全部排在队列里。
	gate := make(chan struct{})
	gateDone := make(chan struct{})
	if !pool.Enqueue(func() { <-gate; close(gateDone) }) {
		t.Fatal("enqueue gate task failed")
	}
	time.Sleep(100 * time.Millisecond)

	var order collectStrings
	for i := 0; i < 100; i++ {
		pool.EnqueueWithPriority(func() { order.push("M") }, component.PriorityMedium)
	}
	pool.EnqueueWithPriority(func() { order.push("H") }, component.PriorityHigh)
	close(gate)
	<-gateDone
	if !waitUntil(func() bool { return order.size() >= 101 }, 5*time.Second) {
		t.Fatalf("only %d/101 tasks ran", order.size())
	}
	got := order.snapshot()
	if got[0] != "H" {
		t.Fatalf("G-5 regression: high-priority task ran at position %d (first=%q), want first",
			testIndexOf(got, "H"), got[0])
	}
}

func testIndexOf(ss []string, v string) int {
	for i, s := range ss {
		if s == v {
			return i
		}
	}
	return -1
}
