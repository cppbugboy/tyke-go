//go:build windows

package ipc

import (
	"fmt"
	"os"
	"testing"
)

// TestAFUnixTransportOnWindows 验证 Windows 上 AF_UNIX 传输端到端可用。
//
// 覆盖：探测 → 建 socket 文件 → 服务端监听 → 客户端连接 → 收发回显 →
// Stop 后清理文件。
func TestAFUnixTransportOnWindows(t *testing.T) {
	if !AFUnixAvailable() {
		t.Skip("AF_UNIX 不可用，本机回退命名管道")
	}
	name := fmt.Sprintf("afunix_probe_%d", os.Getpid())
	path := unixSocketName(name)
	t.Logf("AFUnixAvailable=true, socket=%s", path)

	server := NewIPCServer()
	if r := server.Start(name, func(id ClientId, data []byte, send ServerSendDataCallback) *uint32 {
		if send != nil {
			send(id, data)
		}
		n := uint32(len(data))
		return &n
	}); !r.HasValue() {
		t.Fatalf("server start failed: %s", r.Err)
	}
	if _, err := os.Stat(path); err != nil {
		server.Stop()
		t.Fatalf("socket file missing after Start: %v", err)
	}

	conn := NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		server.Stop()
		t.Fatalf("connect failed: %s", r.Err)
	}
	if r := conn.Write([]byte("hello-afunix"), 3000); !r.HasValue() {
		conn.Close()
		server.Stop()
		t.Fatalf("write failed: %s", r.Err)
	}

	var got []byte
	res := conn.ReadLoop(func(d []byte) bool { got = append([]byte(nil), d...); return true }, 3000)
	if res.Status() != ReadLoopStoppedByCallback {
		t.Fatalf("read failed: %v (%s)", res.Status(), res.Err)
	}
	if string(got) != "hello-afunix" {
		t.Fatalf("echo = %q, want hello-afunix", got)
	}

	conn.Close()
	server.Stop()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("socket file should be removed after Stop, stat err=%v", err)
	}
}

// TestAFUnixFallbackToPipe 验证显式关闭 AF_UNIX 后会回退到命名管道。
func TestAFUnixFallbackToPipe(t *testing.T) {
	SetAFUnixEnabled(false)
	defer SetAFUnixEnabled(true)
	if AFUnixAvailable() {
		t.Fatal("AFUnixAvailable should be false after SetAFUnixEnabled(false)")
	}
	if _, ok := createServerImpl().(*serverImplWin); !ok {
		t.Fatalf("expected named-pipe server fallback, got %T", createServerImpl())
	}
	if _, ok := createClientConnectionImpl().(*clientConnectionImplWin); !ok {
		t.Fatalf("expected named-pipe client fallback, got %T", createClientConnectionImpl())
	}
}
