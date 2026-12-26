package ipc

// 本文件是服务端级 / 进程级容量预算 + 每连接限额 + 例外豁免 + 小配额集成测试。
//
// 与 C++ `tyke-cpp/tests/budget_e2e_test.cpp`、Rust `crates/transport/tests/budget_e2e.rs`
// 覆盖同一组场景（经公开 `IPCServer` / `IPCConnection` API）：
//   - 跨连接待派发预算拒绝前高水位符合配置，拒绝走 Overloaded 回包 + 优雅关闭；
//   - 跨连接待写预算拒绝只回 Overloaded（不误杀健康连接），对端读走后额度归还；
//   - 豁免连接跳过跨连接/进程预算、仍受每连接待写上限约束；
//   - 进程级预算跨服务端实例共享；
//   - 小配额多租户（大小消息混合）下健康连接持续有吞吐，停止后资源回基线；
//   - 业务线程池被占满时已入队消息与额度保留，释放占位后无需新消息自动交付。
//
// 说明：Go 的全局协程池可重配（`InitWithConfig`），因此固定 1 个 worker 后，
// "业务 worker 全被占满"时排空任务只能滞留在池队列中，验证暂停与自动续跑。
// 线程池拒绝 → draining 复位 → 保留额度 → wakeDeferredDispatch 重投这条分支由
// `dispatch_policy.go` 的单元测试与协程池行为覆盖；本文件验证占满 worker 时的
// 暂停与自动续跑。
//
// 注意：测试输出不包含业务载荷内容或身份敏感明细（只比较长度与固定错误文案）。

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cppbugboy/tyke-go/common"
	"github.com/cppbugboy/tyke-go/component"
)

const (
	budgetKiB = 1024
	budgetMiB = 1024 * 1024
)

// fixBudgetPool 把全局协程池固定成指定大小（关闭自动扩缩容），测试结束时恢复默认池。
//
// 全局池是进程级单例，用例必须串行执行（本文件不使用 t.Parallel）。
func fixBudgetPool(t *testing.T, workers, queueCapacity int) *component.CoroutinePool {
	t.Helper()
	pool := component.GetCoroutinePoolInstance()
	pool.StopWithTimeout(false, 0)
	cfg := component.DefaultCoroutinePoolConfig()
	cfg.InitialWorkers = workers
	cfg.Scaling.EnableAutoScale = false
	cfg.Scaling.MinWorkers = workers
	cfg.Scaling.MaxWorkers = workers
	cfg.InitialQueue = queueCapacity
	pool.InitWithConfig(cfg)
	if got := pool.GetWorkerCount(); got != workers {
		t.Fatalf("global pool workers = %d, want %d", got, workers)
	}
	t.Cleanup(func() {
		pool.StopWithTimeout(false, 0)
		pool.InitWithConfig(component.DefaultCoroutinePoolConfig())
	})
	return pool
}

// budgetPoolBlock 占住全局协程池的全部 worker（受控阻塞），release 时放行。
type budgetPoolBlock struct {
	pool      *component.CoroutinePool
	workers   int
	releaseCh chan struct{}
	doneCh    chan struct{}
	releaseO  sync.Once
}

// engage 提交与 worker 数相同的占位任务，并等到它们全部被取走。
func (b *budgetPoolBlock) engage(t *testing.T) {
	t.Helper()
	b.pool = component.GetCoroutinePoolInstance()
	b.workers = b.pool.GetWorkerCount()
	if b.workers <= 0 {
		t.Fatalf("poolBlock: worker count = %d", b.workers)
	}
	b.releaseCh = make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(b.workers)
	for i := 0; i < b.workers; i++ {
		if !b.pool.Enqueue(func() {
			<-b.releaseCh
			wg.Done()
		}) {
			t.Fatalf("poolBlock: enqueue placeholder failed")
		}
	}
	b.doneCh = make(chan struct{})
	go func() {
		wg.Wait()
		close(b.doneCh)
	}()
	if !waitUntil(func() bool {
		return b.pool.GetQueueSize() == 0 && b.pool.GetActiveTaskCount() >= b.workers
	}, 5*time.Second) {
		t.Fatalf("poolBlock engage timeout: queue=%d active=%d want=%d",
			b.pool.GetQueueSize(), b.pool.GetActiveTaskCount(), b.workers)
	}
	// 用例中途失败时也要放行，避免恢复全局池时卡住。
	t.Cleanup(b.release)
}

