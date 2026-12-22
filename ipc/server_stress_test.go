package ipc

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestConnectDisconnectChurn：反复建连/断开（含每轮一条消息），
// 验证 on-demand 扩容、关闭路径与派发不会漏掉会话，Stop 能正常返回。
func TestConnectDisconnectChurn(t *testing.T) {
	name := testServerName()
	var served atomic.Int64
	srv := startTestServer(t, name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		served.Add(1)
		n := uint32(len(data))
		return &n
	}, nil)

	const rounds = 100
	payload := []byte("churn")
	for i := 0; i < rounds; i++ {
		conn := NewIPCConnection()
		if r := conn.Connect(name, 3000); !r.HasValue() {
			conn.Close()
			t.Fatalf("round %d: connect failed: %s", i, r.Err)
		}
		// 基线必须在 Write **之前**取：服务端可能在 Write 返回前就已经
		// 处理完这条消息（尤其 -race 下客户端发送路径更慢）。若在 Write
		// 之后取基线，那个"已经发生"的递增就永远等不到，测试会偶发失败。
		before := served.Load()
		if r := conn.Write(payload, 3000); !r.HasValue() {
			conn.Close()
			t.Fatalf("round %d: write failed: %s", i, r.Err)
		}
		if !waitUntil(func() bool { return served.Load() > before }, 10*time.Second) {
			conn.Close()
			t.Fatalf("round %d: server callback did not run", i)
		}
		conn.Close()
	}
	if got := served.Load(); got < rounds {
		t.Fatalf("served=%d, want >= %d", got, rounds)
	}

	stopStart := time.Now()
	srv.Stop()
	if elapsed := time.Since(stopStart); elapsed > 5*time.Second {
		t.Fatalf("Stop took %v under churn", elapsed)
	}
}

// TestStopBoundedWhenCallbackBlocked：用户回调阻塞时 Stop 仍须在
// 合理时间内返回（连接拆除不能被一个等不到的业务回调拖住）。
func TestStopBoundedWhenCallbackBlocked(t *testing.T) {
	name := testServerName()
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	srv := startTestServer(t, name, func(_ ClientId, _ []byte, _ ServerSendDataCallback) *uint32 {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return nil
	}, nil)

	conn := NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	defer conn.Close()
	if r := conn.Write([]byte("block"), 3000); !r.HasValue() {
		t.Fatalf("write failed: %s", r.Err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("callback never entered")
	}

	var wg sync.WaitGroup
	wg.Add(1)
	stopped := make(chan time.Duration, 1)
	go func() {
		defer wg.Done()
		start := time.Now()
		srv.Stop()
		stopped <- time.Since(start)
	}()
	select {
	case elapsed := <-stopped:
		close(release)
		if elapsed > 15*time.Second {
			t.Fatalf("Stop took %v with a blocked callback", elapsed)
		}
	case <-time.After(20 * time.Second):
		close(release)
		t.Fatal("Stop did not return while a callback was blocked")
	}
	wg.Wait()
}
