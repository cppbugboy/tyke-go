// 前两组用例直接驱动 clientConnState（读循环的唯一实现，两平台共用），
// 用 net.Pipe 精确控制字节边界；因此不受平台传输差异干扰。
package ipc

import (
	"github.com/cppbugboy/tyke-go/protocol"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// rawFrame 构造一条传输帧（绕过 Write 的分片逻辑，按字节控制读边界）。
func rawFrame(frameType byte, payload []byte) []byte {
	return protocol.BuildFrame(frameType, payload)
}

// newPipeConnState 返回一个接好 net.Pipe 的读循环状态与对端。
func newPipeConnState() (*clientConnState, net.Conn, net.Conn) {
	server, client := net.Pipe()
	return &clientConnState{}, client, server
}

// TestReadLoopKeepsPartialFrameAcrossTimeout 验证"一次读超时不得丢半帧"。
func TestReadLoopKeepsPartialFrameAcrossTimeout(t *testing.T) {
	state, client, server := newPipeConnState()
	defer client.Close()
	defer server.Close()

	full := make([]byte, 4096)
	for i := range full {
		full[i] = byte(i%251 + 1)
	}
	frame := rawFrame(protocol.MsgData, full)
	split := len(frame) / 2

	writeErr := make(chan error, 1)
	go func() {
		if _, err := server.Write(frame[:split]); err != nil {
			writeErr <- err
			return
		}
		// 让客户端第一次 ReadLoop 因超时返回。
		time.Sleep(150 * time.Millisecond)
		_, err := server.Write(frame[split:])
		writeErr <- err
	}()

	// 第一次：只收到半帧，必须超时，且不得消费掉半帧。
	first := state.readLoop(client, func([]byte) bool { return true }, 60)
	if first.Status() != ReadLoopTimeout {
		t.Fatalf("first readLoop status = %v, want timeout (err=%s)", first.Status(), first.Err)
	}

	var got []byte
	second := state.readLoop(client, func(data []byte) bool {
		got = append([]byte(nil), data...)
		return true
	}, 3000)
	if second.Status() != ReadLoopStoppedByCallback {
		t.Fatalf("second readLoop status = %v, want stopped_by_callback (err=%s)", second.Status(), second.Err)
	}
	if err := <-writeErr; err != nil {
		t.Fatalf("peer write failed: %v", err)
	}
	if len(got) != len(full) {
		t.Fatalf("delivered %d bytes, want %d (partial frame was dropped)", len(got), len(full))
	}
	for i := range full {
		if got[i] != full[i] {
			t.Fatalf("byte %d mismatch: got %d want %d", i, got[i], full[i])
		}
	}
}

// TestClientCloseKeepsQueuedMessages 验证连接级关闭的语义。
func TestClientCloseKeepsQueuedMessages(t *testing.T) {
	name := uniqueName(t)
	var handled atomic.Int32
	startTestServer(t, name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		time.Sleep(50 * time.Millisecond)
		handled.Add(1)
		n := uint32(len(data))
		return &n
	}, nil)

	conn := NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	if r := conn.Write([]byte("first"), 3000); !r.HasValue() {
		t.Fatalf("write first failed: %s", r.Err)
	}
	if r := conn.Write([]byte("second"), 3000); !r.HasValue() {
		t.Fatalf("write second failed: %s", r.Err)
	}
	// 两条消息都已进入派发器队列后立刻关闭连接。
	time.Sleep(10 * time.Millisecond)
	conn.Close()

	if !waitUntil(func() bool { return handled.Load() >= 2 }, 2*time.Second) {
		t.Fatalf("handled %d messages after close, want 2 (queued message was dropped)", handled.Load())
	}
}

// TestFragmentTotalSizeChangeRejected 验证服务端拒绝中途变更 total_size。
func TestFragmentTotalSizeChangeRejected(t *testing.T) {
	name := uniqueName(t)
	var handled atomic.Int32
	startTestServer(t, name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		handled.Add(1)
		n := uint32(len(data))
		return &n
	}, nil)

	conn := NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	defer conn.Close()

	chunkA := make([]byte, 100)
	chunkB := make([]byte, 100)
	// 第一片：total=200, offset=0。
	if r := conn.WriteFrame(protocol.BuildFrame(protocol.MsgDataFragment, protocol.BuildFragmentPayload(200, 0, chunkA)), 3000); !r.HasValue() {
		t.Fatalf("write first fragment failed: %s", r.Err)
	}
	// 第二片：total=300（中途变化），offset=100。
	_ = conn.WriteFrame(protocol.BuildFrame(protocol.MsgDataFragment, protocol.BuildFragmentPayload(300, 100, chunkB)), 3000)

	time.Sleep(300 * time.Millisecond)
	if n := handled.Load(); n != 0 {
		t.Fatalf("callback invoked %d times, want 0 (total_size change must be rejected)", n)
	}
}