// release 放行占位任务并等待它们全部退出。
func (b *budgetPoolBlock) release() {
	if b == nil || b.releaseCh == nil {
		return
	}
	b.releaseO.Do(func() { close(b.releaseCh) })
	select {
	case <-b.doneCh:
	case <-time.After(5 * time.Second):
	}
}

// setProcessBudgetForTest 设置进程级预算并在测试结束时恢复原值（只影响后续占用）。
func setProcessBudgetForTest(t *testing.T, limit int64) {
	t.Helper()
	prev := GetProcessBudgetSnapshot().Limit
	SetProcessBudgetLimit(limit)
	t.Cleanup(func() { SetProcessBudgetLimit(prev) })
}

type budgetReadOutcome struct {
	lens   []int
	closed bool
}

// readBudgetMessages 读取至多 expect 条逻辑消息（只记录长度，不保留/输出载荷内容）。
//
// 回调始终返回 false：ReadLoop 在回调返回 true 时会丢弃同批剩余消息。
// 读超时后再次进入 ReadLoop，协议重组状态跨调用保留。
func readBudgetMessages(client *IPCConnection, expect int, totalMs int) budgetReadOutcome {
	var out budgetReadOutcome
	deadline := time.Now().Add(time.Duration(totalMs) * time.Millisecond)
	for len(out.lens) < expect && time.Now().Before(deadline) {
		r := client.ReadLoop(func(msg []byte) bool {
			out.lens = append(out.lens, len(msg))
			return false
		}, 100)
		if r.IsPeerClosed() || r.IsClosedByLocal() || r.Status() == ReadLoopError {
			out.closed = true
			break
		}
	}
	return out
}

func isBudgetOverloaded(r common.BoolResult) bool {
	return !r.HasValue() && r.Code == common.TransportErrorOverloaded
}

func budgetErrContains(r common.BoolResult, needle string) bool {
	return !r.HasValue() && strings.Contains(r.Err, needle)
}

// budgetPattern 生成确定性的字节序列（内容不参与断言、不输出）。
func budgetPattern(n int, seed byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((i*31 + int(seed)) & 0xff)
	}
	return b
}

