package core

import (
	"fmt"
	"testing"
	"time"

	"github.com/cppbugboy/tyke-go/ipc"
)

// TestFrameworkLivenessAndReadiness 验证 IsRunning（liveness）与
// IsReady（readiness）在生命周期各阶段的表现。
func TestFrameworkLivenessAndReadiness(t *testing.T) {
	framework := &Framework{}

	if framework.IsRunning() || framework.IsReady() {
		t.Fatal("a fresh framework must be neither running nor ready")
	}

	// 只占用运行标志，模拟"框架已启动"；没有服务端时不得报告就绪。
	framework.running.Store(true)
	if !framework.IsRunning() {
		t.Fatal("IsRunning should follow the running flag")
	}
	if framework.IsReady() {
		t.Fatal("IsReady must be false without a listening server")
	}
	framework.running.Store(false)

	// shutdown 标志置真（已关闭）时，running 残留也不应算存活。
	framework.running.Store(true)
	framework.shutdown.Store(true)
	if framework.IsRunning() {
		t.Fatal("IsRunning must be false once shutdown has been set")
	}
	framework.shutdown.Store(false)
	framework.running.Store(false)
}

// TestFrameworkReadyRequiresListeningServer 验证 readiness 依赖服务端真实监听。
//
// 这里用一个**独立**的 IPCServer 直接 Start，不经过 Framework.Start：
// 既能覆盖"框架标志 + 服务端监听"的组合逻辑，又不会碰全局协程池/时间轮，
// 避免与同包其它用例互相影响。
func TestFrameworkReadyRequiresListeningServer(t *testing.T) {
	framework := &Framework{}
	framework.running.Store(true)

	// 没有 ipcServer：未就绪。
	if framework.IsReady() {
		t.Fatal("IsReady must be false when ipcServer is nil")
	}

	// 挂一个未 Start 的真实服务端：仍未就绪。
	server := ipc.NewIPCServer()
	framework.ipcServer = server
	if framework.IsReady() {
		t.Fatal("IsReady must be false when the server has not been started")
	}

	// 服务端真正开始监听后，框架即报就绪。
	name := fmt.Sprintf("tyke_ready_%d", time.Now().UnixNano())
	if r := server.Start(name, func(ipc.ClientId, []byte, ipc.ServerSendDataCallback) *uint32 {
		n := uint32(0)
		return &n
	}); !r.HasValue() {
		t.Skipf("environment cannot start a server: %s", r.Err)
	}
	defer server.Stop()

	if !framework.IsReady() {
		t.Fatal("IsReady must be true once the server is listening")
	}

	// 服务端停掉后立即变回未就绪。
	server.Stop()
	if framework.IsReady() {
		t.Fatal("IsReady must be false after the server stops")
	}
	framework.running.Store(false)
}
