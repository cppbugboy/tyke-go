package ipc

import (
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cppbugboy/tyke-go/common"
)

// collectStrings 是服务端回调线程写、测试主 goroutine 读的收集器。
type collectStrings struct {
	mu    sync.Mutex
	items []string
}

func (c *collectStrings) push(v string) {
	c.mu.Lock()
	c.items = append(c.items, v)
	c.mu.Unlock()
}

func (c *collectStrings) size() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}

func (c *collectStrings) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.items))
	copy(out, c.items)
	return out
}

// waitUntil 轮询等待谓词为真（避免固定 sleep 造成的偶发失败）。
func waitUntil(pred func() bool, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return pred()
}

// startTestServer 启动一个服务端并在测试结束时清理。
func startTestServer(t *testing.T, name string, cb ServerRecvDataCallback,
	configure func(*IPCServer)) *IPCServer {
	t.Helper()
	server := NewIPCServer()
	if configure != nil {
		configure(server)
	}
	result := server.Start(name, cb)
	if !result.HasValue() {
		t.Fatalf("server start failed: %s", result.Err)
	}
	t.Cleanup(server.Stop)
	return server
}

func uniqueName(t *testing.T) string {
	t.Helper()
	// 服务名只允许 [A-Za-z0-9_-]，因此不能用测试名里的斜杠。
	return fmt.Sprintf("tyke_go_test_%d_%d", os.Getpid(), time.Now().UnixNano()%1000000)
}

func TestServerOptions(t *testing.T) {
	// 常量层面：默认必须是 64KB）。
	if ServerReadChunkSize != 64*1024 {
		t.Fatalf("ServerReadChunkSize = %d, want %d", ServerReadChunkSize, 64*1024)
	}
	if DefaultMaxConnectionsPerServer != 1024 {
		t.Fatalf("DefaultMaxConnectionsPerServer = %d, want 1024", DefaultMaxConnectionsPerServer)
	}
	if DefaultMaxPendingPerClient != 4096 {
		t.Fatalf("DefaultMaxPendingPerClient = %d, want 4096", DefaultMaxPendingPerClient)
	}

	server := NewIPCServer()
	defaults := server.GetOptions()
	if defaults.ReadChunkSize != 64*1024 {
		t.Fatalf("default ReadChunkSize = %d, want 65536", defaults.ReadChunkSize)
	}
	custom := ServerOptions{
		CoreOptions: CoreOptions{
			MaxConnections:      7,
			MaxPendingPerClient: 32,
			ReadChunkSize:       1024,
		},
	}
	server.SetOptions(custom)
	applied := server.GetOptions()
	if applied.MaxConnections != 7 || applied.MaxPendingPerClient != 32 ||
		applied.ReadChunkSize != 1024 {
		t.Fatalf("SetOptions not applied: %+v", applied)
	}
}

func TestServerSmallReadChunkDeliversLargeMessage(t *testing.T) {
	got := &collectStrings{}
	name := uniqueName(t)
	startTestServer(t, name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		n := uint32(len(data))
		got.push(fmt.Sprintf("%d", n))
		return &n
	}, func(s *IPCServer) {
		s.SetOptions(ServerOptions{
			CoreOptions: CoreOptions{
				MaxConnections:      DefaultMaxConnectionsPerServer,
				MaxPendingPerClient: DefaultMaxPendingPerClient,
				ReadChunkSize:       1024, // 故意取极小值，逼出多次 read + 分片
			},
		})
	})

	conn := NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	defer conn.Close()

	// 200KB > protocol.FragmentChunkSize(64KB)，走分片路径。
	big := make([]byte, 200*1024)
	for i := range big {
		big[i] = 'x'
	}
	if r := conn.Write(big, 5000); !r.HasValue() {
		t.Fatalf("write failed: %s", r.Err)
	}
	if !waitUntil(func() bool { return got.size() >= 1 }, 8*time.Second) {
		t.Fatal("server did not receive the large message")
	}
	if items := got.snapshot(); items[0] != fmt.Sprintf("%d", len(big)) {
		t.Fatalf("received size = %s, want %d", items[0], len(big))
	}
}