// connectAndIdentify 连接服务端并等待服务端给出 ClientId（"hello" 触发首帧与连接回调）。
func connectAndIdentify(t *testing.T, server *IPCServer, client *IPCConnection, name string) ClientId {
	t.Helper()
	idCh := make(chan ClientId, 1)
	server.SetConnectedCallback(func(cid ClientId) {
		select {
		case idCh <- cid:
		default:
		}
	})
	if r := client.Connect(name, 5000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	if r := client.Write([]byte("hello"), 3000); !r.HasValue() {
		t.Fatalf("write hello failed: %s", r.Err)
	}
	select {
	case id := <-idCh:
		return id
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for connected callback")
		return 0
	}
}

// TestBudgetE2EDispatchBudgetRejectsWithOverloadAndReleases
func TestBudgetE2EDispatchBudgetRejectsWithOverloadAndReleases(t *testing.T) {
	forceBudgetBackendFromEnv(t)
	fixBudgetPool(t, 1, 4096)
	name := testServerName()

	server := NewIPCServer()
	server.SetOptions(ServerOptions{CoreOptions: CoreOptions{
		MaxPendingPerClient:      4096,
		MaxPendingBytesPerClient: 1 * budgetMiB,
		MaxPendingBytes:          3000, // 30 条 100 字节消息
	}})

	overloadReply := []byte("OVERLOADED")
	server.SetOverloadCallback(func(cid ClientId, _ []byte) {
		_ = server.SendToClient(cid, overloadReply)
	})

	var seen atomic.Int64
	if r := server.Start(name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		seen.Add(1)
		n := uint32(len(data))
		return &n
	}); !r.HasValue() {
		t.Fatalf("server start failed: %s", r.Err)
	}
	stopped := false
	defer func() {
		if !stopped {
			server.Stop()
		}
	}()

	block := &budgetPoolBlock{}
	block.engage(t)

	client := NewIPCConnection()
	if r := client.Connect(name, 5000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	// 握手占 2 字节预算，确保服务端已接纳连接。
	if r := client.Write([]byte("hi"), 3000); !r.HasValue() {
		t.Fatalf("write handshake failed: %s", r.Err)
	}
	time.Sleep(100 * time.Millisecond)

	msg := budgetPattern(100, 1)
	wrote := 0
	for i := 0; i < 60; i++ {
		if r := client.Write(msg, 3000); !r.HasValue() {
			break
		}
		wrote++
	}
	if wrote < 30 {
		t.Errorf("wrote = %d, want >= 30", wrote)
	}

	// 服务端回过载包后应有序关闭。命名管道关闭前没有半关闭语义，回包不一定送达；
	// Linux / Windows AF_UNIX 上应先收到回包且以 FIN 关闭。两端都要求：连接最终关闭。
	seenOverload := false
	closed := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !closed {
		r := client.ReadLoop(func(m []byte) bool {
			if len(m) == len(overloadReply) {
				same := true
				for i := range m {
					if m[i] != overloadReply[i] {
						same = false
						break
					}
				}
				if same {
					seenOverload = true
				}
			}
			return false
		}, 100)
		if r.IsPeerClosed() || r.IsClosedByLocal() || r.Status() == ReadLoopError {
			closed = true
		}
	}
	if !closed {
		t.Errorf("connection was not closed after overload")
	}
	if budgetBackendIsAFUnix() && !seenOverload {
		t.Errorf("overload reply not received on AF_UNIX/socket backend")
	}

	snap := server.GetBudgetSnapshot()
	if snap.Dispatch.Limit != 3000 {
		t.Errorf("dispatch limit = %d, want 3000", snap.Dispatch.Limit)
	}
	if snap.Dispatch.HighWater <= 0 || snap.Dispatch.HighWater > 3000 {
		t.Errorf("dispatch high water = %d, want (0, 3000]", snap.Dispatch.HighWater)
	}
	if snap.Dispatch.Rejected < 1 {
		t.Errorf("dispatch rejected = %d, want >= 1", snap.Dispatch.Rejected)
	}
	if got := seen.Load(); got != 0 {
		t.Errorf("callback ran %d times before pool release, want 0", got)
	}

	block.release()
	if !waitUntil(func() bool { return server.GetBudgetSnapshot().Dispatch.Used == 0 }, 5*time.Second) {
		t.Fatalf("dispatch used = %d after release, want 0", server.GetBudgetSnapshot().Dispatch.Used)
	}

	client.Close()
	server.Stop()
	stopped = true
	after := server.GetBudgetSnapshot()
	if after.Dispatch.Used != 0 {
		t.Errorf("dispatch used after stop = %d, want 0", after.Dispatch.Used)
	}
	if after.Write.Used != 0 {
		t.Errorf("write used after stop = %d, want 0", after.Write.Used)
	}
	if pu := GetProcessBudgetSnapshot().Used; pu != 0 {
		t.Errorf("process used after stop = %d, want 0", pu)
	}
}

// TestBudgetE2EWriteBudgetRejectsWithoutClosingAndRecovers
func TestBudgetE2EWriteBudgetRejectsWithoutClosingAndRecovers(t *testing.T) {
	forceBudgetBackendFromEnv(t)
	fixBudgetPool(t, 1, 4096)
	name := testServerName()

	server := NewIPCServer()
	server.SetOptions(ServerOptions{CoreOptions: CoreOptions{
		MaxPendingWriteBytesPerClient: 8 * budgetMiB,
		MaxPendingWriteBytes:          2 * budgetMiB,
	}})

	var received atomic.Int64
	if r := server.Start(name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		received.Add(1)
		n := uint32(len(data))
		return &n
	}); !r.HasValue() {
		t.Fatalf("server start failed: %s", r.Err)
	}
	stopped := false
	defer func() {
		if !stopped {
			server.Stop()
		}
	}()

	client := NewIPCConnection()
	id := connectAndIdentify(t, server, client, name)

	payload := budgetPattern(1*budgetMiB, 2)
	accepted := 0
	var err common.BoolResult
	for i := 0; i < 32; i++ {
		r := server.SendToClient(id, payload)
		if r.HasValue() {
			accepted++
			continue
		}
		err = r
		break
	}
	if accepted < 1 {
		t.Errorf("accepted = %d, want >= 1", accepted)
	}
	if !isBudgetOverloaded(err) {
		t.Errorf("last send code = %v, want overloaded", err.Code)
	}
	if !budgetErrContains(err, "server write budget exhausted") {
		t.Errorf("last send message did not contain write budget exhausted marker")
	}

	snap := server.GetBudgetSnapshot()
	if snap.Write.Limit != 2*budgetMiB {
		t.Errorf("write limit = %d, want %d", snap.Write.Limit, 2*budgetMiB)
	}
	if snap.Write.HighWater > snap.Write.Limit {
		t.Errorf("write high water = %d exceeds limit %d", snap.Write.HighWater, snap.Write.Limit)
	}
	if snap.Write.Rejected < 1 {
		t.Errorf("write rejected = %d, want >= 1", snap.Write.Rejected)
	}

	// 健康连接未被误杀：已接受的消息全部可达且尺寸一致。
	lens := readBudgetMessages(client, accepted, 10000)
	if len(lens.lens) < accepted {
		t.Fatalf("read %d messages, want >= %d (closed=%v)", len(lens.lens), accepted, lens.closed)
	}
	for i := 0; i < accepted; i++ {
		if lens.lens[i] != 1*budgetMiB {
			t.Errorf("message[%d] len = %d, want %d", i, lens.lens[i], budgetMiB)
		}
	}
	if !waitUntil(func() bool { return server.GetBudgetSnapshot().Write.Used == 0 }, 5*time.Second) {
		t.Fatalf("write used = %d after read, want 0", server.GetBudgetSnapshot().Write.Used)
	}

	// 额度归还后同一连接可继续收发。
	if r := server.SendToClient(id, []byte("after")); !r.HasValue() {
		t.Fatalf("send after recovery failed: %s", r.Err)
	}
	after := readBudgetMessages(client, 1, 5000)
	if len(after.lens) < 1 {
		t.Fatalf("read after recovery: got %d messages (closed=%v)", len(after.lens), after.closed)
	}
	if after.lens[0] != 5 {
		t.Errorf("after-recovery message len = %d, want 5", after.lens[0])
	}
	if !waitUntil(func() bool { return server.GetBudgetSnapshot().Write.Used == 0 }, 5*time.Second) {
		t.Fatalf("write used = %d after recovery, want 0", server.GetBudgetSnapshot().Write.Used)
	}

	client.Close()
	server.Stop()
	stopped = true
	if u := server.GetBudgetSnapshot().Write.Used; u != 0 {
		t.Errorf("write used after stop = %d, want 0", u)
	}
	if pu := GetProcessBudgetSnapshot().Used; pu != 0 {
		t.Errorf("process used after stop = %d, want 0", pu)
	}
}

