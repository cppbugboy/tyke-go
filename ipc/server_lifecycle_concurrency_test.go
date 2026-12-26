package ipc

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cppbugboy/tyke-go/common"
)

// TestServerStartDoubleReturnsAlreadyStarted 验证重复 Start 返回机器可读分类。
func TestServerStartDoubleReturnsAlreadyStarted(t *testing.T) {
	name := uniqueName(t)
	srv := NewIPCServer()
	cb := func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		n := uint32(len(data))
		return &n
	}
	if r := srv.Start(name, cb); !r.HasValue() {
		t.Fatalf("first Start failed: %s", r.Err)
	}
	defer srv.Stop()
	r := srv.Start(name, cb)
	if r.HasValue() {
		t.Fatal("second Start should fail")
	}
	if r.Code != common.TransportErrorAlreadyStarted {
		t.Fatalf("second Start code = %v, want AlreadyStarted", r.Code)
	}
}

// TestServerStartInvalidNameReturnsInvalidArgument 验证非法服务名分类。
func TestServerStartInvalidNameReturnsInvalidArgument(t *testing.T) {
	srv := NewIPCServer()
	r := srv.Start("bad/name with spaces", nil)
	if r.HasValue() {
		t.Fatal("Start with invalid name should fail")
	}
	if r.Code != common.TransportErrorInvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument", r.Code)
	}
	if srv.IsListening() {
		t.Fatal("failed Start must not leave server listening")
	}
}

// TestServerStartFailureRollsBackAndCanRetry 验证失败启动回滚，之后可重新启动。
func TestServerStartFailureRollsBackAndCanRetry(t *testing.T) {
	srv := NewIPCServer()
	bad := srv.Start("bad/name", nil)
	if bad.HasValue() {
		t.Fatal("invalid start should fail")
	}
	if srv.IsListening() {
		t.Fatal("failed Start must not leave IsListening=true")
	}
	// 回滚后同一实例可正常启动。
	name := uniqueName(t)
	if r := srv.Start(name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		n := uint32(len(data))
		return &n
	}); !r.HasValue() {
		t.Fatalf("Start after failed Start failed: %s", r.Err)
	}
	defer srv.Stop()
	if !srv.IsListening() {
		t.Fatal("server should be listening after successful retry")
	}
}

// TestServerStopConcurrentCallersShareCompletion 验证：
//   - 多个并发 Stop 调用者都等到完全停止后才返回；
//   - 首个 Stop 返回后 accept 循环已退出、连接已回收、断开通知只发一次；
//   - 之后可重新 Start 同一名字。
func TestServerStopConcurrentCallersShareCompletion(t *testing.T) {
	name := uniqueName(t)
	var disc atomic.Int32
	var conn atomic.Int32
	srv := NewIPCServer()
	srv.SetDisconnectedCallback(func(ClientId) { disc.Add(1) })
	srv.SetConnectedCallback(func(ClientId) { conn.Add(1) })
	if r := srv.Start(name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		n := uint32(len(data))
		return &n
	}); !r.HasValue() {
		t.Fatalf("Start failed: %s", r.Err)
	}

	client := NewIPCConnection()
	if r := client.Connect(name, 3000); !r.HasValue() {
		srv.Stop()
		t.Fatalf("connect failed: %s", r.Err)
	}
	if !waitUntil(func() bool { return conn.Load() == 1 }, 3*time.Second) {
		client.Close()
		srv.Stop()
		t.Fatal("server did not register connection")
	}

	const callers = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			srv.Stop()
		}()
	}
	close(start)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent Stop callers did not finish")
	}
	if disc.Load() != 1 {
		t.Fatalf("disconnected callback fired %d times, want 1", disc.Load())
	}
	if srv.IsListening() {
		t.Fatal("IsListening still true after Stop")
	}
	client.Close()

	// 下一代可重新监听同名服务。
	if r := srv.Start(name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		n := uint32(len(data))
		return &n
	}); !r.HasValue() {
		t.Fatalf("restart failed: %s", r.Err)
	}
	if !srv.IsListening() {
		t.Fatal("restarted server not listening")
	}
	srv.Stop()
}

