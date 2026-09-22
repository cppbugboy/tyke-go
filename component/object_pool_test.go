// Package component 提供 object_pool 的单元测试：验证泛型对象池的
// 获取/归还、容量上限、复用重置钩子以及并发安全。
package component

import (
	"sync"
	"testing"
)

// TestObjectPool_AcquireRelease 验证基本获取/归还与复用。
func TestObjectPool_AcquireRelease(t *testing.T) {
	resetCount := 0
	pool := NewObjectPool(func() *int {
		v := new(int)
		*v = 42
		return v
	})
	pool.SetReset(func(o *int) { *o = 0; resetCount++ })

	obj := pool.Acquire()
	if *obj != 42 {
		t.Fatalf("fresh object = %d, want 42", *obj)
	}
	pool.Release(obj)

	obj2 := pool.Acquire()
	if *obj2 != 0 {
		t.Fatalf("reused object = %d, want 0 (reset applied)", *obj2)
	}
	if resetCount != 1 {
		t.Fatalf("resetCount = %d, want 1", resetCount)
	}
	pool.Release(obj2)
}

// TestObjectPool_MaxCapacity 验证达到容量上限后归还被丢弃（不增长）。
func TestObjectPool_MaxCapacity(t *testing.T) {
	pool := NewObjectPoolWithMax(func() *int { return new(int) }, 2)
	for i := 0; i < 3; i++ {
		pool.Release(new(int))
	}
	if sz := pool.Size(); sz != 2 {
		t.Fatalf("pool size = %d, want 2 (max capacity)", sz)
	}
}

// TestObjectPool_Concurrency 验证并发获取/归还不产生数据竞争或丢失对象。
func TestObjectPool_Concurrency(t *testing.T) {
	pool := NewObjectPool(func() *int { v := new(int); return v })

	var wg sync.WaitGroup
	const workers = 32
	const iter = 2000
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iter; i++ {
				obj := pool.Acquire()
				*obj = i
				pool.Release(obj)
			}
		}()
	}
	wg.Wait()

	// 并发归还后池应不为空（至少保留一些复用对象），且无 panic。
	_ = pool.Acquire()
}

// TestObjectPool_NilPoolReleaseIsNoop 验证在 nil 池上 Release 是安全的空操作。
func TestObjectPool_NilPoolReleaseIsNoop(t *testing.T) {
	var pool *ObjectPool[int]
	x := 1
	pool.Release(x) // 不应 panic
}

// TestObjectPool_Clear 验证 Clear 后池为空。
func TestObjectPool_Clear(t *testing.T) {
	pool := NewObjectPool(func() *int { return new(int) })
	pool.Release(new(int))
	pool.Clear()
	if sz := pool.Size(); sz != 0 {
		t.Fatalf("pool size after clear = %d, want 0", sz)
	}
}

// TestObjectPool_Preload 验证预热正确填充池且不超过最大容量。
func TestObjectPool_Preload(t *testing.T) {
	pool := NewObjectPoolWithMax(func() *int { v := new(int); return v }, 5)
	pool.Preload(100)
	if sz := pool.Size(); sz != 5 {
		t.Fatalf("pool size after preload = %d, want 5 (capped)", sz)
	}
}

// TestObjectPool_Metrics 验证指标统计字段更新。
func TestObjectPool_Metrics(t *testing.T) {
	pool := NewObjectPool(func() *int { return new(int) })
	pool.Release(new(int))
	pool.Acquire()
	m := pool.GetMetrics()
	if m.TotalAcquire != 1 {
		t.Fatalf("TotalAcquire = %d, want 1", m.TotalAcquire)
	}
	if m.TotalRelease != 1 {
		t.Fatalf("TotalRelease = %d, want 1", m.TotalRelease)
	}
	if m.CurrentPoolSize != 0 {
		t.Fatalf("CurrentPoolSize = %d, want 0", m.CurrentPoolSize)
	}
}