// TestBudgetE2EExemptConnectionBypassesCrossConnectionBudget
func TestBudgetE2EExemptConnectionBypassesCrossConnectionBudget(t *testing.T) {
	forceBudgetBackendFromEnv(t)
	fixBudgetPool(t, 1, 4096)
	name := testServerName()

	server := NewIPCServer()
	server.SetOptions(ServerOptions{CoreOptions: CoreOptions{
		MaxPendingWriteBytesPerClient: 1 * budgetMiB,
		MaxPendingWriteBytes:          64, // 任何一条消息都超过服务端预算
	}})

	var received atomic.Int64
	if r := server.Start(name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		received.Add(1)
		n := uint32(len(data))
		return &n
	}); !r.HasValue() {
		t.Fatalf("server start failed: %s", r.Err)
	}
	stopped := false
	defer func() {
		if !stopped {
			server.Stop()
		}
	}()

	client := NewIPCConnection()
	id := connectAndIdentify(t, server, client, name)

	// 未豁免：被服务端写预算拒绝，但连接保持存活。
	r1 := server.SendToClient(id, budgetPattern(256*budgetKiB, 3))
	if !isBudgetOverloaded(r1) {
		t.Errorf("unexempt send code = %v, want overloaded", r1.Code)
	}
	if !budgetErrContains(r1, "server write budget exhausted") {
		t.Errorf("unexempt send message did not contain write budget exhausted marker")
	}
	if got := server.ConnectedClientCount(); got != 1 {
		t.Errorf("connected clients = %d, want 1", got)
	}

	if !server.SetConnectionExempt(id, true) {
		t.Fatalf("SetConnectionExempt(%d, true) returned false", id)
	}
	rejectedBefore := server.GetBudgetSnapshot().Write.Rejected
	for i := 0; i < 3; i++ {
		if r := server.SendToClient(id, budgetPattern(256*budgetKiB, byte(4+i))); !r.HasValue() {
			t.Fatalf("exempt send #%d failed: %s", i, r.Err)
		}
		lens := readBudgetMessages(client, 1, 10000)
		if len(lens.lens) < 1 {
			t.Fatalf("exempt read #%d got %d messages (closed=%v)", i, len(lens.lens), lens.closed)
		}
		if lens.lens[0] != 256*budgetKiB {
			t.Errorf("exempt message[%d] len = %d, want %d", i, lens.lens[0], 256*budgetKiB)
		}
	}
	if !waitUntil(func() bool { return server.GetBudgetSnapshot().Write.Used == 0 }, 5*time.Second) {
		t.Fatalf("write used = %d after exempt sends, want 0", server.GetBudgetSnapshot().Write.Used)
	}
	if got := server.GetBudgetSnapshot().Write.Rejected; got != rejectedBefore {
		t.Errorf("write rejected changed on exempt sends: %d -> %d", rejectedBefore, got)
	}

	// 豁免仍受每连接待写字节上限约束：超限触发慢消费者关闭。
	r2 := server.SendToClient(id, budgetPattern(1*budgetMiB, 9))
	if !isBudgetOverloaded(r2) {
		t.Errorf("oversized exempt send code = %v, want overloaded", r2.Code)
	}
	if !budgetErrContains(r2, "write queue full") {
		t.Errorf("oversized exempt send message did not contain write queue full marker")
	}
	if !waitUntil(func() bool { return server.ConnectedClientCount() == 0 }, 5*time.Second) {
		t.Fatalf("connected clients = %d after slow-consumer drop, want 0", server.ConnectedClientCount())
	}
	if u := server.GetBudgetSnapshot().Write.Used; u != 0 {
		t.Errorf("write used after drop = %d, want 0", u)
	}

	client.Close()
	server.Stop()
	stopped = true
	if pu := GetProcessBudgetSnapshot().Used; pu != 0 {
		t.Errorf("process used after stop = %d, want 0", pu)
	}
}

