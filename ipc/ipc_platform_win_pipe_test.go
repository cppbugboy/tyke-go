//go:build windows

package ipc

import (
	"testing"
	"time"
)

// TestPipeListenerRejectsDuplicateName 验证同名服务端的第二次 Start 会失败。
//
// 命名管道没有内核级的"端口占用"概念：只有第一个实例带
// FILE_FLAG_FIRST_PIPE_INSTANCE 时，CreateNamedPipe 才会以 ERROR_ACCESS_DENIED
// 拒绝同名的第二个监听器。该实例必须同步创建，否则第二个服务端会 Start
// "成功"，但客户端永远连不到它。
func TestPipeListenerRejectsDuplicateName(t *testing.T) {
	SetAFUnixEnabled(false)
	defer SetAFUnixEnabled(true)

	name := uniqueName(t)
	cb := func(id ClientId, data []byte, send ServerSendDataCallback) *uint32 {
		if send != nil {
			send(id, data)
		}
		n := uint32(len(data))
		return &n
	}

	first := NewIPCServer()
	if r := first.Start(name, cb); !r.HasValue() {
		t.Fatalf("first server start failed: %s", r.Err)
	}
	defer first.Stop()

	second := NewIPCServer()
	defer second.Stop()
	r := second.Start(name, cb)
	if r.HasValue() {
		t.Fatal("second server with the same name must fail to start")
	}

	// 第一个服务端仍然可用：客户端能连上并完成一次回显。
	conn := NewIPCConnection()
	if rr := conn.Connect(name, 3000); !rr.HasValue() {
		t.Fatalf("connect to the first server failed: %s", rr.Err)
	}
	defer conn.Close()
	if rr := conn.Write([]byte("ping"), 3000); !rr.HasValue() {
		t.Fatalf("write failed: %s", rr.Err)
	}
	var got []byte
	deadline := time.Now().Add(3 * time.Second)
	for len(got) == 0 && time.Now().Before(deadline) {
		res := conn.ReadLoop(func(d []byte) bool { got = append([]byte(nil), d...); return true }, 500)
		_ = res
	}
	if string(got) != "ping" {
		t.Fatalf("echo = %q, want ping", got)
	}
}

// TestPipeListenerStopUnblocksAllSlots 验证 Stop 会让所有等待中的槽位退出，
// 即使其中没有任何一条连接建立过。
func TestPipeListenerStopUnblocksAllSlots(t *testing.T) {
	SetAFUnixEnabled(false)
	defer SetAFUnixEnabled(true)

	name := uniqueName(t)
	server := NewIPCServer()
	if r := server.Start(name, func(ClientId, []byte, ServerSendDataCallback) *uint32 {
		n := uint32(0)
		return &n
	}); !r.HasValue() {
		t.Fatalf("server start failed: %s", r.Err)
	}

	done := make(chan struct{})
	go func() {
		server.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return within 5s")
	}
}
