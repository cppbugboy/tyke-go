package ipc

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/cppbugboy/tyke-go/common"
)

// poolFakeConn 是 ClientConnection 的桩实现，用于在不建真实连接的前提下
// 精确控制空闲连接的"有效/失效"。
type poolFakeConn struct {
	valid  atomic.Bool
	closed atomic.Bool
}

func (f *poolFakeConn) Connect(string, uint32) common.BoolResult    { return common.OkBool(true) }
func (f *poolFakeConn) Write([]byte, uint32) common.BoolResult      { return common.OkBool(true) }
func (f *poolFakeConn) WriteFrame([]byte, uint32) common.BoolResult { return common.OkBool(true) }
func (f *poolFakeConn) Close()                                      { f.closed.Store(true) }
func (f *poolFakeConn) IsValid() bool                               { return f.valid.Load() }
func (f *poolFakeConn) ReadLoop(ClientRecvDataCallback, uint32) ReadLoopResult {
	return NewReadLoopResult(ReadLoopClosedByLocal, "")
}

func newPoolFakeConn(valid bool) *IPCConnection {
	impl := &poolFakeConn{}
	impl.valid.Store(valid)
	conn := &IPCConnection{impl: impl}
	conn.UpdateLastUsedTime()
	return conn
}

// TestPoolTakeIdleReclaimsWhenInvalid 验证：从 idle 中摘除失效连接时，
// total（idle + active）必须同步递减。
//
// idle 连接已计入 total；销毁后不回收名额的话，canCreate/canCreateAgain
// 会永远判定"已满"，池看起来没有连接可建，等待者只能等到 ErrPoolExhausted。
func TestPoolTakeIdleReclaimsWhenInvalid(t *testing.T) {
	cfg := DefaultConnectionPoolConfig()
	cfg.MaxConnections = 2
	cfg.IdleTimeoutMs = 0
	pool := NewConnectionPool("pool-take-idle", cfg)
	defer pool.Stop()

	valid := newPoolFakeConn(true)
	broken := newPoolFakeConn(false)

	// idle 尾部是失效连接，头部是有效连接；total 对应 2 条。
	pool.mu.Lock()
	pool.idle = []*IPCConnection{valid, broken}
	atomic.StoreInt32(&pool.total, 2)
	pool.mu.Unlock()

	pool.mu.Lock()
	got := pool.takeIdleLocked()
	pool.mu.Unlock()

	if got != valid {
		t.Fatalf("takeIdleLocked returned %p, want the valid connection %p", got, valid)
	}
	if !broken.impl.(*poolFakeConn).closed.Load() {
		t.Fatal("invalid idle connection must be closed")
	}
	if n := atomic.LoadInt32(&pool.total); n != 1 {
		t.Fatalf("total = %d after reclaiming one invalid idle connection, want 1", n)
	}
	if n := len(pool.idle); n != 0 {
		t.Fatalf("idle = %d after takeIdleLocked, want 0", n)
	}

	// 再取一次：已经没有空闲连接，total 保持 1 不变。
	pool.mu.Lock()
	if again := pool.takeIdleLocked(); again != nil {
		pool.mu.Unlock()
		t.Fatal("takeIdleLocked must return nil when the idle list is empty")
	}
	pool.mu.Unlock()
	if n := atomic.LoadInt32(&pool.total); n != 1 {
		t.Fatalf("total = %d with no idle connections, want 1", n)
	}
}

// TestPoolTakeIdleAllInvalidReleasesAllQuota 验证全失效时名额被全部回收，
// 后续 Acquire 可以重新建连而不是报 ErrPoolExhausted。
func TestPoolTakeIdleAllInvalidReleasesAllQuota(t *testing.T) {
	cfg := DefaultConnectionPoolConfig()
	cfg.MaxConnections = 2
	cfg.MinIdleConnections = 0
	cfg.IdleTimeoutMs = 0
	cfg.AcquireTimeoutMs = 500
	pool := NewConnectionPool("pool-all-invalid", cfg)
	defer pool.Stop()
	pool.createConnection = func() *IPCConnection { return newPoolFakeConn(true) }

	pool.mu.Lock()
	pool.idle = []*IPCConnection{newPoolFakeConn(false), newPoolFakeConn(false)}
	atomic.StoreInt32(&pool.total, 2)
	pool.mu.Unlock()

	conn, err := pool.Acquire()
	if err != nil {
		t.Fatalf("acquire failed after reclaiming all invalid idle connections: %v", err)
	}
	if conn == nil {
		t.Fatal("acquire returned nil connection without error")
	}
	if n := atomic.LoadInt32(&pool.total); n != 1 {
		t.Fatalf("total = %d after acquiring one new connection, want 1", n)
	}
	pool.Release(conn, false)
}

// onceValidConn 在前 validChecks 次 IsValid 检查时报告有效，之后报告失效。
// 用于确定地构造"连接归还到 idle 时还有效、被等待者取走时已失效"的时序：
// Release 的检查是第 1 次，等待者在等待路径上的检查是第 2 次。
type onceValidConn struct {
	poolFakeConn
	validChecks atomic.Int32
}

func (o *onceValidConn) IsValid() bool { return o.validChecks.Add(1) <= 1 }

// TestPoolWaitPathReclaimsInvalidIdle 覆盖等待路径上的名额回收：等待者从
// idle 取到失效连接后必须递减 total，才能在同一轮里重新建连；漏减则
// total 永远停在上限，等待者只能等到 ErrPoolExhausted。
func TestPoolWaitPathReclaimsInvalidIdle(t *testing.T) {
	cfg := DefaultConnectionPoolConfig()
	cfg.MaxConnections = 1
	cfg.MinIdleConnections = 0
	cfg.IdleTimeoutMs = 0 // 不启清理协程，IsValid 的调用顺序完全由本用例决定
	cfg.AcquireTimeoutMs = 500

	pool := NewConnectionPool("pool-wait-reclaim", cfg)
	defer pool.Stop()
	pool.createConnection = func() *IPCConnection { return newPoolFakeConn(true) }

	heldConn := &IPCConnection{impl: &onceValidConn{}}
	heldConn.UpdateLastUsedTime()
	pool.mu.Lock()
	atomic.StoreInt32(&pool.active, 1)
	atomic.StoreInt32(&pool.total, 1)
	pool.mu.Unlock()

	done := make(chan error, 1)
	go func() {
		conn, err := pool.Acquire()
		if err == nil {
			pool.Release(conn, true)
		}
		done <- err
	}()

	// 切到等待路径：同一条连接归还到 idle，名额仍占着 total。
	time.Sleep(50 * time.Millisecond)
	pool.Release(heldConn, false)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("acquire did not recover after destroying an invalid idle connection: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("acquire hung")
	}
}