func TestServerMessagesFromOneConnectionAreOrdered(t *testing.T) {
	const count = 100
	got := &collectStrings{}
	name := uniqueName(t)
	startTestServer(t, name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		n := uint32(len(data))
		got.push(string(data))
		return &n
	}, nil)

	conn := NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	defer conn.Close()

	for i := 0; i < count; i++ {
		if r := conn.Write([]byte(fmt.Sprintf("m%d", i)), 5000); !r.HasValue() {
			t.Fatalf("write %d failed: %s", i, r.Err)
		}
	}
	if !waitUntil(func() bool { return got.size() >= count }, 10*time.Second) {
		t.Fatalf("only %d/%d messages received", got.size(), count)
	}
	items := got.snapshot()
	for i := 0; i < count; i++ {
		want := fmt.Sprintf("m%d", i)
		if items[i] != want {
			t.Fatalf("order violated at %d: got %q, want %q", i, items[i], want)
		}
	}
}

func TestServerConnectedCallbackFiresBeforeFirstByte(t *testing.T) {
	var connectedCount atomic.Int64
	var dataCount atomic.Int64
	name := uniqueName(t)
	server := startTestServer(t, name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		dataCount.Add(1)
		n := uint32(len(data))
		return &n
	}, func(s *IPCServer) {
		s.SetConnectedCallback(func(_ ClientId) { connectedCount.Add(1) })
	})
	_ = server

	conn := NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	defer conn.Close()

	if !waitUntil(func() bool { return connectedCount.Load() >= 1 }, 3*time.Second) {
		t.Fatal("connected callback did not fire")
	}
	if connectedCount.Load() != 1 {
		t.Fatalf("connected callback fired %d times, want 1", connectedCount.Load())
	}
	// 客户端一个字节都还没写，不该有数据回调。
	if dataCount.Load() != 0 {
		t.Fatalf("data callback fired %d times before any byte was sent", dataCount.Load())
	}
}

func TestServerPeerCredentials(t *testing.T) {
	type credResult struct {
		fired bool
		creds PeerCredentials
	}
	var mu sync.Mutex
	var captured credResult

	name := uniqueName(t)
	startTestServer(t, name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		n := uint32(len(data))
		return &n
	}, func(s *IPCServer) {
		s.SetCredentialsCallback(func(_ ClientId, creds PeerCredentials) {
			mu.Lock()
			captured = credResult{fired: true, creds: creds}
			mu.Unlock()
		})
	})

	conn := NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	defer conn.Close()

	if !waitUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return captured.fired
	}, 3*time.Second) {
		t.Fatal("credentials callback did not fire")
	}
	mu.Lock()
	creds := captured.creds
	mu.Unlock()
	if !creds.Valid {
		t.Fatal("peer credentials reported invalid")
	}
	// 客户端与测试同进程，对端 pid 必须等于自己的 pid。
	if creds.Pid != uint32(os.Getpid()) {
		t.Fatalf("peer pid = %d, want %d", creds.Pid, os.Getpid())
	}
}

func TestServerDisconnectedCallback(t *testing.T) {
	var disconnectedCount atomic.Int64
	var connectedCount atomic.Int64
	name := uniqueName(t)
	startTestServer(t, name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		n := uint32(len(data))
		return &n
	}, func(s *IPCServer) {
		s.SetConnectedCallback(func(_ ClientId) { connectedCount.Add(1) })
		s.SetDisconnectedCallback(func(_ ClientId) { disconnectedCount.Add(1) })
	})

	for round := 1; round <= 2; round++ {
		conn := NewIPCConnection()
		if r := conn.Connect(name, 3000); !r.HasValue() {
			t.Fatalf("connect %d failed: %s", round, r.Err)
		}
		// Connect 在客户端侧完成握手即返回，服务端 acceptLoop 可能还没把连接
		// 登记进 clients 表。若此时就 Close，断开事件会发生在登记之前，回调
		// 自然不触发——那是**测试自身的时序**，不是被测代码的问题。
		// 因此先等"连接已建立"回调，再关闭。
		if !waitUntil(func() bool { return connectedCount.Load() >= int64(round) }, 3*time.Second) {
			conn.Close()
			t.Fatalf("connected callback did not fire for round %d (count=%d)", round, connectedCount.Load())
		}
		conn.Close()
		if !waitUntil(func() bool { return disconnectedCount.Load() >= int64(round) }, 3*time.Second) {
			t.Fatalf("disconnected callback did not fire for round %d (count=%d)",
				round, disconnectedCount.Load())
		}
	}
}