// TestServerStopWaitsForCurrentGenerationReclamation 验证 Stop 不会在
// 本代连接处理 goroutine 仍在读时返回；停后与重启后的连接互不干扰。
func TestServerStopWaitsForCurrentGenerationReclamation(t *testing.T) {
	name := uniqueName(t)
	var served atomic.Int32
	cb := func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		served.Add(1)
		n := uint32(len(data))
		return &n
	}
	srv := NewIPCServer()
	if r := srv.Start(name, cb); !r.HasValue() {
		t.Fatalf("Start failed: %s", r.Err)
	}
	for round := 0; round < 5; round++ {
		client := NewIPCConnection()
		if r := client.Connect(name, 3000); !r.HasValue() {
			t.Fatalf("round %d connect failed: %s", round, r.Err)
		}
		if r := client.Write([]byte("ping"), 2000); !r.HasValue() {
			t.Fatalf("round %d write failed: %s", round, r.Err)
		}
		if !waitUntil(func() bool { return served.Load() >= int32(round+1) }, 2*time.Second) {
			t.Fatalf("round %d: message not served", round)
		}
		srv.Stop()
		if srv.IsListening() {
			t.Fatalf("round %d: still listening after Stop", round)
		}
		client.Close()
		if r := srv.Start(name, cb); !r.HasValue() {
			t.Fatalf("round %d restart failed: %s", round, r.Err)
		}
	}
	srv.Stop()
}

// TestServerStopInsideDataCallbackIsRefused 验证在服务端数据回调内部调用 Stop
// 会被拒绝（避免自我等待死锁），服务端保持运行，回调之外 Stop 正常完成。
func TestServerStopInsideDataCallbackIsRefused(t *testing.T) {
	name := uniqueName(t)
	cbDone := make(chan struct{})
	srv := NewIPCServer()
	var once sync.Once
	if r := srv.Start(name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		// 直接在当前（池任务）goroutine 调用 Stop：必须被拒绝并立即返回。
		srv.Stop()
		once.Do(func() { close(cbDone) })
		n := uint32(len(data))
		return &n
	}); !r.HasValue() {
		t.Fatalf("Start failed: %s", r.Err)
	}
	defer srv.Stop()

	client := NewIPCConnection()
	if r := client.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	defer client.Close()
	if r := client.Write([]byte("x"), 2000); !r.HasValue() {
		t.Fatalf("write failed: %s", r.Err)
	}
	select {
	case <-cbDone:
	case <-time.After(3 * time.Second):
		t.Fatal("callback did not return; Stop inside callback likely deadlocked")
	}
	if !srv.IsListening() {
		t.Fatal("Stop inside callback must be refused, server must keep listening")
	}
}

// TestServerStopInsideDisconnectedCallbackIsRefused 验证 Stop 触发的断开通知
// 回调里再次调用 Stop 不会死锁。
func TestServerStopInsideDisconnectedCallbackIsRefused(t *testing.T) {
	name := uniqueName(t)
	var conn atomic.Int32
	var reentered atomic.Int32
	srv := NewIPCServer()
	srv.SetConnectedCallback(func(ClientId) { conn.Add(1) })
	srv.SetDisconnectedCallback(func(ClientId) {
		reentered.Add(1)
		srv.Stop() // 必须立即返回
	})
	if r := srv.Start(name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		n := uint32(len(data))
		return &n
	}); !r.HasValue() {
		t.Fatalf("Start failed: %s", r.Err)
	}
	client := NewIPCConnection()
	if r := client.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	if !waitUntil(func() bool { return conn.Load() == 1 }, 3*time.Second) {
		t.Fatal("no connection registered")
	}
	done := make(chan struct{})
	go func() { srv.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop deadlocked when disconnected callback called Stop")
	}
	client.Close()
	if reentered.Load() != 1 {
		t.Fatalf("disconnected callback reentered %d times, want 1", reentered.Load())
	}
}

// TestServerSendToClientErrorCodes 验证 SendToClient 错误分类可观测且不被
// IPCServer 包装层丢失。
func TestServerSendToClientErrorCodes(t *testing.T) {
	srv := NewIPCServer()
	r := srv.SendToClient(ClientId(99999), []byte("x"))
	if r.HasValue() || r.Code != common.TransportErrorNotFound {
		t.Fatalf("SendToClient unknown id = ok:%v code:%v, want NotFound", r.HasValue(), r.Code)
	}
	tooBig := make([]byte, common.MaxMessageLen+1)
	r = srv.SendToClient(ClientId(1), tooBig)
	if r.HasValue() || r.Code != common.TransportErrorMessageTooLarge {
		t.Fatalf("SendToClient too large = ok:%v code:%v, want MessageTooLarge", r.HasValue(), r.Code)
	}
}
