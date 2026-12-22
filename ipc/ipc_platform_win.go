//go:build windows

// Package ipc Windows 平台实现（命名管道 via go-winio）。
//
// 客户端读循环见 ipc_client_common.go；服务端的连接管理、帧处理、背压、
// 写队列见 ipc_platform_common.go 的 serverState。本文件只保留命名管道特有的
// listener / accept 循环 / Stop。

package ipc

import (
	"fmt"
	"github.com/cppbugboy/tyke-go/protocol"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio"

	"github.com/cppbugboy/tyke-go/common"
)

type clientConnectionImplWin struct {
	mu sync.Mutex
	// writeMu 串行化整条消息的写出与 mu 分开：mu 只保护 conn 指针，
	// 持它做 I/O 会让 Close() 被阻塞到写完成。
	writeMu sync.Mutex
	conn    net.Conn
	// 读循环状态（半帧缓冲、分片重组进度、并发读守卫）见 ipc_client_common.go。
	state clientConnState
}

func newClientConnectionImplWin() ClientConnection {
	return &clientConnectionImplWin{}
}

// Connect 在 timeoutMs 内反复尝试连接命名管道；成功后可重复调用（会先关闭旧连接）。
func (c *clientConnectionImplWin) Connect(serverName string, timeoutMs uint32) common.BoolResult {
	common.LogInfo("IPC client connecting", "server_name", serverName)
	pipePath := `\\.\pipe\` + serverName
	timeout := time.Duration(timeoutMs) * time.Millisecond
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := winio.DialPipe(pipePath, nil)
		if err == nil {
			c.mu.Lock()
			// 先关旧连接再覆盖，避免重复 Connect 泄漏句柄。
			if c.conn != nil {
				_ = c.conn.Close()
			}
			c.conn = conn
			c.mu.Unlock()
			// 新连接上不存在任何前序字节：清空半帧与重组进度。
			c.state.reset()
			return common.OkBool(true)
		}
		if os.IsNotExist(err) || isPipeBusy(err) {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		return common.ErrBool("connect failed: " + err.Error())
	}
	return common.ErrBool("connect failed: timeout waiting for pipe")
}

func isPipeBusy(err error) bool {
	if err == nil {
		return false
	}
	if os.IsTimeout(err) {
		return true
	}
	if isWinSysError(err, 231) || isWinSysError(err, 232) {
		return true
	}
	if pathErr, ok := err.(*os.PathError); ok {
		if isWinSysError(pathErr.Err, 231) || isWinSysError(pathErr.Err, 232) {
			return true
		}
	}
	return false
}

func isWinSysError(err error, code uintptr) bool {
	if sysErr, ok := err.(syscall.Errno); ok {
		return uintptr(sysErr) == code
	}
	return false
}

// Write 写入一条完整逻辑消息，超过分片阈值时自动拆成多个分片帧；整条消息独占写锁。
func (c *clientConnectionImplWin) Write(data []byte, timeoutMs uint32) common.BoolResult {
	// 整条消息（含所有分片）必须独占，否则并发大消息会让分片交错。
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return common.ErrBool("write failed: not connected")
	}

	if uint32(len(data)) <= protocol.FragmentChunkSize {
		frame := protocol.BuildFrame(protocol.MsgData, data)
		conn.SetWriteDeadline(time.Now().Add(time.Duration(timeoutMs) * time.Millisecond))
		_, err := conn.Write(frame)
		if err != nil {
			return common.ErrBool("write failed: " + err.Error())
		}
		return common.OkBool(true)
	}

	remaining := len(data)
	offset := 0
	for remaining > 0 {
		chunkSize := int(protocol.FragmentChunkSize)
		if remaining < chunkSize {
			chunkSize = remaining
		}
		chunk := data[offset : offset+chunkSize]
		fragmentPayload := protocol.BuildFragmentPayload(uint32(len(data)), uint32(offset), chunk)
		frame := protocol.BuildFrame(protocol.MsgDataFragment, fragmentPayload)
		conn.SetWriteDeadline(time.Now().Add(time.Duration(timeoutMs) * time.Millisecond))
		_, err := conn.Write(frame)
		if err != nil {
			return common.ErrBool("write fragment failed: " + err.Error())
		}
		offset += chunkSize
		remaining -= chunkSize
	}
	return common.OkBool(true)
}

// WriteFrame 写入一段已构建好的传输帧字节，不额外封帧（用于批量帧等的原始传输）。
func (c *clientConnectionImplWin) WriteFrame(frame []byte, timeoutMs uint32) common.BoolResult {
	// 与 Write 共用 writeMu，避免原始帧与普通消息交错。
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return common.ErrBool("write frame failed: not connected")
	}
	conn.SetWriteDeadline(time.Now().Add(time.Duration(timeoutMs) * time.Millisecond))
	if _, err := conn.Write(frame); err != nil {
		return common.ErrBool("write frame failed: " + err.Error())
	}
	return common.OkBool(true)
}

// ReadLoop 读取并分发消息（实现见 ipc_client_common.go 的 readLoop）。
func (c *clientConnectionImplWin) ReadLoop(callback ClientRecvDataCallback, timeoutMs uint32) ReadLoopResult {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return NewReadLoopResult(ReadLoopError, "read loop: connection not established")
	}
	return c.state.readLoop(conn, callback, timeoutMs)
}

// Close 标记关闭并关闭底层管道；可重复调用。
func (c *clientConnectionImplWin) Close() {
	common.LogInfo("IPC client closing connection")
	c.mu.Lock()
	conn := c.conn
	c.conn = nil
	c.mu.Unlock()
	// 先置 closed 再关闭：被唤醒的读循环据此区分"本端打断"与"对端断开"。
	c.state.markClosed()
	if conn != nil {
		conn.Close()
	}
}

// IsValid 返回当前是否持有可用连接。
func (c *clientConnectionImplWin) IsValid() bool {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	return conn != nil
}

// serverImplWin 只保留 Windows 特有的部分：命名管道 listener、accept 循环
// 与 Stop。连接管理、帧处理、背压、写队列等全部在 serverState（平台无关）。
type serverImplWin struct {
	serverState

	serverName string
	listener   net.Listener
	pipePath   string
	pipeCfg    *winio.PipeConfig
	running    atomic.Bool
	// acceptWG 跟踪并发 Accept goroutine，Stop 时等待它们退出，
	// 避免 Stop 返回后仍有 goroutine 引用 listener。
	acceptWG sync.WaitGroup
}

func newServerImplWin() Server {
	s := &serverImplWin{serverState: newServerState()}
	s.initBase()
	return s
}

// Start 校验服务名、构建多实例管道监听器并启动 accept 循环。
func (s *serverImplWin) Start(serverName string, callback ServerRecvDataCallback) common.BoolResult {
	common.LogInfo("IPC server starting", "server_name", serverName)
	if s.running.Load() {
		return common.ErrBool("server already running")
	}
	// 给出具体的非法原因，而不是等 bind/listen 时报一个难懂的系统错误。
	if nameErr, detail := common.ValidateServerName(serverName); nameErr != common.ServerNameOK {
		return common.ErrBool(fmt.Sprintf("invalid server name %q: %s", serverName, detail))
	}
	s.setCallback(callback)
	s.pipePath = `\\.\pipe\` + serverName
	// 64KB 而不是 4MB：单次读块只有 64KB，更大的管道缓冲只会让每个实例
	// （默认 128 个）常驻 8MB 内核配额，对吞吐没有帮助。与 C++ 侧对齐。
	s.pipeCfg = &winio.PipeConfig{
		MessageMode:      false,
		InputBufferSize:  int32(ServerReadChunkSize),
		OutputBufferSize: int32(ServerReadChunkSize),
	}

	// 使用自定义的多实例监听器：go-winio 的 ListenPipe 任一时刻只维护
	// 1 个可连接实例，并发连接会大面积撞 ERROR_PIPE_BUSY。newPipeListener 会同时
	// 维持 ListenBacklog 个 pending 的 ConnectNamedPipe，等价于 C++ 的 listen_backlog 预建。
	backlog := s.currentOptions().ListenBacklog
	if backlog <= 0 {
		backlog = DefaultListenBacklog
	}
	listener, err := newPipeListener(s.pipePath, *s.pipeCfg, backlog)
	if err != nil {
		return common.ErrBool("listen failed: " + err.Error())
	}
	s.mu.Lock()
	s.listener = listener
	s.mu.Unlock()
	s.running.Store(true)

	// 只需要 **1** 个 Accept 循环：listener 内部已有 backlog 个槽位在等待连接，
	// 这里只负责把已连接的实例交给连接处理协程。
	s.acceptWG.Add(1)
	go s.acceptLoop()
	return common.OkBool(true)
}

func (s *serverImplWin) acceptLoop() {
	defer s.acceptWG.Done()
	// 与 Linux 一致——永久错误（管道实例耗尽等）时指数退避，
	// 而不是 `continue` 忙等把 CPU 与日志都打爆。
	const (
		minAcceptBackoff = 5 * time.Millisecond
		maxAcceptBackoff = time.Second
	)
	backoff := minAcceptBackoff
	consecutiveErrors := 0
	for s.running.Load() {
		// 锁内取当前 listener 快照，锁外 Accept，避免与 Stop 并发读写
		// s.listener 字段造成数据竞争
		s.mu.Lock()
		cur := s.listener
		s.mu.Unlock()
		if cur == nil {
			return
		}
		conn, err := cur.Accept()
		if err != nil {
			if !s.running.Load() {
				return
			}
			consecutiveErrors++
			if consecutiveErrors <= 3 || consecutiveErrors%100 == 0 {
				common.LogError("accept failed, backing off",
					"error", err, "consecutive", consecutiveErrors, "backoff", backoff)
			}
			time.Sleep(backoff)
			backoff *= 2
			if backoff > maxAcceptBackoff {
				backoff = maxAcceptBackoff
			}
			continue
		}
		backoff = minAcceptBackoff
		consecutiveErrors = 0
		// 注意：这里**不再**重建 listener。listener 会被 acceptLoop 共享，
		// 每次 Accept 内部已经建好下一个实例；重建会造成"旧连接已断、新实例
		// 未就绪"的空窗，并发连接失败就发生在这里
		cid, ctx, ok := s.registerClient(conn, queryPeerCredentialsWin)
		if !ok {
			_ = conn.Close()
			continue
		}
		go s.handleClient(cid, ctx, s.running.Load)
	}
}

// Stop 停止 accept 循环、关闭监听器并断开所有客户端；可重复调用。
func (s *serverImplWin) Stop() {
	if !s.running.CompareAndSwap(true, false) {
		return
	}
	// 锁内取出并置空 listener，锁外关闭，避免与 acceptLoop 的 Accept/重建
	// 并发读写 s.listener 字段造成数据竞争
	s.mu.Lock()
	lis := s.listener
	s.listener = nil
	s.mu.Unlock()
	if lis != nil {
		lis.Close()
	}
	// 等待全部 Accept goroutine 看到 listener 已关闭并退出。
	s.acceptWG.Wait()
	closedIDs := s.drainAllClients()
	s.notifyStopDisconnected(closedIDs)
}

// SendToClient 向指定客户端发送一条逻辑消息（含背压与写队列语义）。
// IsRunning 报告服务端当前是否处于监听状态（Start 成功且尚未 Stop）。
func (s *serverImplWin) IsRunning() bool {
	return s.running.Load()
}

func (s *serverImplWin) SendToClient(id ClientId, data []byte) common.BoolResult {
	return s.serverState.SendToClient(id, data)
}

// kernel32GetNamedPipeClientProcessId 是 kernel32!GetNamedPipeClientProcessId
// 的惰性绑定
//
// 这里刻意用 syscall.NewLazyDLL 而不是 golang.org/x/sys/windows：该函数在
// x/sys 里要 v0.30.0 才有，而 tyke-go 目前的 go.mod 锁的是 v0.10.0（由
// go-winio 传递引入）。为一个可选能力把整个依赖版本抬上去，会波及所有
// 使用方的依赖图——对三方库而言代价太大。惰性绑定在旧系统上只会让
// `Find()` 返回错误，被下面的错误分支吃掉，不影响其它功能。
var kernel32GetNamedPipeClientProcessId = syscall.NewLazyDLL("kernel32.dll").
	NewProc("GetNamedPipeClientProcessId")

// queryPeerCredentialsWin 取命名管道对端的进程 ID
//
// go-winio 的 net.Conn 实现了 `Fd() uintptr`，据此调用
// GetNamedPipeClientProcessId。取不到时返回 Valid=false（上层可据此拒绝）。
func queryPeerCredentialsWin(conn net.Conn) PeerCredentials {
	type fdProvider interface {
		Fd() uintptr
	}
	provider, ok := conn.(fdProvider)
	if !ok {
		common.LogWarn("Named pipe connection does not expose Fd(), peer pid unavailable")
		return PeerCredentials{}
	}
	if err := kernel32GetNamedPipeClientProcessId.Find(); err != nil {
		common.LogWarn("GetNamedPipeClientProcessId unavailable on this system", "error", err)
		return PeerCredentials{}
	}
	var pid uint32
	r1, _, callErr := kernel32GetNamedPipeClientProcessId.Call(uintptr(provider.Fd()), uintptr(unsafe.Pointer(&pid)))
	if r1 == 0 {
		common.LogWarn("GetNamedPipeClientProcessId failed", "error", callErr)
		return PeerCredentials{}
	}
	// Windows 没有 uid/gid 概念，保持 0。
	return PeerCredentials{Valid: true, Pid: pid}
}