// TestClientFragmentContinuity 验证客户端侧的分片连续性校验。
//
// 同一 state 上先喂 offset=0 的分片，再喂 offset=200（空洞）的分片，
// 必须报错而不是把它拼成"完整消息"。
func TestClientFragmentContinuity(t *testing.T) {
	state, client, server := newPipeConnState()
	defer client.Close()
	defer server.Close()

	first := rawFrame(protocol.MsgDataFragment, protocol.BuildFragmentPayload(400, 0, make([]byte, 100)))
	hole := rawFrame(protocol.MsgDataFragment, protocol.BuildFragmentPayload(400, 200, make([]byte, 100)))

	go func() {
		_, _ = server.Write(first)
		_, _ = server.Write(hole)
	}()

	r := state.readLoop(client, func([]byte) bool { return true }, 2000)
	if r.Status() != ReadLoopError {
		t.Fatalf("status = %v, want error (hole fragment must be rejected)", r.Status())
	}
}

// TestPoolZeroIdleTimeoutNeverReclaims 验证 IdleTimeoutMs=0 表示"不回收"。
func TestPoolZeroIdleTimeoutNeverReclaims(t *testing.T) {
	name := uniqueName(t)
	startTestServer(t, name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		n := uint32(len(data))
		return &n
	}, nil)

	cfg := DefaultConnectionPoolConfig()
	cfg.IdleTimeoutMs = 0 // 0 = 不回收
	cfg.MinIdleConnections = 0
	cfg.MaxConnections = 4
	pool := NewConnectionPool(name, cfg)
	defer pool.Stop()

	conn, err := pool.Acquire()
	if err != nil {
		t.Fatalf("acquire failed: %v", err)
	}
	pool.Release(conn, false)
	if got := pool.GetIdleCount(); got != 1 {
		t.Fatalf("idle = %d after release, want 1", got)
	}

	time.Sleep(1200 * time.Millisecond)
	if got := pool.GetIdleCount(); got != 1 {
		t.Fatalf("idle = %d after 1.2s with IdleTimeoutMs=0, want 1 (must not reclaim)", got)
	}
}

// TestPoolMaxConnectionsCountsIdle 验证上限口径含 idle（与 C++ 的
// total_connections_ 一致）。
func TestPoolMaxConnectionsCountsIdle(t *testing.T) {
	name := uniqueName(t)
	startTestServer(t, name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		n := uint32(len(data))
		return &n
	}, nil)

	cfg := DefaultConnectionPoolConfig()
	cfg.MaxConnections = 2
	cfg.MinIdleConnections = 0
	cfg.IdleTimeoutMs = 60000
	cfg.AcquireTimeoutMs = 400
	pool := NewConnectionPool(name, cfg)
	defer pool.Stop()

	// 先建一条并归还：它变成 idle，但按 C++ 口径仍占用 max 的一个名额。
	first, err := pool.Acquire()
	if err != nil {
		t.Fatalf("warm-up acquire failed: %v", err)
	}
	pool.Release(first, false)
	if got := pool.GetIdleCount(); got != 1 {
		t.Fatalf("idle = %d after release, want 1", got)
	}

	const workers = 3
	var held sync.WaitGroup
	var succeeded atomic.Int32
	release := make(chan struct{})
	for i := 0; i < workers; i++ {
		held.Add(1)
		go func() {
			defer held.Done()
			conn, err := pool.Acquire()
			if err != nil {
				return
			}
			succeeded.Add(1)
			<-release // 持有到测试结束
			pool.Release(conn, false)
		}()
	}

	// 给足时间让三个 goroutine 都走完"取 idle / 试着新建"的路径。
	time.Sleep(2 * time.Duration(cfg.AcquireTimeoutMs) * time.Millisecond)
	got := succeeded.Load()
	close(release)
	held.Wait()

	if got > 2 {
		t.Fatalf("held %d connections with MaxConnections=2 (idle must count toward the limit)", got)
	}
	if got < 1 {
		t.Fatalf("held %d connections, want at least 1", got)
	}
}

