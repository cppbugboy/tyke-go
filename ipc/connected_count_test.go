package ipc

import (
	"testing"
	"time"

	"github.com/cppbugboy/tyke-go/common"
)

// TestConnectedClientCount_TracksConnections 验证 ConnectedClientCount 与
// C++ 侧 `GetConnectedClientCount()` 同口径：连接建立后为 1，断开后回到 0。
func TestConnectedClientCount_TracksConnections(t *testing.T) {
	name := uniqueName(t)
	server := startTestServer(t, name, func(ClientId, []byte, ServerSendDataCallback) *uint32 {
		n := uint32(0)
		return &n
	}, nil)

	if got := server.ConnectedClientCount(); got != 0 {
		t.Fatalf("ConnectedClientCount before connect = %d, want 0", got)
	}

	conn := createClientConnectionImpl()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("client connect failed: %s", r.Err)
	}

	if !waitUntil(func() bool { return server.ConnectedClientCount() == 1 }, 5*time.Second) {
		t.Fatalf("ConnectedClientCount did not reach 1 (got %d)", server.ConnectedClientCount())
	}

	conn.Close()
	if !waitUntil(func() bool { return server.ConnectedClientCount() == 0 }, 5*time.Second) {
		t.Fatalf("ConnectedClientCount did not return to 0 after close (got %d)", server.ConnectedClientCount())
	}
}

// TestConnectedClientCount_ZeroAfterStop 验证 Stop 之后计数归零。
func TestConnectedClientCount_ZeroAfterStop(t *testing.T) {
	name := uniqueName(t)
	server := NewIPCServer()
	if r := server.Start(name, func(ClientId, []byte, ServerSendDataCallback) *uint32 {
		n := uint32(0)
		return &n
	}); !r.HasValue() {
		t.Fatalf("server start failed: %s", r.Err)
	}

	conn := createClientConnectionImpl()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		server.Stop()
		t.Fatalf("client connect failed: %s", r.Err)
	}
	if !waitUntil(func() bool { return server.ConnectedClientCount() == 1 }, 5*time.Second) {
		server.Stop()
		t.Fatalf("ConnectedClientCount did not reach 1")
	}

	server.Stop()
	conn.Close()
	if got := server.ConnectedClientCount(); got != 0 {
		t.Fatalf("ConnectedClientCount after Stop = %d, want 0", got)
	}
}

// TestConnectedClientCount_UnsupportedImplReturnsZero 验证"后端不支持该能力
// 时返回 0 而不是 panic"——这条路径保证第三方 Server 实现不会因此编译失败。
func TestConnectedClientCount_UnsupportedImplReturnsZero(t *testing.T) {
	server := &IPCServer{impl: minimalServer{}}
	if got := server.ConnectedClientCount(); got != 0 {
		t.Fatalf("ConnectedClientCount on unsupported impl = %d, want 0", got)
	}
}

// minimalServer 只实现 Server 接口的三个必备方法（不实现 ConnectedCounter）。
type minimalServer struct{}

func (minimalServer) Start(string, ServerRecvDataCallback) common.BoolResult {
	return common.OkBool(true)
}
func (minimalServer) Stop()                                           {}
func (minimalServer) SendToClient(ClientId, []byte) common.BoolResult { return common.OkBool(true) }

// TestGetGlobalIPCServer_IsProcessWideSingleton 验证进程级服务端是单例，
// 且 Framework 用的就是这个实例（"一个进程只有一个 IPC 服务端"）。
func TestGetGlobalIPCServer_IsProcessWideSingleton(t *testing.T) {
	a := GetGlobalIPCServer()
	b := GetGlobalIPCServer()
	if a == nil {
		t.Fatal("GetGlobalIPCServer returned nil")
	}
	if a != b {
		t.Fatal("GetGlobalIPCServer must return the same instance")
	}
	// 直接 new 出来的实例必须与全局实例不同——低层 API 仍允许独立实例。
	if a == NewIPCServer() {
		t.Fatal("NewIPCServer must not return the global singleton")
	}
}