// TestBudgetE2EProcessBudgetSharedAcrossServers
func TestBudgetE2EProcessBudgetSharedAcrossServers(t *testing.T) {
	forceBudgetBackendFromEnv(t)
	fixBudgetPool(t, 1, 4096)
	setProcessBudgetForTest(t, 2*budgetMiB)

	name0 := testServerName()
	name1 := testServerName()
	server0 := NewIPCServer()
	server1 := NewIPCServer()
	for _, s := range []*IPCServer{server0, server1} {
		s.SetOptions(ServerOptions{CoreOptions: CoreOptions{
			MaxPendingWriteBytesPerClient: 8 * budgetMiB,
			MaxPendingWriteBytes:          0, // 仅进程预算生效
		}})
	}
	var received0, received1 atomic.Int64
	if r := server0.Start(name0, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		received0.Add(1)
		n := uint32(len(data))
		return &n
	}); !r.HasValue() {
		t.Fatalf("server0 start failed: %s", r.Err)
	}
	if r := server1.Start(name1, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		received1.Add(1)
		n := uint32(len(data))
		return &n
	}); !r.HasValue() {
		server0.Stop()
		t.Fatalf("server1 start failed: %s", r.Err)
	}
	stopped0, stopped1 := false, false
	defer func() {
		if !stopped1 {
			server1.Stop()
		}
		if !stopped0 {
			server0.Stop()
		}
	}()

	client0 := NewIPCConnection()
	client1 := NewIPCConnection()
	id0 := connectAndIdentify(t, server0, client0, name0)
	id1 := connectAndIdentify(t, server1, client1, name1)

	servers := [2]*IPCServer{server0, server1}
	clients := [2]*IPCConnection{client0, client1}
	ids := [2]ClientId{id0, id1}
	accepted := [2]int{0, 0}
	payload := budgetPattern(1*budgetMiB, 5)

	var err common.BoolResult
	rejected := false
	for round := 0; round < 32 && !rejected; round++ {
		for i := 0; i < 2; i++ {
			r := servers[i].SendToClient(ids[i], payload)
			if r.HasValue() {
				accepted[i]++
				continue
			}
			err = r
			rejected = true
			break
		}
	}
	if !rejected {
		t.Fatalf("process budget was never exhausted")
	}
	if !isBudgetOverloaded(err) {
		t.Errorf("last send code = %v, want overloaded", err.Code)
	}
	if !budgetErrContains(err, "process write budget exhausted") {
		t.Errorf("last send message did not contain process write budget exhausted marker")
	}
	if accepted[0]+accepted[1] < 1 {
		t.Errorf("accepted total = %d, want >= 1", accepted[0]+accepted[1])
	}

	ps := GetProcessBudgetSnapshot()
	if ps.Limit != 2*budgetMiB {
		t.Errorf("process limit = %d, want %d", ps.Limit, 2*budgetMiB)
	}
	if ps.HighWater > ps.Limit {
		t.Errorf("process high water = %d exceeds limit %d", ps.HighWater, ps.Limit)
	}
	if ps.Rejected < 1 {
		t.Errorf("process rejected = %d, want >= 1", ps.Rejected)
	}

	for i := 0; i < 2; i++ {
		lens := readBudgetMessages(clients[i], accepted[i], 10000)
		if len(lens.lens) < accepted[i] {
			t.Fatalf("client%d read %d messages, want >= %d (closed=%v)", i, len(lens.lens), accepted[i], lens.closed)
		}
		for j := 0; j < accepted[i]; j++ {
			if lens.lens[j] != 1*budgetMiB {
				t.Errorf("client%d message[%d] len = %d, want %d", i, j, lens.lens[j], budgetMiB)
			}
		}
	}
	if !waitUntil(func() bool { return GetProcessBudgetSnapshot().Used == 0 }, 5*time.Second) {
		t.Fatalf("process used = %d after read, want 0", GetProcessBudgetSnapshot().Used)
	}

	// 进程预算归还后两个服务端都可继续发送。
	for i := 0; i < 2; i++ {
		if r := servers[i].SendToClient(ids[i], []byte("ok")); !r.HasValue() {
			t.Fatalf("server%d send ok failed: %s", i, r.Err)
		}
		lens := readBudgetMessages(clients[i], 1, 5000)
		if len(lens.lens) < 1 {
			t.Fatalf("client%d read after recovery got %d messages (closed=%v)", i, len(lens.lens), lens.closed)
		}
		if lens.lens[0] != 2 {
			t.Errorf("client%d after-recovery len = %d, want 2", i, lens.lens[0])
		}
	}

	client0.Close()
	client1.Close()
	server0.Stop()
	server1.Stop()
	stopped0, stopped1 = true, true
	if pu := GetProcessBudgetSnapshot().Used; pu != 0 {
		t.Errorf("process used after stop = %d, want 0", pu)
	}
}

