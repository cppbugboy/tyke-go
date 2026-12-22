package component

import (
	"sync/atomic"
	"testing"
	"time"
)

// makePool 建一个不自动扩缩容的小池，便于精确控制排空时机。
func makePool(t *testing.T, drain time.Duration) *CoroutinePool {
	t.Helper()
	config := DefaultCoroutinePoolConfig()
	config.InitialWorkers = 1
	config.Scaling.EnableAutoScale = false
	config.DrainTimeout = drain
	pool := NewCoroutinePool(config)
	t.Cleanup(func() {
		// 兜底：用例若提前失败，保证不会留下运行中的 pool。
		pool.StopWithTimeout(false, 0)
	})
	return pool
}

func TestPool_StopReturnsTrueWhenQueueDrains(t *testing.T) {
	pool := makePool(t, 2*time.Second)

	var ran atomic.Int64
	for i := 0; i < 32; i++ {
		if !pool.Enqueue(func() { ran.Add(1) }) {
			t.Fatal("enqueue rejected")
		}
	}

	drained := pool.StopWithTimeout(true, 2*time.Second)
	if !drained {
		t.Fatal("Stop must report drained when every queued task ran")
	}
	if got := ran.Load(); got != 32 {
		t.Fatalf("ran %d tasks, want 32", got)
	}
	// 队列已空，丢弃计数必须为 0。
	if metrics := pool.GetMetrics(); metrics.TotalTasksDropped != 0 {
		t.Fatalf("TotalTasksDropped = %d, want 0", metrics.TotalTasksDropped)
	}
}

func TestPool_StopHonoursDrainBudget(t *testing.T) {
	pool := makePool(t, 30*time.Second) // 配置值故意很大

	// 占住唯一的 worker，让队列永远排不空。
	release := make(chan struct{})
	started := make(chan struct{})
	if !pool.Enqueue(func() {
		close(started)
		<-release
	}) {
		t.Fatal("enqueue of blocking task rejected")
	}
	<-started
	// 再塞一个任务，它一定排不到。
	if !pool.Enqueue(func() {}) {
		t.Fatal("enqueue of queued task rejected")
	}

	// 必须按调用方给的 100ms 预算返回，而不是配置里的 30s。
	go func() {
		time.Sleep(300 * time.Millisecond)
		close(release)
	}()

	begin := time.Now()
	drained := pool.StopWithTimeout(true, 100*time.Millisecond)
	elapsed := time.Since(begin)

	if elapsed > 5*time.Second {
		t.Fatalf("Stop took %v, budget was 100ms", elapsed)
	}
	if drained {
		t.Fatal("Stop must report NOT drained when the queue could not empty")
	}
	// 被丢弃的任务必须计数，否则宿主无从得知"我丢了几个任务"。
	if metrics := pool.GetMetrics(); metrics.TotalTasksDropped == 0 {
		t.Fatal("TotalTasksDropped must be non-zero when tasks are discarded")
	}
}

func TestPool_StopZeroBudgetDoesNotWait(t *testing.T) {
	pool := makePool(t, 30*time.Second)

	release := make(chan struct{})
	started := make(chan struct{})
	if !pool.Enqueue(func() {
		close(started)
		<-release
	}) {
		t.Fatal("enqueue rejected")
	}
	<-started
	if !pool.Enqueue(func() {}) {
		t.Fatal("enqueue rejected")
	}

	go func() {
		time.Sleep(300 * time.Millisecond)
		close(release)
	}()

	begin := time.Now()
	drained := pool.StopWithTimeout(true, 0) // 0 = 不等待
	elapsed := time.Since(begin)

	if elapsed > 2*time.Second {
		t.Fatalf("Stop with zero budget took %v", elapsed)
	}
	if drained {
		t.Fatal("Stop with zero budget must not claim drained")
	}
}

func TestPool_DefaultDrainTimeoutIsBounded(t *testing.T) {
	// 常量层面：默认预算必须有界
	if DefaultDrainTimeout <= 0 {
		t.Fatalf("DefaultDrainTimeout = %v, want > 0", DefaultDrainTimeout)
	}
	config := DefaultCoroutinePoolConfig()
	if config.DrainTimeout != DefaultDrainTimeout {
		t.Fatalf("default DrainTimeout = %v, want %v", config.DrainTimeout, DefaultDrainTimeout)
	}
	// 与 C++ 侧 ThreadPoolConfig::drain_timeout 的 5000ms 对齐。
	if DefaultDrainTimeout != 5*time.Second {
		t.Fatalf("DefaultDrainTimeout = %v, want 5s (must match C++ side)", DefaultDrainTimeout)
	}
}

