//go:build linux

// Package ipc provides a Linux platform implementation using Unix domain sockets
// (abstract namespace). Implements ClientConnection and Server interfaces defined
// in ipc_internal_platform.go.
//
// 客户端读循环见 ipc_client_common.go；服务端的连接管理、帧处理、背压、
// 写队列见 ipc_platform_common.go 的 serverState。本文件只保留 Unix 域套接字
// 特有的 listener / accept 循环 / Stop / SO_PEERCRED。
package ipc

import (
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"tyke-go/common"
)

type clientConnectionImplLinux struct {
	mu sync.Mutex
	// writeMu 串行化整条消息的写出与 mu 分开：mu 只保护 conn 指针，
	// 持它做 I/O 会让 Close() 被阻塞到写完成。
	writeMu sync.Mutex
	conn    net.Conn
	// 读循环状态（半帧缓冲、分片重组进度、并发读守卫）见 ipc_client_common.go。
	state clientConnState
}

func newClientConnectionImplLinux() ClientConnection {
	return &clientConnectionImplLinux{}
}

// Connect 连接抽象 Unix 域套接字；成功后可重复调用（会先关闭旧连接）。
func (c *clientConnectionImplLinux) Connect(serverName string, timeoutMs uint32) common.BoolResult {
	common.LogInfo("IPC client connecting", "server_name", serverName)
	addr := &net.UnixAddr{Name: "\x00tyke_" + serverName, Net: "unix"}
	dialer := net.Dialer{Timeout: time.Duration(timeoutMs) * time.Millisecond}
	conn, err := dialer.Dial("unix", addr.Name)
	if err != nil {
		return common.ErrBool("connect failed: " + err.Error())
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
func (c *clientConnectionImplLinux) Write(data []byte, timeoutMs uint32) common.BoolResult {
	// 用独立的 writeMu 而不是 c.mu：c.mu 保护 conn 指针，Close() 也要用，
	// 持锁做 I/O 会让 Close 被阻塞到写完成。C++ 侧对应的就是 in_use_。
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return common.ErrBool("write failed: not connected")
	}

	if uint32(len(data)) <= FragmentChunkSize {
		frame := BuildFrame(MsgData, data)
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
		chunkSize := int(FragmentChunkSize)
		if remaining < chunkSize {
			chunkSize = remaining
		}
		chunk := data[offset : offset+chunkSize]
		fragmentPayload := BuildFragmentPayload(uint32(len(data)), uint32(offset), chunk)
		frame := BuildFrame(MsgDataFragment, fragmentPayload)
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
func (c *clientConnectionImplLinux) WriteFrame(frame []byte, timeoutMs uint32) common.BoolResult {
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
func (c *clientConnectionImplLinux) ReadLoop(callback ClientRecvDataCallback, timeoutMs uint32) ReadLoopResult {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return NewReadLoopResult(ReadLoopError, "read loop: connection not established")
	}
	return c.state.readLoop(conn, callback, timeoutMs)
}

// Close 标记关闭并关闭套接字；可重复调用。
func (c *clientConnectionImplLinux) Close() {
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
func (c *clientConnectionImplLinux) IsValid() bool {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	return conn != nil
}

// serverImplLinux 只保留 Linux 特有的部分：Unix 域套接字 listener、
// accept 循环与 Stop。连接管理、帧处理、背压、写队列等全部在 serverState。
type serverImplLinux struct {
	serverState

	serverName string
	listener   net.Listener
	running    atomic.Bool
	// acceptWG 跟踪 accept goroutine；Stop 必须等它退出后才返回，
	// 否则 Stop 返回后仍可能有一个 goroutine 在对已关闭的 listener 调
	// Accept（goroutine 泄漏 / 与下一次 Start 的 listener 混淆）。
	acceptWG sync.WaitGroup
}

func newServerImplLinux() Server {
	s := &serverImplLinux{serverState: newServerState()}
	s.initBase()
	return s
}

// Start 校验服务名、创建并监听抽象 Unix 域套接字，启动 accept 循环。
func (s *serverImplLinux) Start(serverName string, callback ServerRecvDataCallback) common.BoolResult {
	common.LogInfo("IPC server starting", "server_name", serverName)
	if s.running.Load() {
		return common.ErrBool("server already running")
	}
	// 给出具体的非法原因，而不是等 bind/listen 时报一个难懂的系统错误。
	if nameErr, detail := common.ValidateServerName(serverName); nameErr != common.ServerNameOK {
		return common.ErrBool(fmt.Sprintf("invalid server name %q: %s", serverName, detail))
	}
	s.setCallback(callback)
	addr := &net.UnixAddr{Name: "\x00tyke_" + serverName, Net: "unix"}
	listener, err := net.ListenUnix("unix", addr)
	if err != nil {
		return common.ErrBool("listen failed: " + err.Error())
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

func (s *serverImplLinux) acceptLoop() {
	defer s.acceptWG.Done()
	const (
		minAcceptBackoff = 5 * time.Millisecond
		maxAcceptBackoff = time.Second
	)
	backoff := minAcceptBackoff
	consecutiveErrors := 0
	for s.running.Load() {
		// 锁内取当前 listener 快照，锁外 Accept，避免与 Stop（或 Start→Stop→重 Start
		// 复用实例）并发读写 s.listener 字段造成数据竞争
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
		cid, ctx, ok := s.registerClient(conn, queryPeerCredentialsLinux)
		if !ok {
			_ = conn.Close()
			continue
		}
		go s.handleClient(cid, ctx, s.running.Load)
	}
}

// Stop 停止 accept 循环、关闭监听套接字并断开所有客户端；可重复调用。
func (s *serverImplLinux) Stop() {
	if !s.running.CompareAndSwap(true, false) {
		return
	}
	// 锁内取出并置空 listener，锁外关闭，避免与 acceptLoop 的 Accept 并发
	// 读写 s.listener 字段
	s.mu.Lock()
	lis := s.listener
	s.listener = nil
	s.mu.Unlock()
	if lis != nil {
		lis.Close()
	}
	// 等 accept 循环看到 listener 已关闭并退出，再拆除存量连接。
	s.acceptWG.Wait()
	closedIDs := s.drainAllClients()
	s.notifyStopDisconnected(closedIDs)
}

// SendToClient 向指定客户端发送一条逻辑消息（含背压与写队列语义）。
func (s *serverImplLinux) SendToClient(id ClientId, data []byte) common.BoolResult {
	return s.serverState.SendToClient(id, data)
}

// queryPeerCredentialsLinux 取 Unix 域套接字对端身份
func queryPeerCredentialsLinux(conn net.Conn) PeerCredentials {
	type syscallConn interface {
		SyscallConn() (syscall.RawConn, error)
	}
	sc, ok := conn.(syscallConn)
	if !ok {
		common.LogWarn("Unix conn does not expose SyscallConn(), peer creds unavailable")
		return PeerCredentials{}
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		common.LogWarn("SyscallConn failed", "error", err)
		return PeerCredentials{}
	}
	var creds PeerCredentials
	var sockErr error
	if ctrlErr := raw.Control(func(fd uintptr) {
		ucred, credErr := syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
		if credErr != nil {
			sockErr = credErr
			return
		}
		creds = PeerCredentials{
			Valid: true,
			Pid:   uint32(ucred.Pid),
			Uid:   ucred.Uid,
			Gid:   ucred.Gid,
		}
	}); ctrlErr != nil {
		common.LogWarn("raw.Control failed", "error", ctrlErr)
		return PeerCredentials{}
	}
	if sockErr != nil {
		common.LogWarn("SO_PEERCRED failed", "error", sockErr)
		return PeerCredentials{}
	}
	return creds
}

func createClientConnectionImpl() ClientConnection {
	return newClientConnectionImplLinux()
}

func createServerImpl() Server {
	return newServerImplLinux()
}
