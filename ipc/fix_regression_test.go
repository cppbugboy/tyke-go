package ipc

import (
	"bytes"
	"fmt"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tyke-go/component"
)

// =========================================================================
// 队列按字节限
// =========================================================================

func TestFix_DispatcherHonorsByteCap(t *testing.T) {
	d := &perConnDispatcher{}
	noop := func([]byte) *uint32 { n := uint32(0); return &n }
	// 不执行，保持队列堆积
	schedule := func(func()) bool { return true }
	payload := bytes.Repeat([]byte{0x5A}, 400)

	if !d.push(payload, 0, 1000, noop, schedule) {
		t.Fatalf("第 1 条应入队")
	}
	if !d.push(payload, 0, 1000, noop, schedule) {
		t.Fatalf("第 2 条应入队")
	}
	if d.push(payload, 0, 1000, noop, schedule) {
		t.Fatalf("C-A 回归：1200 字节超过 1000 上限，第 3 条不该被接受")
	}
	if got := d.pendingBytesTotal(); got != 800 {
		t.Fatalf("C-A 回归：pendingBytesTotal=%d，应为 800", got)
	}

	// 条数上限独立生效
	d2 := &perConnDispatcher{}
	if !d2.push(payload, 1, 0, noop, schedule) {
		t.Fatalf("第 1 条应入队")
	}
	if d2.push(payload, 1, 0, noop, schedule) {
		t.Fatalf("C-A 回归：条数上限 1 未生效")
	}
}

// =========================================================================
// schedule 失败时回滚，不能变成静默黑洞
// =========================================================================

func TestFix_DispatcherRollsBackOnScheduleFailure(t *testing.T) {
	d := &perConnDispatcher{}
	noop := func([]byte) *uint32 { n := uint32(0); return &n }

	failSchedule := func(func()) bool { return false }
	if d.push([]byte("hello"), 0, 0, noop, failSchedule) {
		t.Fatalf("C-B 回归：schedule 返回 false 时 push 必须返回 false")
	}
	if got := d.pending(); got != 0 {
		t.Fatalf("C-B 回归：投递失败后队列应回滚为 0，实际 %d", got)
	}
	if d.draining {
		t.Fatalf("C-B 回归：draining 未回滚，后续 push 会全部走\"已有 leader\"分支")
	}

	// 回滚后必须还能正常接纳并执行
	var ran atomic.Int32
	okSchedule := func(task func()) bool { go task(); return true }
	handler := func([]byte) *uint32 { ran.Add(1); n := uint32(5); return &n }
	if !d.push([]byte("again"), 0, 0, handler, okSchedule) {
		t.Fatalf("回滚后应能重新入队")
	}
	if !waitUntil(func() bool { return ran.Load() == 1 }, 2*time.Second) {
		t.Fatalf("回滚后消息未被执行")
	}
}

func TestFix_WriteAndIdleDefaults(t *testing.T) {
	opts := DefaultServerOptions()
	if opts.MaxPendingWriteBytesPerClient <= 0 {
		t.Fatalf("L-D 回归：MaxPendingWriteBytesPerClient 默认值未设置")
	}
	if opts.MaxPendingWriteBytesPerClient != DefaultMaxPendingWriteBytesPerClient {
		t.Fatalf("L-D 回归：默认值与常量不一致")
	}
	if opts.ServerWriteTimeoutMs == 0 {
		t.Fatalf("L-D 回归：服务端写超时未设置默认值（不读的客户端会永久卡住调用方）")
	}
	if opts.IdleTimeoutMs != 0 {
		t.Fatalf("L-A 回归：IdleTimeoutMs 默认应为 0（不踢线），实际 %d", opts.IdleTimeoutMs)
	}
	if opts.MaxPendingBytesPerClient != DefaultMaxPendingBytesPerClient {
		t.Fatalf("C-A 回归：MaxPendingBytesPerClient 默认值与常量不一致")
	}

	// normalize 不能把 0 的空闲超时补成默认值
	if got := (ServerOptions{}).normalize().IdleTimeoutMs; got != 0 {
		t.Fatalf("L-A 回归：normalize 把 0 的空闲超时改成了 %d", got)
	}
	if got := (ServerOptions{IdleTimeoutMs: 5000}).normalize().IdleTimeoutMs; got != 5000 {
		t.Fatalf("L-A 回归：显式 IdleTimeoutMs 被覆盖为 %d", got)
	}
}

