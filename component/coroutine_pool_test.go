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

func TestPool_StopReturnsTrueWhenQueueDrains_N25(t *testing.T) {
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

func TestPool_StopHonoursDrainBudget_N25(t *testing.T) {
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

func TestPool_StopZeroBudgetDoesNotWait_N25(t *testing.T) {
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

func TestPool_DefaultDrainTimeoutIsBounded_N25(t *testing.T) {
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

func TestPool_StopIsIdempotent_N25(t *testing.T) {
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
