package core

import (
	"testing"

	"github.com/cppbugboy/tyke-go/component"
)

// TestFrameworkShutdown_IsIdempotent 验证重复 Shutdown 是空操作。
func TestFrameworkShutdown_IsIdempotent(t *testing.T) {
	framework := &Framework{}

	first := framework.Shutdown()
	if !first {
		t.Fatal("first Shutdown should report completion")
	}
	second := framework.Shutdown()
	if second {
		t.Fatal("second Shutdown should be a no-op")
	}
	third := framework.Shutdown()
	if third {
		t.Fatal("third Shutdown should be a no-op")
	}
}

// TestFrameworkShutdown_RefusedInsideCallback 验证在池任务回调里调用
// Shutdown 会被拒绝并回滚标志，避免 join 自身造成死锁。
func TestFrameworkShutdown_RefusedInsideCallback(t *testing.T) {
	if !component.IsInsideTaskCallback() {
		// 前置条件：主测试 goroutine 不在池任务里。
	}

	framework := &Framework{}
	done := make(chan bool, 1)

	// 在池任务里调用 Shutdown，模拟"业务回调里关框架"。
	pool := component.GetCoroutinePoolInstance()
	if !pool.IsRunning() {
		pool.Init(2)
	}
	if !pool.Enqueue(func() {
		// 池任务里必须被判为"在回调中"。
		if !component.IsInsideTaskCallback() {
			done <- false
			return
		}
		if framework.Shutdown() {
			done <- false // 被拒绝时不应返回 true
			return
		}
		done <- true
	}) {
		t.Fatal("failed to enqueue probe task")
	}

	if ok := <-done; !ok {
		t.Fatal("Shutdown inside a pool task should be refused and return false")
	}

	// 拒绝后标志已回滚：回调之外的 Shutdown 仍可正常完成。
	pool.Stop(false)
	if !framework.Shutdown() {
		t.Fatal("Shutdown outside the callback should succeed after a refused attempt")
	}
}

// TestFrameworkStart_RejectsDoubleStart 验证重复 Start 被拒绝。
func TestFrameworkStart_RejectsDoubleStart(t *testing.T) {
	framework := &Framework{}
	// 直接占用 running 标志，模拟"已启动"。
	framework.running.Store(true)

	result := framework.Start("00000000-0000-4000-8000-000000000000")
	if result.HasValue() {
		t.Fatal("Start on an already-running framework should fail")
	}
	if result.Err == "" {
		t.Fatal("error message should be non-empty")
	}
}
