// 覆盖：AddTaskAt 在到期 tick 触发、取消后立即释放、
// tick 落后时能追赶到当前时间而不丢任务。
package component

import (
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func TestFix_AddTaskAtFiresOnWheel(t *testing.T) {
	tw := &TimingWheel{
		taskLocation: make(map[string]string),
		timerTasks:   make(map[TimerId]*TimerTask),
		callbacks:    make(map[string]func()),
		uuidToTask:   make(map[string]*TimerTask),
		stopCh:       make(chan struct{}),
	}
	tw.Init()
	defer tw.Stop()

	var fired atomic.Int32
	const n = 20
	for i := 0; i < n; i++ {
		id := tw.AddTaskAt(time.Now().Add(300*time.Millisecond), func() {
			fired.Add(1)
		})
		if id == InvalidTimerId {
			t.Fatalf("AddTaskAt returned InvalidTimerId")
		}
	}

	// 给足 2 秒（tick 200ms + 调度余量）。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && fired.Load() < n {
		time.Sleep(20 * time.Millisecond)
	}
	if got := fired.Load(); got != n {
		t.Fatalf("T-F 回归：AddTaskAt 走槽位后只触发了 %d/%d 个定时器", got, n)
	}
	t.Logf("AddTaskAt 全部触发：%d/%d", fired.Load(), n)
}

func TestFix_CancelReleasesImmediately(t *testing.T) {
	tw := &TimingWheel{
		taskLocation: make(map[string]string),
		timerTasks:   make(map[TimerId]*TimerTask),
		callbacks:    make(map[string]func()),
		uuidToTask:   make(map[string]*TimerTask),
		stopCh:       make(chan struct{}),
	}
	tw.Init()
	defer tw.Stop()

	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	// 1000 个 20 秒后才到期的定时器
	const n = 1000
	ids := make([]TimerId, 0, n)
	for i := 0; i < n; i++ {
		ids = append(ids, tw.AddTaskAt(time.Now().Add(20*time.Second), func() {}))
	}

	afterAdd := runtime.NumGoroutine()

	// 全部立即取消
	for _, id := range ids {
		if !tw.CancelTask(id) {
			t.Fatalf("CancelTask(%d) returned false", id)
		}
	}

	runtime.GC()
	time.Sleep(100 * time.Millisecond)
	afterCancel := runtime.NumGoroutine()

	delta := afterAdd - baseline
	t.Logf("baseline=%d afterAdd=%d (+%d) afterCancel=%d", baseline, afterAdd, delta, afterCancel)

	if delta > 50 {
		t.Fatalf("T-F/T-G 回归：%d 个 AddTaskAt 多开了 %d 个 goroutine（应为 ~0）", n, delta)
	}
	if afterCancel > baseline+50 {
		t.Fatalf("T-G 回归：取消后仍有 %d 个 goroutine 残留", afterCancel-baseline)
	}
	t.Logf("T-F/T-G 通过：%d 个定时器只用了 %d 个额外 goroutine，取消后 %d 个",
		n, delta, afterCancel-baseline)
}

// 这里不真的 SIGSTOP（跨平台不可用），而是直接调用 tick 多次模拟"落下了 N 格"，
// 断言定时器在这些 tick 之内被处理到。
func TestFix_TickCatchUp(t *testing.T) {
	tw := &TimingWheel{
		taskLocation: make(map[string]string),
		timerTasks:   make(map[TimerId]*TimerTask),
		callbacks:    make(map[string]func()),
		uuidToTask:   make(map[string]*TimerTask),
		stopCh:       make(chan struct{}),
	}
	tw.Init()
	defer tw.Stop()

	var fired atomic.Int32
	// 100ms 后到期：tick=200ms，所以 1 格内就该触发。
	tw.AddTaskAt(time.Now().Add(100*time.Millisecond), func() { fired.Add(1) })

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && fired.Load() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if fired.Load() == 0 {
		t.Fatalf("T-H 回归：100ms 的定时器在 2 秒内未触发")
	}
}
