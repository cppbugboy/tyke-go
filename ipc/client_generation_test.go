package ipc

import (
	"errors"

	"github.com/cppbugboy/tyke-go/component"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cppbugboy/tyke-go/common"
	"github.com/cppbugboy/tyke-go/protocol"
)

// scriptedConn 是受控 net.Conn，精确控制单次 Read 返回的 (n, err) 与 Write 结果。
type scriptedConn struct {
	mu      sync.Mutex
	readFn  func(p []byte) (int, error)
	writeFn func(p []byte) (int, error)
	closed  atomic.Bool
	closedC chan struct{}
}

func newScriptedConn() *scriptedConn { return &scriptedConn{closedC: make(chan struct{})} }

func (c *scriptedConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	fn := c.readFn
	c.mu.Unlock()
	if fn != nil {
		return fn(p)
	}
	<-c.closedC
	return 0, net.ErrClosed
}
func (c *scriptedConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	fn := c.writeFn
	c.mu.Unlock()
	if fn != nil {
		return fn(p)
	}
	return len(p), nil
}
func (c *scriptedConn) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		close(c.closedC)
	}
	return nil
}
func (c *scriptedConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c *scriptedConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (c *scriptedConn) SetDeadline(time.Time) error      { return nil }
func (c *scriptedConn) SetReadDeadline(time.Time) error  { return nil }
func (c *scriptedConn) SetWriteDeadline(time.Time) error { return nil }

// TestReadLoopConsumesDataBeforeTerminalError 验证同时返回 n>0 与终止错误时，
// 先交付有效字节中的完整帧，再报告 peer_closed（Go io.Reader 契约）。
func TestReadLoopConsumesDataBeforeTerminalError(t *testing.T) {
	frame := rawFrame(protocol.MsgData, []byte("last-bytes"))
	sc := newScriptedConn()
	var once sync.Once
	sc.readFn = func(p []byte) (int, error) {
		var res int
		var err error
		once.Do(func() {
			copy(p, frame)
			res = len(frame)
			err = io.EOF
		})
		if res > 0 {
			return res, err
		}
		return 0, io.EOF
	}
	base := &clientConnBase{}
	base.activateConn(sc)

	var got []string
	r := base.ReadLoop(func(data []byte) bool {
		got = append(got, string(data))
		return false
	}, 1000)
	if len(got) != 1 || got[0] != "last-bytes" {
		t.Fatalf("delivered %v, want [last-bytes]", got)
	}
	if r.Status() != ReadLoopPeerClosed {
		t.Fatalf("status = %v, want peer_closed (err=%s)", r.Status(), r.Err)
	}
}

// TestReadLoopCallbackStopWinsOverTrailingEOF 验证 n>0+EOF 时若回调要求停止，
// 结果为 stopped_by_callback（已交付数据属于成功）。
func TestReadLoopCallbackStopWinsOverTrailingEOF(t *testing.T) {
	frame := rawFrame(protocol.MsgData, []byte("last"))
	sc := newScriptedConn()
	first := true
	sc.readFn = func(p []byte) (int, error) {
		if first {
			first = false
			copy(p, frame)
			return len(frame), io.EOF
		}
		return 0, io.EOF
	}
	base := &clientConnBase{}
	base.activateConn(sc)
	r := base.ReadLoop(func([]byte) bool { return true }, 1000)
	if r.Status() != ReadLoopStoppedByCallback {
		t.Fatalf("status = %v, want stopped_by_callback (err=%s)", r.Status(), r.Err)
	}
}

// TestWritePartialTimeoutClosesGeneration 验证写超时且只写出部分字节时，
// 显式关闭该代并报告 WriteFailed；后续写返回 NotConnected，不产生跨代状态。
func TestWritePartialTimeoutClosesGeneration(t *testing.T) {
	sc := newScriptedConn()
	sc.writeFn = func(p []byte) (int, error) {
		if len(p) > 1 {
			return len(p) / 2, errors.New("write timeout")
		}
		return 0, errors.New("write timeout")
	}
	base := &clientConnBase{}
	base.activateConn(sc)
	res := base.Write([]byte("hello"), 10)
	if res.HasValue() {
		t.Fatal("Write should fail")
	}
	if res.Code != common.TransportErrorWriteFailed {
		t.Fatalf("code = %v, want WriteFailed", res.Code)
	}
	if !sc.closed.Load() {
		t.Fatal("physical connection must be closed after partial write failure")
	}
	if base.IsValid() {
		t.Fatal("generation must be detached after uncontinuable stream state")
	}
	again := base.Write([]byte("again"), 10)
	if again.HasValue() || again.Code != common.TransportErrorNotConnected {
		t.Fatalf("second write = ok:%v code:%v, want NotConnected", again.HasValue(), again.Code)
	}
}

// TestWriteShortWriteWithoutErrorClosesGeneration 验证无错误短写（违反
// net.Conn 契约，无法取得进展）同样关闭该代并报告 WriteFailed。
func TestWriteShortWriteWithoutErrorClosesGeneration(t *testing.T) {
	sc := newScriptedConn()
	calls := 0
	sc.writeFn = func(p []byte) (int, error) {
		calls++
		if calls == 1 && len(p) > 1 {
			return len(p) / 2, nil
		}
		return 0, nil
	}
	base := &clientConnBase{}
	base.activateConn(sc)
	res := base.Write([]byte("hello"), 10)
	if res.HasValue() || res.Code != common.TransportErrorWriteFailed {
		t.Fatalf("Write = ok:%v code:%v, want WriteFailed", res.HasValue(), res.Code)
	}
	if !sc.closed.Load() || base.IsValid() {
		t.Fatal("short write without progress must close and detach the generation")
	}
}

// TestWriteLoopsOnShortWriteWithProgress 验证有进展的短写在同一截止时间内续写成功。
func TestWriteLoopsOnShortWriteWithProgress(t *testing.T) {
	sc := newScriptedConn()
	var written []byte
	sc.writeFn = func(p []byte) (int, error) {
		if len(p) > 3 {
			p = p[:3]
		}
		written = append(written, p...)
		return len(p), nil
	}
	base := &clientConnBase{}
	base.activateConn(sc)
	res := base.Write([]byte("hello-world"), 1000)
	if !res.HasValue() {
		t.Fatalf("Write failed: %s", res.Err)
	}
	want := protocol.BuildFrame(protocol.MsgData, []byte("hello-world"))
	if string(written) != string(want) {
		t.Fatalf("written bytes mismatch")
	}
}

// TestOldGenerationIOIsolatedFromNewGeneration 验证旧代读循环在 Connect
// 发布新代后才返回时，只修改旧代：不调用回调、不影响新代状态。
func TestOldGenerationIOIsolatedFromNewGeneration(t *testing.T) {
	oldFrame := rawFrame(protocol.MsgData, []byte("old-data"))
	newFrame := rawFrame(protocol.MsgData, []byte("new-data"))
	oldConn := newScriptedConn()
	release := make(chan struct{})
	// 先阻塞在 Read 上，发布新代后再返回数据。
	oldConn.mu.Lock()
	oldConn.readFn = func(p []byte) (int, error) {
		<-release
		copy(p, oldFrame)
		return len(oldFrame), nil
	}
	oldConn.mu.Unlock()

	base := &clientConnBase{}
	base.activateConn(oldConn)
	oldGen := base.state.current()

	var oldDelivered atomic.Int32
	oldDone := make(chan ReadLoopResult, 1)
	go func() {
		oldDone <- oldGen.readLoop(func([]byte) bool {
			oldDelivered.Add(1)
			return false
		}, 5000)
	}()
	time.Sleep(30 * time.Millisecond)

	newConn := newScriptedConn()
	var newOnce sync.Once
	newConn.mu.Lock()
	newConn.readFn = func(p []byte) (int, error) {
		var res int
		var err error
		newOnce.Do(func() {
			copy(p, newFrame)
			res = len(newFrame)
		})
		if res > 0 {
			return res, err
		}
		<-newConn.closedC
		return 0, net.ErrClosed
	}
	newConn.mu.Unlock()
	base.activateConn(newConn)
	close(release)

	select {
	case r := <-oldDone:
		if r.Status() != ReadLoopClosedByLocal && r.Status() != ReadLoopError {
			t.Fatalf("old readLoop status = %v, want closed/error", r.Status())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("old read loop did not return")
	}
	if oldDelivered.Load() != 0 {
		t.Fatalf("old generation delivered %d callbacks after replacement", oldDelivered.Load())
	}
	if !oldConn.closed.Load() {
		t.Fatal("old physical connection must be closed on activation")
	}
	if !base.IsValid() {
		t.Fatal("new generation must remain valid")
	}
	cur := base.state.current()
	if cur == oldGen {
		t.Fatal("current generation was not replaced")
	}
	if cur.rawBuf != nil || cur.plainBuf != nil || cur.frameState != nil {
		t.Fatal("old generation state leaked into new generation")
	}

	var got string
	r := base.ReadLoop(func(data []byte) bool {
		got = string(data)
		return true
	}, 2000)
	if r.Status() != ReadLoopStoppedByCallback || got != "new-data" {
		t.Fatalf("new generation readLoop status=%v got=%q, want stopped_by_callback/new-data", r.Status(), got)
	}
}

// TestConnectFailureKeepsOldGeneration 验证失败 Connect 不改变旧代状态。
// 通过真实传输连接到一个不存在的服务名，再检查旧连接仍有效。
func TestConnectFailureKeepsOldGeneration(t *testing.T) {
	name := uniqueName(t)
	startTestServer(t, name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		n := uint32(len(data))
		return &n
	}, nil)
	conn := NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	defer conn.Close()
	impl := conn.impl
	var stateBefore *clientGeneration
	if base, ok := impl.(interface{ currentGen() *clientGeneration }); ok {
		stateBefore = base.currentGen()
	}
	_ = stateBefore
	// 用不存在的服务名重连：必须失败且旧连接仍可用。
	bad := conn.Connect(uniqueName(t)+"_missing", 100)
	if bad.HasValue() {
		t.Fatal("connect to missing server should fail")
	}
	if bad.Code != common.TransportErrorConnectFailed {
		t.Fatalf("code = %v, want ConnectFailed", bad.Code)
	}
	if !conn.IsValid() {
		t.Fatal("failed Connect must keep old generation valid")
	}
	if r := conn.Write([]byte("still-works"), 2000); !r.HasValue() {
		t.Fatalf("old connection write after failed connect failed: %s", r.Err)
	}
}

// TestIPCEndToEnd_ReconnectDuringReadLoop 验证真实 IPC 上读循环运行期间重连：
// 旧代读循环返回 closed_by_local，新代可正常读写，分片状态不串代。
func TestIPCEndToEnd_ReconnectDuringReadLoop(t *testing.T) {
	name := uniqueName(t)
	startTestServer(t, name, func(_ ClientId, data []byte, send ServerSendDataCallback) *uint32 {
		n := uint32(len(data))
		return &n
	}, nil)

	conn := NewIPCConnection()
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	oldDone := make(chan ReadLoopResult, 1)
	go func() {
		oldDone <- conn.impl.ReadLoop(func([]byte) bool { return false }, 5000)
	}()
	time.Sleep(50 * time.Millisecond)

	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("reconnect failed: %s", r.Err)
	}
	select {
	case r := <-oldDone:
		if r.Status() != ReadLoopClosedByLocal {
			t.Fatalf("old generation readLoop = %v, want closed_by_local (err=%s)", r.Status(), r.Err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("old generation read loop was not interrupted by reconnect")
	}
	if r := conn.Write([]byte("after-reconnect"), 2000); !r.HasValue() {
		t.Fatalf("write after reconnect failed: %s", r.Err)
	}
	conn.Close()
}

// TestHandleClientConsumesDataBeforeEOF 验证服务端 Read 同时返回字节与 EOF 时
// 仍派发最后一条完整消息（真实 net.Pipe 受控传输）。
func TestHandleClientConsumesDataBeforeEOF(t *testing.T) {
	tp := component.GetCoroutinePoolInstance()
	if !tp.IsRunning() {
		tp.Init(2)
	}
	st := newServerState()
	st.initBase()
	var got atomic.Value
	st.setCallback(func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		got.Store(string(data))
		n := uint32(len(data))
		return &n
	})
	client, server := net.Pipe()
	cid, ctx, ok := st.registerClient(server, func(net.Conn) PeerCredentials { return PeerCredentials{} })
	if !ok {
		t.Fatal("registerClient failed")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		st.handleClient(cid, ctx, func() bool { return true })
	}()
	frame := rawFrame(protocol.MsgData, []byte("final"))
	if _, err := client.Write(frame); err != nil {
		t.Fatalf("pipe write: %v", err)
	}
	_ = client.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("handleClient did not exit after EOF")
	}
	if !waitUntil(func() bool {
		v := got.Load()
		return v != nil && v.(string) == "final"
	}, 3*time.Second) {
		t.Fatalf("server callback got %v, want final", got.Load())
	}
}