func TestPool_StopIsIdempotent(t *testing.T) {
	pool := makePool(t, time.Second)
	first := pool.StopWithTimeout(true, time.Second)
	// 第二次调用必须安全且不谎报（队列本来就是空的）。
	second := pool.StopWithTimeout(true, time.Second)
	if !first {
		t.Fatal("first Stop should report drained for an empty queue")
	}
	if !second {
		t.Fatal("second Stop should report drained (queue is empty)")
	}
}

// TestCoroutinePool_ScaleDownRetiresIdleWorkers 验证缩容真的会让空闲协程退出。
//
// 缩容是协作式的：给 retirePending 加 N 并 Broadcast，worker 在 Wait 返回后
// 看到请求且队列为空就 return。因此断言要等到 WorkerCount 真正下降。
func TestCoroutinePool_ScaleDownRetiresIdleWorkers(t *testing.T) {
	config := DefaultCoroutinePoolConfig()
	config.InitialWorkers = 6
	config.Scaling = ScalingConfig{
		EnableAutoScale:   true,
		ScaleThreshold:    0.8,
		ShrinkThreshold:   0.2,
		ScaleInterval:     time.Hour, // 手动驱动，避免后台线程插一脚
		MinWorkers:        1,
		MaxWorkers:        8,
		ScaleUpStep:       2,
		ScaleDownStep:     2,
		ScaleUpCooldown:   0,
		ScaleDownCooldown: 0,
	}
	pool := NewCoroutinePool(config)
	defer pool.Stop(false)

	if got := pool.GetWorkerCount(); got != 6 {
		t.Fatalf("initial workers = %d, want 6", got)
	}

	// 空负载 → 缩容一步（2 个）。
	pool.checkAndScale()
	if !waitForCond(t, func() bool { return pool.GetWorkerCount() == 4 }, 3*time.Second) {
		t.Fatalf("after first scale-down workers = %d, want 4", pool.GetWorkerCount())
	}

	// 再缩两次应停在下限 1，而不是继续往下。
	pool.checkAndScale()
	pool.checkAndScale()
	if !waitForCond(t, func() bool { return pool.GetWorkerCount() == 1 }, 3*time.Second) {
		t.Fatalf("after more scale-downs workers = %d, want 1 (MinWorkers)", pool.GetWorkerCount())
	}

	// 缩容后池必须仍能正常工作。
	var ran atomic.Int32
	for i := 0; i < 8; i++ {
		if !pool.Enqueue(func() { ran.Add(1) }) {
			t.Fatal("enqueue after scale-down rejected")
		}
	}
	if !waitForCond(t, func() bool { return ran.Load() == 8 }, 3*time.Second) {
		t.Fatalf("tasks ran = %d, want 8", ran.Load())
	}

	if got := pool.GetMetrics().ScaleDownCount; got != 3 {
		t.Fatalf("ScaleDownCount = %d, want 3", got)
	}
}

// TestCoroutinePool_ScaleUpClearsStaleRetireRequests 验证扩容会清掉残留的
// 退出请求，新 worker 不会刚起来就退休。
func TestCoroutinePool_ScaleUpClearsStaleRetireRequests(t *testing.T) {
	config := DefaultCoroutinePoolConfig()
	config.InitialWorkers = 4
	config.Scaling = ScalingConfig{
		EnableAutoScale:   true,
		ScaleThreshold:    0.0, // 任何负载都触发扩容
		ShrinkThreshold:   -1,  // 永不缩容
		ScaleInterval:     time.Hour,
		MinWorkers:        1,
		MaxWorkers:        8,
		ScaleUpStep:       2,
		ScaleDownStep:     1,
		ScaleUpCooldown:   0,
		ScaleDownCooldown: 0,
	}
	pool := NewCoroutinePool(config)
	defer pool.Stop(false)

	// 手工塞一个残留请求（模拟上一次缩容尚未被消费）。
	pool.retirePending.Store(2)

	// 给池一点负载让它扩容：扩容必须先清掉残留请求。
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		_ = pool.Enqueue(func() {
			select {
			case <-done:
			case <-time.After(200 * time.Millisecond):
			}
		})
	}
	pool.checkAndScale()
	close(done)

	if !waitForCond(t, func() bool { return pool.GetWorkerCount() >= 4 }, 3*time.Second) {
		t.Fatalf("workers dropped below initial after scale-up: %d", pool.GetWorkerCount())
	}
}

// waitForCond 轮询等待条件成立。
func waitForCond(t *testing.T, pred func() bool, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return pred()
}
