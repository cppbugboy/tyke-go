// 这两条的共同症状是"同步调用拿到别人的响应"：
//   连接池复用 + "读一次即完成" → 上一次超时请求的回包被下一次读走；
//   ReadLoop 回调返回 true 时直接 return，残留字节留到下一次调用。
package ipc

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func TestIPCClientSend_RepeatedRoundtrips_N1(t *testing.T) {
	name := uniqueName(t)
	startTestServer(t, name, func(id ClientId, data []byte, send ServerSendDataCallback) *uint32 {
		reply := make([]byte, 0, len(data)+5)
		reply = append(reply, "echo:"...)
		reply = append(reply, data...)
		_ = send(id, reply)
		n := uint32(len(data))
		return &n
	}, nil)

	for round := 0; round < 3; round++ {
		want := fmt.Sprintf("resp-%d", round)
		var delivered string
		result := IPCClientSend(name, []byte(want), func(data []byte) bool {
			delivered = string(data)
			return true
		}, 3000)
		if !result.HasValue() {
			t.Fatalf("round %d: IPCClientSend failed: %s", round, result.Err)
		}
		// 关键断言：必须**恰好**是本轮响应。
		if delivered != "echo:"+want {
			t.Fatalf("round %d: delivered %q, want %q", round, delivered, "echo:"+want)
		}
	}
}

func TestIPCClientSend_ClosesConnection_N1(t *testing.T) {
	name := uniqueName(t)
	var connected atomic.Int64
	var disconnected atomic.Int64

	startTestServer(t, name, func(id ClientId, data []byte, send ServerSendDataCallback) *uint32 {
		_ = send(id, []byte("ok"))
		n := uint32(len(data))
		return &n
	}, func(s *IPCServer) {
		s.SetConnectedCallback(func(ClientId) { connected.Add(1) })
		s.SetDisconnectedCallback(func(ClientId) { disconnected.Add(1) })
	})

	for round := 0; round < 3; round++ {
		if r := IPCClientSend(name, []byte("ping"), func([]byte) bool { return true }, 3000); !r.HasValue() {
			t.Fatalf("round %d failed: %s", round, r.Err)
		}
	}

	// 每次都应当新建一条连接，并在读完响应后关闭它。
	if !waitUntil(func() bool { return connected.Load() >= 3 }, 3*time.Second) {
		t.Fatalf("expected >=3 connections, got %d", connected.Load())
	}
	if !waitUntil(func() bool { return disconnected.Load() >= 3 }, 3*time.Second) {
		t.Fatalf("expected >=3 disconnects (connection must be closed per call), got %d", disconnected.Load())
	}
}

func TestIPCClientSend_TimeoutThenRetry_N1(t *testing.T) {
	name := uniqueName(t)
	var callIndex atomic.Int64

	startTestServer(t, name, func(id ClientId, data []byte, send ServerSendDataCallback) *uint32 {
		idx := callIndex.Add(1)
		reply := append([]byte(fmt.Sprintf("r%d:", idx)), data...)
		// 第一次故意慢一点，让客户端超时（模拟"服务端稍后才回包"）。
		if idx == 1 {
			time.Sleep(400 * time.Millisecond)
		}
		_ = send(id, reply)
		n := uint32(len(data))
		return &n
	}, nil)

	// 第一次：给 100ms，必然超时。
	first := IPCClientSend(name, []byte("a"), func([]byte) bool { return true }, 100)
	if first.HasValue() {
		t.Fatal("first call should have timed out")
	}

	// 等第一条请求真的被服务端处理完（它会在超时之后才回包）。
	time.Sleep(600 * time.Millisecond)

	// 第二次：必须拿到 r2:a，绝不能是 r1:a。
	var delivered string
	second := IPCClientSend(name, []byte("a"), func(data []byte) bool {
		delivered = string(data)
		return true
	}, 3000)
	if !second.HasValue() {
		t.Fatalf("second call failed: %s", second.Err)
	}
	if delivered != "r2:a" {
		t.Fatalf("delivered %q, want %q (previous timed-out response leaked)", delivered, "r2:a")
	}
}

func TestReadLoop_NoResidueAcrossCalls_N21(t *testing.T) {
	name := uniqueName(t)
	startTestServer(t, name, func(id ClientId, data []byte, send ServerSendDataCallback) *uint32 {
		reply := append([]byte("r:"), data...)
		_ = send(id, reply)
		n := uint32(len(data))
		return &n
	}, nil)

	conn := NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	defer conn.Close()

	for round := 0; round < 3; round++ {
		payload := fmt.Sprintf("m%d", round)
		if r := conn.Write([]byte(payload), 3000); !r.HasValue() {
			t.Fatalf("round %d write failed: %s", round, r.Err)
		}
		var delivered string
		if r := conn.ReadLoop(func(data []byte) bool {
			delivered = string(data)
			return true // 收到一条即返回：这正是残留会发生的路径
		}, 3000); r.Status() != ReadLoopStoppedByCallback {
			t.Fatalf("round %d read failed: %s", round, r.Err)
		}
		want := "r:" + payload
		if delivered != want {
			t.Fatalf("round %d: delivered %q, want %q", round, delivered, want)
		}
	}
}