// Stop() 也必须为存量连接触发一次断开回调（与 C++ 语义对齐）。
func TestServerStopFiresDisconnectedForRemainingClients(t *testing.T) {
	var disconnectedCount atomic.Int64
	var connectedCount atomic.Int64
	name := uniqueName(t)
	server := NewIPCServer()
	server.SetDisconnectedCallback(func(_ ClientId) { disconnectedCount.Add(1) })
	server.SetConnectedCallback(func(_ ClientId) { connectedCount.Add(1) })
	if r := server.Start(name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		n := uint32(len(data))
		return &n
	}); !r.HasValue() {
		t.Fatalf("server start failed: %s", r.Err)
	}

	conn := NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		server.Stop()
		t.Fatalf("connect failed: %s", r.Err)
	}
	// Connect 在客户端侧完成握手即返回，服务端 acceptLoop 可能还没把连接登记进
	// clients 表；必须等 connected 回调（才代表服务端已持有该连接）再 Stop，
	// 否则 Stop 看不到任何存量连接，用例会因测试自身的时序而假失败。
	if !waitUntil(func() bool { return connectedCount.Load() >= 1 }, 3*time.Second) {
		server.Stop()
		t.Fatal("server did not register the client connection")
	}
	// 不主动 Close，直接 Stop 服务端。
	server.Stop()
	if !waitUntil(func() bool { return disconnectedCount.Load() >= 1 }, 3*time.Second) {
		t.Fatal("Stop did not fire disconnected callback for the remaining client")
	}
	conn.Close()
}

func TestServerMaxConnectionsIsEnforced(t *testing.T) {
	var connectedCount atomic.Int64
	name := uniqueName(t)
	startTestServer(t, name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		n := uint32(len(data))
		return &n
	}, func(s *IPCServer) {
		s.SetOptions(ServerOptions{
			CoreOptions: CoreOptions{
				MaxConnections:      1,
				MaxPendingPerClient: DefaultMaxPendingPerClient,
				ReadChunkSize:       ServerReadChunkSize,
			},
		})
		s.SetConnectedCallback(func(_ ClientId) { connectedCount.Add(1) })
	})

	first := NewIPCConnection()
	if r := first.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("first connect failed: %s", r.Err)
	}
	defer first.Close()
	if !waitUntil(func() bool { return connectedCount.Load() >= 1 }, 3*time.Second) {
		t.Fatal("first connection was not accepted")
	}

	// 第二条必须被拒（无论 Connect 是否暂时成功，都不该有 connected 回调）。
	second := NewIPCConnection()
	_ = second.Connect(name, 1000)
	defer second.Close()
	time.Sleep(300 * time.Millisecond)
	if connectedCount.Load() != 1 {
		t.Fatalf("connected count = %d, want 1 (connection limit not enforced)",
			connectedCount.Load())
	}
}

func TestValidateServerName(t *testing.T) {
	if err, detail := common.ValidateServerName(""); err != common.ServerNameEmpty || detail == "" {
		t.Fatalf("empty name: err=%v detail=%q", err, detail)
	}
	if err, detail := common.ValidateServerName("spike-bus_1"); err != common.ServerNameOK || detail != "" {
		t.Fatalf("valid name rejected: err=%v detail=%q", err, detail)
	}
	err, detail := common.ValidateServerName("org.example.Calc")
	if err != common.ServerNameInvalidChar {
		t.Fatalf("dot should be rejected, got err=%v", err)
	}
	if detail == "" {
		t.Fatal("invalid char must come with a readable detail")
	}
	tooLong := make([]byte, common.MaxServerNameLen+1)
	for i := range tooLong {
		tooLong[i] = 'a'
	}
	if err, _ := common.ValidateServerName(string(tooLong)); err != common.ServerNameTooLong {
		t.Fatalf("too-long name: err=%v", err)
	}
	if err, _ := common.ValidateServerName("spike_bus"); err != common.ServerNameOK {
		t.Fatal("spike_bus should be valid")
	}
	if err, _ := common.ValidateServerName("spike.bus"); err == common.ServerNameOK {
		t.Fatal("spike.bus should be invalid")
	}
}

