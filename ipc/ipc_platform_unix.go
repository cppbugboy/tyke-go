// Package ipc 的 Unix 域套接字实现（Linux 与 Windows 共用）。
//
// 两端差异只体现在三个符号上，由各平台文件提供：
//   - unixSocketName(name)      地址怎么拼
//   - unixNeedsSocketFile       要不要自己创建/清理 .sock 文件
//   - unixPeerCredentials(conn) 怎么取对端身份
//
// Linux 走抽象命名空间（不落盘）；Windows 10 1803+ 的 AF_UNIX 只支持文件
// 系统路径，所以用 <临时目录>/tyke_<name>.sock 并自行清理。
//
// 客户端读循环见 ipc_client_common.go；服务端的连接管理、帧处理、背压、
// 写队列见 ipc_platform_common.go 的 serverState。
package ipc

import (
	"fmt"
	"github.com/cppbugboy/tyke-go/protocol"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cppbugboy/tyke-go/common"
)

// clientConnectionImplUnix 是 Unix 域套接字的客户端连接。
type clientConnectionImplUnix struct {
	mu sync.Mutex
	// writeMu 串行化整条消息的写出，与 mu 分开：mu 只保护 conn 指针，
	// 持它做 I/O 会让 Close() 被阻塞到写完成。
	writeMu sync.Mutex
	conn    net.Conn
	// 读循环状态（半帧缓冲、分片重组进度、并发读守卫）见 ipc_client_common.go。
	state clientConnState
}

// Connect 连接 Unix 域套接字；成功后可重复调用（会先关闭旧连接）。
func (c *clientConnectionImplUnix) Connect(serverName string, timeoutMs uint32) common.BoolResult {
	common.LogInfo("IPC client connecting", "server_name", serverName)
	addr := &net.UnixAddr{Name: unixSocketName(serverName), Net: "unix"}
	dialer := net.Dialer{Timeout: time.Duration(timeoutMs) * time.Millisecond}
	conn, err := dialer.Dial("unix", addr.Name)
	if err != nil {
		return common.ErrBoolCode(common.TransportErrorConnectFailed, "connect failed: "+err.Error())
	}
	c.mu.Lock()
	if c.conn != nil {
		_ = c.conn.Close()
	}
	c.conn = conn
	c.mu.Unlock()
	// 新连接上不存在任何前序字节：清空半帧与重组进度。
	c.state.reset()
	return common.OkBool(true)
}

// Write 写入一条完整逻辑消息，超过分片阈值时自动拆片；整条消息独占写锁。
func (c *clientConnectionImplUnix) Write(data []byte, timeoutMs uint32) common.BoolResult {
	// 用独立的 writeMu 而不是 c.mu：c.mu 保护 conn 指针，Close() 也要用，
	// 持锁做 I/O 会让 Close 被阻塞到写完成。
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return common.ErrBoolCode(common.TransportErrorNotConnected, "write failed: not connected")
	}

	if uint32(len(data)) <= protocol.FragmentChunkSize {
		frame := protocol.BuildFrame(protocol.MsgData, data)
		_ = conn.SetWriteDeadline(time.Now().Add(time.Duration(timeoutMs) * time.Millisecond))
		if _, err := conn.Write(frame); err != nil {
			return common.ErrBoolCode(common.TransportErrorWriteFailed, "write failed: "+err.Error())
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
		payload := protocol.BuildFragmentPayload(uint32(len(data)), uint32(offset), chunk)
		frame := protocol.BuildFrame(protocol.MsgDataFragment, payload)
		_ = conn.SetWriteDeadline(time.Now().Add(time.Duration(timeoutMs) * time.Millisecond))
		if _, err := conn.Write(frame); err != nil {
			return common.ErrBoolCode(common.TransportErrorWriteFailed, "write fragment failed: "+err.Error())
		}
		offset += chunkSize
		remaining -= chunkSize
	}
	return common.OkBool(true)
}

// WriteFrame 写入一段已构建好的传输帧，不再封帧（批量帧等原始传输）。
func (c *clientConnectionImplUnix) WriteFrame(frame []byte, timeoutMs uint32) common.BoolResult {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return common.ErrBoolCode(common.TransportErrorNotConnected, "write frame failed: not connected")
	}
	_ = conn.SetWriteDeadline(time.Now().Add(time.Duration(timeoutMs) * time.Millisecond))
	if _, err := conn.Write(frame); err != nil {
		return common.ErrBoolCode(common.TransportErrorWriteFailed, "write frame failed: "+err.Error())
	}
	return common.OkBool(true)
}

// ReadLoop 读取并分发消息（实现见 ipc_client_common.go 的 readLoop）。
func (c *clientConnectionImplUnix) ReadLoop(callback ClientRecvDataCallback, timeoutMs uint32) ReadLoopResult {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return NewReadLoopResult(ReadLoopError, "read loop: connection not established")
	}
	return c.state.readLoop(conn, callback, timeoutMs)
}