// =========================================================================
// 并发 Write 不撕裂分片

func TestFix_ConcurrentLargeWritesDoNotTear(t *testing.T) {
	got := &collectStrings{}
	name := testServerName()
	startTestServer(t, name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		n := uint32(len(data))
		got.push(fmt.Sprintf("%d", n))
		return &n
	}, nil)

	conn := NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	defer conn.Close()

	const goroutines = 8
	const size = 200 * 1024 // > FragmentChunkSize，走分片
	var wg sync.WaitGroup
	var writeFail atomic.Int32
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := bytes.Repeat([]byte{'x'}, size)
			if r := conn.Write(buf, 10000); !r.HasValue() {
				writeFail.Add(1)
			}
		}()
	}
	wg.Wait()

	if !waitUntil(func() bool { return got.size() >= goroutines }, 15*time.Second) {
		t.Fatalf("C-D 回归：%d 条并发大消息只收到 %d 条（writeFail=%d）",
			goroutines, got.size(), writeFail.Load())
	}
	for _, s := range got.snapshot() {
		if s != fmt.Sprintf("%d", size) {
			t.Fatalf("C-D 回归：收到撕裂的消息，长度=%s（应为 %d）", s, size)
		}
	}
	t.Logf("C-D 通过：%d 条并发 200KB 消息全部完整交付", goroutines)
}

// =========================================================================
// 批量帧总量超限被拒绝
// =========================================================================

func TestFix_BatchPayloadRejectsOversizeTotal(t *testing.T) {
	big := make([]byte, MaxMessageSize)
	msgs := make([][]byte, 8)
	for i := range msgs {
		msgs[i] = big
	}
	if _, err := BuildBatchPayload(msgs); err == nil {
		t.Fatalf("X-B 回归：8 条 x 1MB 的批量帧应被拒绝（上限 %d）", MaxFramePayloadLen)
	}

	ok := [][]byte{make([]byte, 1024), make([]byte, 2048)}
	payload, err := BuildBatchPayload(ok)
	if err != nil {
		t.Fatalf("正常批量帧被误拒: %v", err)
	}
	if len(payload) != (4+1024)+(4+2048) {
		t.Fatalf("批量载荷长度错误: %d", len(payload))
	}
}

// =========================================================================
// 池 MaxConnections=0 表示不限制
// =========================================================================

func TestFix_PoolZeroMeansUnlimited(t *testing.T) {
	name := testServerName()
	startTestServer(t, name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		n := uint32(len(data))
		return &n
	}, nil)

	cfg := DefaultConnectionPoolConfig()
	cfg.MaxConnections = 0 // 0 = 不限制（与 C++ 对齐）
	cfg.AcquireTimeoutMs = 1000
	pool := NewConnectionPool(name, cfg)
	defer pool.Stop()

	start := time.Now()
	conn, err := pool.Acquire()
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("X-A 回归：MaxConnections=0 应当表示不限制，但 Acquire 失败（耗时 %v）: %v",
			elapsed, err)
	}
	pool.Release(conn, false)
}

// =========================================================================
// ClientId 在 Stop/Start 之间不复用
// =========================================================================

