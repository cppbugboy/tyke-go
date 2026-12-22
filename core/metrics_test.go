package core

import (
	"sync"
	"testing"
	"time"
)

// TestMetricsSnapshotFields 验证快照里协程池字段取自池的真实指标。
func TestMetricsSnapshotFields(t *testing.T) {
	snapshot := CollectMetrics()
	if snapshot.TimestampMs == 0 {
		t.Fatal("TimestampMs should be non-zero")
	}
	// 未传 server 时连接数保持 0。
	if snapshot.ConnectedClients != 0 {
		t.Fatalf("ConnectedClients = %d, want 0 when server is nil", snapshot.ConnectedClients)
	}
	// 存根数必须与 RequestStubPendingCount 一致（同一口径）。
	if want := int64(RequestStubPendingCount()); snapshot.PendingStubs != want {
		t.Fatalf("PendingStubs = %d, want %d", snapshot.PendingStubs, want)
	}
}

// TestMetricsSinkReceivesSnapshot 验证 EmitMetrics 会把快照交给注册的 sink。
func TestMetricsSinkReceivesSnapshot(t *testing.T) {
	var (
		mu       sync.Mutex
		received []MetricsSnapshot
	)
	SetMetricsSink(func(s MetricsSnapshot) {
		mu.Lock()
		received = append(received, s)
		mu.Unlock()
	})
	defer SetMetricsSink(nil)

	EmitMetrics()

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 1 {
		t.Fatalf("sink called %d times, want 1", len(received))
	}
	if received[0].TimestampMs == 0 {
		t.Fatal("snapshot passed to sink has zero timestamp")
	}
}

// TestMetricsSinkCanUnregister 验证注销后不再收到推送。
func TestMetricsSinkCanUnregister(t *testing.T) {
	calls := 0
	SetMetricsSink(func(MetricsSnapshot) { calls++ })
	EmitMetrics()
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}

	SetMetricsSink(nil)
	EmitMetrics()
	if calls != 1 {
		t.Fatalf("sink was called after unregister: calls = %d", calls)
	}
	if GetMetricsSink() != nil {
		t.Fatal("GetMetricsSink should return nil after unregister")
	}
}

// TestMetricsSinkMayReenter 验证在 sink 里反手调 SetMetricsSink 不会死锁
// （EmitMetrics 在锁外调用 sink）。
func TestMetricsSinkMayReenter(t *testing.T) {
	done := make(chan struct{})
	SetMetricsSink(func(MetricsSnapshot) {
		// 允许宿主在回调里改注册（例如按需一次性推送后自行注销）。
		SetMetricsSink(nil)
		close(done)
	})
	defer SetMetricsSink(nil)

	EmitMetrics()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("sink reentrancy deadlocked")
	}
}