// TestReadLoopStatusValues 验证五种结束原因都能被观察到。
func TestReadLoopStatusValues(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		state, client, server := newPipeConnState()
		defer client.Close()
		defer server.Close()

		r := state.readLoop(client, func([]byte) bool { return true }, 60)
		if r.Status() != ReadLoopTimeout {
			t.Fatalf("status = %v, want timeout", r.Status())
		}
		if r.Status().String() != "timeout" {
			t.Fatalf("Status().String() = %q", r.Status().String())
		}
	})

	t.Run("peer_closed", func(t *testing.T) {
		state, client, server := newPipeConnState()
		defer client.Close()

		go func() {
			time.Sleep(30 * time.Millisecond)
			server.Close()
		}()
		r := state.readLoop(client, func([]byte) bool { return true }, 3000)
		if r.Status() != ReadLoopPeerClosed {
			t.Fatalf("status = %v, want peer_closed (err=%s)", r.Status(), r.Err)
		}
	})

	t.Run("closed_by_local", func(t *testing.T) {
		state, client, server := newPipeConnState()
		defer server.Close()

		done := make(chan ReadLoopResult, 1)
		go func() {
			done <- state.readLoop(client, func([]byte) bool { return true }, 5000)
		}()
		time.Sleep(50 * time.Millisecond)
		state.markClosed()
		client.Close()
		select {
		case r := <-done:
			if r.Status() != ReadLoopClosedByLocal {
				t.Fatalf("status = %v, want closed_by_local (err=%s)", r.Status(), r.Err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("readLoop was not woken by Close()")
		}
	})

	t.Run("stopped_by_callback", func(t *testing.T) {
		state, client, server := newPipeConnState()
		defer client.Close()
		defer server.Close()

		go func() {
			_, _ = server.Write(rawFrame(protocol.MsgData, []byte("x")))
		}()
		r := state.readLoop(client, func(data []byte) bool { return string(data) == "x" }, 3000)
		if r.Status() != ReadLoopStoppedByCallback {
			t.Fatalf("status = %v, want stopped_by_callback", r.Status())
		}
	})
}

// TestEmptyLogicalMessageDelivered 验证 0 字节载荷的逻辑消息也会交付。
func TestEmptyLogicalMessageDelivered(t *testing.T) {
	state, client, server := newPipeConnState()
	defer client.Close()
	defer server.Close()

	go func() {
		_, _ = server.Write(rawFrame(protocol.MsgData, nil))
		_, _ = server.Write(rawFrame(protocol.MsgData, []byte("next")))
	}()

	var msgs []string
	var mu sync.Mutex
	r := state.readLoop(client, func(data []byte) bool {
		mu.Lock()
		msgs = append(msgs, string(data))
		n := len(msgs)
		mu.Unlock()
		return n >= 2
	}, 3000)
	if r.Status() != ReadLoopStoppedByCallback {
		t.Fatalf("status = %v, want stopped_by_callback (err=%s)", r.Status(), r.Err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(msgs) != 2 {
		t.Fatalf("got %d messages, want 2 (empty message must be delivered)", len(msgs))
	}
	if msgs[0] != "" || msgs[1] != "next" {
		t.Fatalf("got %q, want [\"\", \"next\"]", msgs)
	}
}

// TestCorruptHeaderThenValidFrameSameRead 验证坏帧头之后的合法帧
// 在同一次读里恢复（protocol.ExtractFrame 只丢 4 字节，读循环必须重试）。
func TestCorruptHeaderThenValidFrameSameRead(t *testing.T) {
	state, client, server := newPipeConnState()
	defer client.Close()
	defer server.Close()

	go func() {
		// 4 字节坏帧头（total_len = 0xFFFFFFFF，越界）+ 紧随其后的完整合法帧，
		// 一次性写入，保证落在同一次 Read 里。protocol.ExtractFrame 丢弃 4 字节后，
		// 读循环必须**立即重试**并解出合法帧，而不是等下一次读。
		stream := []byte{0xFF, 0xFF, 0xFF, 0xFF}
		stream = append(stream, rawFrame(protocol.MsgData, []byte("ok"))...)
		_, _ = server.Write(stream)
	}()

	var got string
	r := state.readLoop(client, func(data []byte) bool {
		got = string(data)
		return true
	}, 3000)
	if r.Status() != ReadLoopStoppedByCallback {
		t.Fatalf("status = %v, want stopped_by_callback (err=%s)", r.Status(), r.Err)
	}
	if got != "ok" {
		t.Fatalf("got %q, want %q (valid frame after corrupt header must be recovered)", got, "ok")
	}
}

// TestReadLoopResultZeroValueIsNotSuccess 验证零值不再被当作成功。
//
// ReadLoopStatus 的零值是 ReadLoopInvalid，Status() 统一按 ReadLoopError
// 上报，与 C++ 侧默认 kError 对齐：任何漏赋值都不会被静默判成功。
func TestReadLoopResultZeroValueIsNotSuccess(t *testing.T) {
	var zero ReadLoopResult
	if got := zero.Status(); got != ReadLoopError {
		t.Fatalf("zero-value Status() = %v, want %v", got, ReadLoopError)
	}
	if zero.IsPeerClosed() || zero.IsClosedByLocal() {
		t.Fatal("zero-value must not report peer-closed/closed-by-local")
	}
	if zero.Err != "" {
		t.Fatal("zero-value Err is a construction artifact; Status() must carry the failure")
	}
	if ReadLoopInvalid != 0 {
		t.Fatalf("ReadLoopInvalid must be the zero value, got %d", ReadLoopInvalid)
	}

	// 显式构造的四种正常状态不受影响。
	cases := []struct {
		status ReadLoopStatus
		want   ReadLoopStatus
	}{
		{ReadLoopStoppedByCallback, ReadLoopStoppedByCallback},
		{ReadLoopPeerClosed, ReadLoopPeerClosed},
		{ReadLoopTimeout, ReadLoopTimeout},
		{ReadLoopClosedByLocal, ReadLoopClosedByLocal},
		{ReadLoopError, ReadLoopError},
	}
	for _, c := range cases {
		if got := NewReadLoopResult(c.status, "x").Status(); got != c.want {
			t.Fatalf("status %v round-trip = %v", c.status, got)
		}
	}
	if NewReadLoopResult(ReadLoopStoppedByCallback, "").Err != "" {
		t.Fatal("stopped-by-callback must carry no error text")
	}
}