func TestFix_ClientIdMonotonicAcrossRestart(t *testing.T) {
	name := testServerName()

	// 第一次：拿一个 ClientId
	name1 := name + "_1"
	s1 := NewIPCServer()
	id1 := make(chan ClientId, 4)
	s1.SetConnectedCallback(func(cid ClientId) { id1 <- cid })
	if r := s1.Start(name1, func(ClientId, []byte, ServerSendDataCallback) *uint32 {
		return nil
	}); !r.HasValue() {
		t.Fatalf("start 1: %v", r.Err)
	}
	c1 := NewIPCConnection()
	if r := c1.Connect(name1, 3000); !r.HasValue() {
		s1.Stop()
		t.Fatalf("connect 1: %v", r.Err)
	}
	var first ClientId
	select {
	case first = <-id1:
	case <-time.After(3 * time.Second):
		c1.Close()
		s1.Stop()
		t.Fatalf("未收到第一次连接回调")
	}
	c1.Close()
	s1.Stop()

	// 第二次：同一个 server 对象 Restart，ClientId 必须继续递增
	s2 := NewIPCServer()
	id2 := make(chan ClientId, 4)
	s2.SetConnectedCallback(func(cid ClientId) { id2 <- cid })
	if r := s2.Start(name+"_2", func(ClientId, []byte, ServerSendDataCallback) *uint32 {
		return nil
	}); !r.HasValue() {
		t.Fatalf("start 2: %v", r.Err)
	}
	defer s2.Stop()
	c2 := NewIPCConnection()
	if r := c2.Connect(name+"_2", 3000); !r.HasValue() {
		t.Fatalf("connect 2: %v", r.Err)
	}
	defer c2.Close()
	var second ClientId
	select {
	case second = <-id2:
	case <-time.After(3 * time.Second):
		t.Fatalf("未收到第二次连接回调")
	}

	t.Logf("不同实例的首个 ClientId：%d / %d", first, second)

	// 同一实例的 Stop -> Start
	same := NewIPCServer()
	ids := make(chan ClientId, 8)
	same.SetConnectedCallback(func(cid ClientId) { ids <- cid })
	nameA := name + "_a"
	if r := same.Start(nameA, func(ClientId, []byte, ServerSendDataCallback) *uint32 { return nil }); !r.HasValue() {
		t.Fatalf("start A: %v", r.Err)
	}
	cA := NewIPCConnection()
	if r := cA.Connect(nameA, 3000); !r.HasValue() {
		same.Stop()
		t.Fatalf("connect A: %v", r.Err)
	}
	var idA ClientId
	select {
	case idA = <-ids:
	case <-time.After(3 * time.Second):
		cA.Close()
		same.Stop()
		t.Fatalf("未收到连接回调 A")
	}
	cA.Close()
	same.Stop()

	nameB := name + "_b"
	if r := same.Start(nameB, func(ClientId, []byte, ServerSendDataCallback) *uint32 { return nil }); !r.HasValue() {
		t.Fatalf("restart B: %v", r.Err)
	}
	defer same.Stop()
	cB := NewIPCConnection()
	if r := cB.Connect(nameB, 3000); !r.HasValue() {
		t.Fatalf("connect B: %v", r.Err)
	}
	defer cB.Close()
	var idB ClientId
	select {
	case idB = <-ids:
	case <-time.After(3 * time.Second):
		t.Fatalf("未收到连接回调 B")
	}

	if idB <= idA {
		t.Fatalf("C-E 回归：同一实例 Stop/Start 后 ClientId 被复用（A=%d B=%d）", idA, idB)
	}
	t.Logf("C-E 通过：同一实例 Stop/Start 后 ClientId 递增 %d -> %d", idA, idB)
}

func TestFix_TimerContextNoGoroutinePerTimer(t *testing.T) {
	component.GetTimingWheel().Init()
	time.Sleep(50 * time.Millisecond)
	runtime.GC()
	baseline := runtime.NumGoroutine()

	const n = 200
	ids := make([]component.TimerId, 0, n)
	for i := 0; i < n; i++ {
		id := component.GetTimingWheel().AddTaskAt(time.Now().Add(10*time.Second), func() {})
		if id == component.InvalidTimerId {
			t.Fatalf("T-F 回归：AddTaskAt 返回 InvalidTimerId")
		}
		ids = append(ids, id)
	}
	afterAdd := runtime.NumGoroutine()
	for _, id := range ids {
		component.GetTimingWheel().CancelTask(id)
	}

	delta := afterAdd - baseline
	if delta > 20 {
		t.Fatalf("T-F 回归：%d 个 AddTaskAt 多开了 %d 个 goroutine（应为 ~0）", n, delta)
	}
	t.Logf("T-F 通过：%d 个定时器只用了 %d 个额外 goroutine", n, delta)
}

// =========================================================================
// 辅助
// =========================================================================

var fixSeq atomic.Uint64

// testServerName 生成一个合法的服务名（只含 [A-Za-z0-9_-]）。
func testServerName() string {
	return fmt.Sprintf("tyke_fix_%d_%d", os.Getpid(), fixSeq.Add(1))
}
