package core

import (
	"sync"
	"testing"

	"github.com/cppbugboy/tyke-go/common"
	"github.com/cppbugboy/tyke-go/ipc"
)

// fakeTransceiver 记录 core 发起的每一次发送，不做任何真实 I/O。
type fakeTransceiver struct {
	mu        sync.Mutex
	sendCalls int
	asyncCall int

	lastServer   string
	lastRequest  []byte
	lastTimeout  uint32
	lastCallback ipc.ClientRecvDataCallback

	// sendResult 控制 Send 的返回值；nil 表示成功。
	sendResult *common.BoolResult
	// asyncResult 控制 SendAsync 的完整返回值（含分类码）；nil 时回退到 asyncErr。
	asyncResult *common.BoolResult
	asyncErr    string
}

func (f *fakeTransceiver) Send(serverName string, request []byte, callback ipc.ClientRecvDataCallback, timeoutMs uint32) common.BoolResult {
	f.mu.Lock()
	f.sendCalls++
	f.lastServer = serverName
	f.lastRequest = request
	f.lastTimeout = timeoutMs
	f.lastCallback = callback
	f.mu.Unlock()
	if f.sendResult != nil {
		return *f.sendResult
	}
	return common.OkBool(true)
}

func (f *fakeTransceiver) SendAsync(serverName string, request []byte, timeoutMs uint32) common.BoolResult {
	f.mu.Lock()
	f.asyncCall++
	f.lastServer = serverName
	f.lastRequest = request
	f.lastTimeout = timeoutMs
	f.mu.Unlock()
	if f.asyncResult != nil {
		return *f.asyncResult
	}
	if f.asyncErr != "" {
		return common.ErrBool(f.asyncErr)
	}
	return common.OkBool(true)
}

func (f *fakeTransceiver) calls() (send, async int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sendCalls, f.asyncCall
}

// withFakeTransceiver 安装替身并在测试结束时恢复默认实现。
func withFakeTransceiver(t *testing.T) *fakeTransceiver {
	t.Helper()
	fake := &fakeTransceiver{}
	old := SetTransceiver(fake)
	t.Cleanup(func() { SetTransceiver(old) })
	return fake
}

// TestTransceiver_RequestSendUsesInjectedTransceiver 验证同步 Send 走注入点，
// 且不会尝试真实 IPC（服务名不存在也不会报错）。
func TestTransceiver_RequestSendUsesInjectedTransceiver(t *testing.T) {
	fake := withFakeTransceiver(t)

	request := NewRequest().SetRoute("/transceiver/sync").SetModule("m")
	var response Response
	result := request.Send("no-such-server-transceiver-test", &response, 100)
	if !result.HasValue() {
		t.Fatalf("Send should succeed with fake transceiver, got %s", result.Err)
	}

	sendCalls, asyncCalls := fake.calls()
	if sendCalls != 1 || asyncCalls != 0 {
		t.Fatalf("calls send=%d async=%d, want send=1 async=0", sendCalls, asyncCalls)
	}
	if fake.lastServer != "no-such-server-transceiver-test" {
		t.Fatalf("server = %q", fake.lastServer)
	}
	if fake.lastTimeout != 100 {
		t.Fatalf("timeout = %d, want 100", fake.lastTimeout)
	}
	if len(fake.lastRequest) < common.ProtocolHeaderSize {
		t.Fatalf("encoded request too short: %d bytes", len(fake.lastRequest))
	}
	if fake.lastCallback == nil {
		t.Fatal("sync send must pass a response callback")
	}
}

// TestTransceiver_RequestSendAsyncUsesInjectedTransceiver 验证即发即弃走注入点。
func TestTransceiver_RequestSendAsyncUsesInjectedTransceiver(t *testing.T) {
	fake := withFakeTransceiver(t)

	request := NewRequest().SetRoute("/transceiver/async").SetModule("m")
	if result := request.SendAsync("no-such-server-transceiver-test", 50); !result.HasValue() {
		t.Fatalf("SendAsync should succeed with fake transceiver, got %s", result.Err)
	}

	sendCalls, asyncCalls := fake.calls()
	if sendCalls != 0 || asyncCalls != 1 {
		t.Fatalf("calls send=%d async=%d, want send=0 async=1", sendCalls, asyncCalls)
	}
	if fake.lastTimeout != 50 {
		t.Fatalf("timeout = %d, want 50", fake.lastTimeout)
	}
}

// TestTransceiver_ResponseSendAsyncUsesInjectedTransceiver 验证异步响应
// （服务端侧）同样走注入点。
func TestTransceiver_ResponseSendAsyncUsesInjectedTransceiver(t *testing.T) {
	fake := withFakeTransceiver(t)

	response := NewResponse().
		SetAsyncUUID("listener-uuid").
		SetRoute("/transceiver/response").
		SetResult(common.StatusSuccess, "ok")
	if result := response.SendAsync(); !result.HasValue() {
		t.Fatalf("Response.SendAsync should succeed with fake transceiver, got %s", result.Err)
	}

	_, asyncCalls := fake.calls()
	if asyncCalls != 1 {
		t.Fatalf("async calls = %d, want 1", asyncCalls)
	}
	if fake.lastServer != "listener-uuid" {
		t.Fatalf("server = %q, want listener-uuid", fake.lastServer)
	}
}

// TestTransceiver_FailureIsPropagated 验证注入的失败会沿 core 的返回值上抛，
// 而不是被吞掉。
func TestTransceiver_FailureIsPropagated(t *testing.T) {
	fake := withFakeTransceiver(t)
	fake.asyncErr = "injected failure"

	request := NewRequest().SetRoute("/transceiver/fail")
	result := request.SendAsync("any", 10)
	if result.HasValue() {
		t.Fatal("SendAsync must report the injected failure")
	}
	if result.Err == "" {
		t.Fatal("error message must be non-empty")
	}
}

// TestTransceiver_ResetRestoresDefault 验证 Reset 之后恢复默认实现。
func TestTransceiver_ResetRestoresDefault(t *testing.T) {
	fake := &fakeTransceiver{}
	SetTransceiver(fake)
	defer ResetTransceiver()

	ResetTransceiver()
	if _, ok := GetTransceiver().(DefaultTransceiver); !ok {
		t.Fatalf("after Reset, transceiver = %T, want DefaultTransceiver", GetTransceiver())
	}

	// nil 等价于 Reset。
	SetTransceiver(fake)
	SetTransceiver(nil)
	if _, ok := GetTransceiver().(DefaultTransceiver); !ok {
		t.Fatalf("after SetTransceiver(nil), transceiver = %T, want DefaultTransceiver", GetTransceiver())
	}
}