// TestBudgetE2ESmallQuotaMultiTenantMixedSizesAndShutdown
func TestBudgetE2ESmallQuotaMultiTenantMixedSizesAndShutdown(t *testing.T) {
	forceBudgetBackendFromEnv(t)
	fixBudgetPool(t, 2, 4096)
	name := testServerName()

	server := NewIPCServer()
	server.SetOptions(ServerOptions{CoreOptions: CoreOptions{
		MaxConnections:                16,
		MaxPendingPerClient:           64,
		MaxPendingBytesPerClient:      128 * budgetKiB,
		MaxPendingBytes:               512 * budgetKiB,
		MaxPendingWriteBytesPerClient: 256 * budgetKiB,
		MaxPendingWriteBytes:          256 * budgetKiB,
	}})

	var received atomic.Int64
	if r := server.Start(name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		received.Add(1)
		n := uint32(len(data))
		return &n
	}); !r.HasValue() {
		t.Fatalf("server start failed: %s", r.Err)
	}
	stopped := false
	defer func() {
		if !stopped {
			server.Stop()
		}
	}()

	const healthy = 4
	const rounds = 20
	const sent = healthy * rounds
	smallMsg := budgetPattern(64, 6)
	largeMsg := budgetPattern(4096, 7)

	clients := make([]*IPCConnection, healthy)
	for i := 0; i < healthy; i++ {
		clients[i] = NewIPCConnection()
		if r := clients[i].Connect(name, 5000); !r.HasValue() {
			t.Fatalf("client %d connect failed: %s", i, r.Err)
		}
	}
	// 慢消费者：连上后不读任何数据（验证服务端不因空闲/慢读者阻塞其它连接）。
	slow := NewIPCConnection()
	if r := slow.Connect(name, 5000); !r.HasValue() {
		t.Fatalf("slow client connect failed: %s", r.Err)
	}

	start := time.Now()
	for r := 0; r < rounds; r++ {
		msg := smallMsg
		if r%2 == 1 {
			msg = largeMsg
		}
		for i := 0; i < healthy; i++ {
			if wr := clients[i].Write(msg, 3000); !wr.HasValue() {
				t.Fatalf("client %d write round %d failed: %s", i, r, wr.Err)
			}
		}
	}
	if !waitUntil(func() bool { return received.Load() >= 16 }, 5*time.Second) {
		t.Fatalf("only %d messages received after 5s", received.Load())
	}
	if elapsed := time.Since(start); elapsed >= 5*time.Second {
		t.Errorf("healthy throughput too slow: %v for first 16 messages", elapsed)
	}
	if !waitUntil(func() bool { return received.Load() == sent }, 10*time.Second) {
		t.Fatalf("received = %d, want %d", received.Load(), sent)
	}

	snap := server.GetBudgetSnapshot()
	if snap.Dispatch.HighWater > snap.Dispatch.Limit {
		t.Errorf("dispatch high water = %d exceeds limit %d", snap.Dispatch.HighWater, snap.Dispatch.Limit)
	}
	if snap.Write.HighWater > snap.Write.Limit {
		t.Errorf("write high water = %d exceeds limit %d", snap.Write.HighWater, snap.Write.Limit)
	}

	for _, c := range clients {
		c.Close()
	}
	slow.Close()
	server.Stop()
	stopped = true

	if got := server.ConnectedClientCount(); got != 0 {
		t.Errorf("connected clients after stop = %d, want 0", got)
	}
	after := server.GetBudgetSnapshot()
	if after.Dispatch.Used != 0 {
		t.Errorf("dispatch used after stop = %d, want 0", after.Dispatch.Used)
	}
	if after.Write.Used != 0 {
		t.Errorf("write used after stop = %d, want 0", after.Write.Used)
	}
	if pu := GetProcessBudgetSnapshot().Used; pu != 0 {
		t.Errorf("process used after stop = %d, want 0", pu)
	}
}