// Close 标记关闭并关闭底层连接；可重复调用。
func (c *clientConnectionImplUnix) Close() {
	common.LogInfo("IPC client closing connection")
	c.mu.Lock()
	conn := c.conn
	c.conn = nil
	c.mu.Unlock()
	// 先置 closed 再关闭：被唤醒的读循环据此区分"本端打断"与"对端断开"。
	c.state.markClosed()
	if conn != nil {
		_ = conn.Close()
	}
}

// IsValid 返回当前是否持有可用连接。
func (c *clientConnectionImplUnix) IsValid() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn != nil
}

// serverImplUnix 是 Unix 域套接字的服务端实现。
//
// 只负责 listener 的创建/accept/Stop 与套接字文件的生命周期；连接管理、
// 帧处理、背压、写队列全部在 serverState（平台无关）。
type serverImplUnix struct {
	serverState

	serverName string
	listener   net.Listener
	running    atomic.Bool
	// sockPath 是 Windows 下自行管理的 .sock 文件路径；Linux 为空。
	sockPath string
	// acceptWG 跟踪 accept goroutine；Stop 必须等它退出后才返回，
	// 否则 Stop 返回后仍可能有一个 goroutine 在对已关闭的 listener 调
	// Accept（goroutine 泄漏 / 与下一次 Start 的 listener 混淆）。
	acceptWG sync.WaitGroup
}

func newServerImplUnix() Server {
	s := &serverImplUnix{serverState: newServerState()}
	s.initBase()
	return s
}

// Start 校验服务名、创建监听并启动 accept 循环。
func (s *serverImplUnix) Start(serverName string, callback ServerRecvDataCallback) common.BoolResult {
	common.LogInfo("IPC server starting", "server_name", serverName)
	if s.running.Load() {
		return common.ErrBool("server already running")
	}
	// 给出具体的非法原因，而不是等 bind/listen 时报一个难懂的系统错误。
	if nameErr, detail := common.ValidateServerName(serverName); nameErr != common.ServerNameOK {
		return common.ErrBool(fmt.Sprintf("invalid server name %q: %s", serverName, detail))
	}
	s.setCallback(callback)

	addr := &net.UnixAddr{Name: unixSocketName(serverName), Net: "unix"}

	// Windows 的 AF_UNIX 落盘且**关闭后不自动删除**：残留文件会让下一次
	// bind 失败（WSAEADDRINUSE）。因此启动前先删掉同名残留。
	if unixNeedsSocketFile {
		s.sockPath = addr.Name
		_ = os.Remove(s.sockPath)
	}

	listener, err := net.ListenUnix("unix", addr)
	if err != nil {
		return common.ErrBoolCode(common.TransportErrorConnectFailed, "listen failed: "+err.Error())
	}
	s.mu.Lock()
	s.listener = listener
	s.serverName = serverName
	s.mu.Unlock()
	s.running.Store(true)
	s.acceptWG.Add(1)
	go s.acceptLoop()
	return common.OkBool(true)
}

func (s *serverImplUnix) acceptLoop() {
	defer s.acceptWG.Done()
	const (
		minAcceptBackoff = 5 * time.Millisecond
		maxAcceptBackoff = time.Second
	)
	backoff := minAcceptBackoff
	consecutiveErrors := 0
	for s.running.Load() {
		// 锁内取当前 listener 快照，锁外 Accept，避免与 Stop（或 Start→Stop→
		// 重 Start 复用实例）并发读写 s.listener 字段造成数据竞争。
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
			// 首 3 次逐条记录，之后限频（每 100 次一条），避免把日志写爆。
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
		cid, ctx, ok := s.registerClient(conn, unixPeerCredentials)
		if !ok {
			_ = conn.Close()
			continue
		}
		go s.handleClient(cid, ctx, s.running.Load)
	}
}

// Stop 停止 accept 循环、关闭监听并断开所有客户端；可重复调用。
func (s *serverImplUnix) Stop() {
	if !s.running.CompareAndSwap(true, false) {
		return
	}
	// 锁内取出并置空 listener，锁外关闭，避免与 acceptLoop 的 Accept 并发
	// 读写 s.listener 字段。
	s.mu.Lock()
	lis := s.listener
	s.listener = nil
	s.mu.Unlock()
	if lis != nil {
		_ = lis.Close()
	}
	// 等 accept 循环看到 listener 已关闭并退出，再拆除存量连接。
	s.acceptWG.Wait()
	closedIDs := s.drainAllClients()
	s.notifyStopDisconnected(closedIDs)

	// Windows：关闭监听后必须删掉 .sock 文件，否则下一次 Start 会撞
	// WSAEADDRINUSE（系统不会替你清理）。
	if unixNeedsSocketFile && s.sockPath != "" {
		_ = os.Remove(s.sockPath)
	}
}

// SendToClient 向指定客户端发送一条逻辑消息（含背压与写队列语义）。
func (s *serverImplUnix) SendToClient(id ClientId, data []byte) common.BoolResult {
	return s.serverState.SendToClient(id, data)
}

// IsRunning 报告服务端当前是否处于监听状态（Start 成功且尚未 Stop）。
func (s *serverImplUnix) IsRunning() bool {
	return s.running.Load()
}