// 服务端 Start 必须带着具体原因拒绝非法名字（而不是等 bind 报系统错误）。
func TestServerRejectsInvalidName(t *testing.T) {
	server := NewIPCServer()
	result := server.Start("bad.name", func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		n := uint32(len(data))
		return &n
	})
	if result.HasValue() {
		server.Stop()
		t.Fatal("server accepted an invalid name containing a dot")
	}
	if len(result.Err) == 0 {
		t.Fatal("error message should explain why the name is invalid")
	}
	t.Logf("expected rejection: %s", result.Err)
}

// nil = 数据不完整，保留字节与下一次拼接（与 C++ 侧语义一致）。
func TestServerCallbackNilMeansIncomplete(t *testing.T) {
	got := &collectStrings{}
	var calls atomic.Int64
	name := uniqueName(t)
	startTestServer(t, name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		nth := calls.Add(1)
		if nth == 1 {
			return nil // 数据不完整
		}
		n := uint32(len(data))
		got.push(string(data))
		return &n
	}, nil)

	conn := NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	defer conn.Close()

	if r := conn.Write([]byte("AB"), 3000); !r.HasValue() {
		t.Fatalf("write AB failed: %s", r.Err)
	}
	if !waitUntil(func() bool { return calls.Load() >= 1 }, 3*time.Second) {
		t.Fatal("first callback did not run")
	}
	if r := conn.Write([]byte("CD"), 3000); !r.HasValue() {
		t.Fatalf("write CD failed: %s", r.Err)
	}
	if !waitUntil(func() bool { return got.size() >= 1 }, 3*time.Second) {
		t.Fatal("second callback did not deliver the merged message")
	}
	if items := got.snapshot(); items[0] != "ABCD" {
		t.Fatalf("delivered %q, want %q", items[0], "ABCD")
	}
}

// TestServerOptions_EmbeddedSplits 验证 ServerOptions 由 CoreOptions（可移植子集）
// 与 PlatformOptions（Go 专属）两部分组成，且两者都能被正确读取/写回。
//
// 拆分的目的：跨语言迁移配置时只搬 CoreOptions；PlatformOptions 里的字段
// （ListenBacklog）在 C++ 没有等价实现，
// 不能假设它们可移植。
func TestServerOptions_EmbeddedSplits(t *testing.T) {
	opts := DefaultServerOptions()

	// CoreOptions 是可移植子集。
	core := CoreOptions{
		MaxConnections:                opts.MaxConnections,
		MaxPendingPerClient:           opts.MaxPendingPerClient,
		MaxPendingBytesPerClient:      opts.MaxPendingBytesPerClient,
		MaxPendingWriteBytesPerClient: opts.MaxPendingWriteBytesPerClient,
		ReadChunkSize:                 opts.ReadChunkSize,
	}
	if opts.CoreOptions != core {
		t.Fatalf("CoreOptions = %+v, want %+v", opts.CoreOptions, core)
	}

	// PlatformOptions 是 Go 专属项。
	platform := PlatformOptions{
		ListenBacklog: opts.ListenBacklog,
	}
	if opts.PlatformOptions != platform {
		t.Fatalf("PlatformOptions = %+v, want %+v", opts.PlatformOptions, platform)
	}

	// 内嵌字段可以直接访问（保持既有写法可用）。
	if opts.MaxConnections != DefaultMaxConnectionsPerServer {
		t.Fatalf("promoted field MaxConnections = %d", opts.MaxConnections)
	}

	// 只接收 CoreOptions 的代码可以拿到可移植子集。
	applyCore := func(c CoreOptions) CoreOptions { return c }
	if got := applyCore(opts.CoreOptions); got.ReadChunkSize != ServerReadChunkSize {
		t.Fatalf("CoreOptions 传给只关心可移植子集的函数后 ReadChunkSize = %d", got.ReadChunkSize)
	}
}