// TestBudgetE2EOccupiedPoolPausesDispatchAndAutoDelivers
func TestBudgetE2EOccupiedPoolPausesDispatchAndAutoDelivers(t *testing.T) {
	forceBudgetBackendFromEnv(t)
	fixBudgetPool(t, 1, 4096)
	name := testServerName()

	server := NewIPCServer()
	server.SetOptions(ServerOptions{CoreOptions: CoreOptions{
		MaxPendingBytes: 64 * budgetKiB,
	}})

	var delivered atomic.Int64
	if r := server.Start(name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		delivered.Add(1)
		n := uint32(len(data))
		return &n
	}); !r.HasValue() {
		t.Fatalf("server start failed: %s", r.Err)
	}
	stopped := false
	defer func() {
		if !stopped {
			server.Stop()
		}
	}()

	client := NewIPCConnection()
	if r := client.Connect(name, 5000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}

	block := &budgetPoolBlock{}
	block.engage(t)

	// 业务 worker 全被占位任务占用：消息只能留在每连接派发队列中并占用预算。
	queuedMsg := budgetPattern(6, 8)
	for i := 0; i < 8; i++ {
		if r := client.Write(queuedMsg, 3000); !r.HasValue() {
			t.Fatalf("write %d failed: %s", i, r.Err)
		}
	}
	if !waitUntil(func() bool { return server.GetBudgetSnapshot().Dispatch.Used > 0 }, 5*time.Second) {
		t.Fatalf("dispatch used stayed 0 while pool occupied")
	}
	if got := delivered.Load(); got != 0 {
		t.Errorf("delivered = %d while pool occupied, want 0", got)
	}
	held := server.GetBudgetSnapshot().Dispatch.Used
	if held <= 0 {
		t.Errorf("held dispatch budget = %d, want > 0", held)
	}

	// 释放占位任务后，排队的 drain 任务自行续跑（无需新消息或显式唤醒）。
	block.release()
	if !waitUntil(func() bool { return delivered.Load() == 8 }, 5*time.Second) {
		t.Fatalf("delivered = %d after release, want 8", delivered.Load())
	}
	if !waitUntil(func() bool { return server.GetBudgetSnapshot().Dispatch.Used == 0 }, 5*time.Second) {
		t.Fatalf("dispatch used = %d after delivery, want 0", server.GetBudgetSnapshot().Dispatch.Used)
	}

	client.Close()
	server.Stop()
	stopped = true
	after := server.GetBudgetSnapshot()
	if after.Dispatch.Used != 0 {
		t.Errorf("dispatch used after stop = %d, want 0", after.Dispatch.Used)
	}
	if after.Write.Used != 0 {
		t.Errorf("write used after stop = %d, want 0", after.Write.Used)
	}
	if pu := GetProcessBudgetSnapshot().Used; pu != 0 {
		t.Errorf("process used after stop = %d, want 0", pu)
	}
}
