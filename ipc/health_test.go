package ipc

import (
	"testing"
	"time"
)

// TestIsListening_FollowsLifecycle 验证 IsListening 随 Start/Stop 变化。
func TestIsListening_FollowsLifecycle(t *testing.T) {
	name := uniqueName(t)

	server := NewIPCServer()
	// 未启动：不该报告在监听。
	if server.IsListening() {
		t.Fatal("IsListening must be false before Start")
	}

	if r := server.Start(name, func(ClientId, []byte, ServerSendDataCallback) *uint32 {
		n := uint32(0)
		return &n
	}); !r.HasValue() {
		t.Fatalf("server start failed: %s", r.Err)
	}
	if !server.IsListening() {
		t.Fatal("IsListening must be true after Start")
	}

	// Stop 之后立即变 false，不需要等任何轮询。
	server.Stop()
	if server.IsListening() {
		t.Fatal("IsListening must be false after Stop")
	}

	// 允许重新 Start（健康检查不能把生命周期锁死）。
	if r := server.Start(name, func(ClientId, []byte, ServerSendDataCallback) *uint32 {
		n := uint32(0)
		return &n
	}); !r.HasValue() {
		t.Fatalf("server restart failed: %s", r.Err)
	}
	if !server.IsListening() {
		t.Fatal("IsListening must be true after restart")
	}
	server.Stop()
	if server.IsListening() {
		t.Fatal("IsListening must be false after final Stop")
	}
}

// TestIsListening_FalseAfterFailedStart 验证 Start 失败后不会留下"在监听"的假象。
func TestIsListening_FalseAfterFailedStart(t *testing.T) {
	server := NewIPCServer()
	if r := server.Start("bad name!", func(ClientId, []byte, ServerSendDataCallback) *uint32 {
		n := uint32(0)
		return &n
	}); r.HasValue() {
		t.Fatal("Start with an invalid name must fail")
	}
	if server.IsListening() {
		t.Fatal("IsListening must be false after a failed Start")
	}
}

// TestIsListening_UnsupportedImplReturnsFalse 验证后端不支持该能力时返回 false。
func TestIsListening_UnsupportedImplReturnsFalse(t *testing.T) {
	server := &IPCServer{impl: minimalServer{}}
	if server.IsListening() {
		t.Fatal("IsListening on an unsupported impl must be false")
	}
}

// TestIsListening_TrueWhileServing 验证监听期间（有真实连接）仍为 true。
func TestIsListening_TrueWhileServing(t *testing.T) {
	name := uniqueName(t)
	server := startTestServer(t, name, func(ClientId, []byte, ServerSendDataCallback) *uint32 {
		n := uint32(0)
		return &n
	}, nil)
	if !server.IsListening() {
		t.Fatal("IsListening must be true while serving")
	}

	conn := createClientConnectionImpl()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	if !waitUntil(func() bool { return server.ConnectedClientCount() == 1 }, 5*time.Second) {
		t.Fatal("connection was not registered")
	}
	// 有活跃连接时也必须报告在监听。
	if !server.IsListening() {
		t.Fatal("IsListening must stay true with active connections")
	}
	conn.Close()
}