// TestClientErrorCodesPreservedThroughWrappers 验证封装层保留底层错误分类。
func TestClientErrorCodesPreservedThroughWrappers(t *testing.T) {
	conn := NewIPCConnection()
	// 未连接时写：NotConnected 不得被改写为 WriteFailed。
	r := conn.Write([]byte("x"), 100)
	if r.HasValue() || r.Code != common.TransportErrorNotConnected {
		t.Fatalf("Write not connected = ok:%v code:%v, want NotConnected", r.HasValue(), r.Code)
	}
	r = conn.WriteFrame([]byte{0, 0, 0, 1, 3}, 100)
	if r.HasValue() || r.Code != common.TransportErrorNotConnected {
		t.Fatalf("WriteFrame not connected = ok:%v code:%v, want NotConnected", r.HasValue(), r.Code)
	}
	// 超过逻辑消息上限：MessageTooLarge 不得被改写为 WriteFailed。
	name := uniqueName(t)
	startTestServer(t, name, func(_ ClientId, data []byte, _ ServerSendDataCallback) *uint32 {
		n := uint32(len(data))
		return &n
	}, nil)
	if r := conn.Connect(name, 3000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}
	defer conn.Close()
	r = conn.Write(make([]byte, common.MaxMessageLen+1), 100)
	if r.HasValue() || r.Code != common.TransportErrorMessageTooLarge {
		t.Fatalf("Write too large = ok:%v code:%v, want MessageTooLarge", r.HasValue(), r.Code)
	}
	// 空批量/超限批量：不得被误报为 PoolExhausted。
	r = IPCClientSendBatch("no_such_server", nil, 100)
	if r.HasValue() || r.Code != common.TransportErrorInvalidArgument {
		t.Fatalf("SendBatch empty = ok:%v code:%v, want InvalidArgument", r.HasValue(), r.Code)
	}
	tooMany := make([][]byte, common.MaxBatchCount+1)
	for i := range tooMany {
		tooMany[i] = []byte{1}
	}
	r = IPCClientSendBatch("no_such_server", tooMany, 100)
	if r.HasValue() || r.Code != common.TransportErrorInvalidArgument {
		t.Fatalf("SendBatch too many = ok:%v code:%v, want InvalidArgument", r.HasValue(), r.Code)
	}
}

// 占位避免未使用导入。
var _ = sync.Mutex{}
