//go:build windows

// Package ipc Windows 平台实现（命名管道 via go-winio）。
//
// 客户端读循环见 ipc_client_common.go；服务端的连接管理、帧处理、背压、
// 写队列见 ipc_platform_common.go 的 serverState。本文件只保留命名管道特有的
// listener / accept 循环 / Stop。

package ipc

import (
	"fmt"
	"net"
	"os"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio"

	"github.com/cppbugboy/tyke-go/common"
)

type clientConnectionImplWin struct {
	clientConnBase
}

func newClientConnectionImplWin() ClientConnection {
	return &clientConnectionImplWin{}
}

// Connect 在 timeoutMs 内反复尝试连接命名管道；成功后可重复调用（先发布新代再关闭旧代）。
// 失败时旧代原样保留。
func (c *clientConnectionImplWin) Connect(serverName string, timeoutMs uint32) common.BoolResult {
	common.LogInfo("IPC client connecting", "server_name", serverName)
	pipePath := `\\.\pipe\` + serverName
	timeout := time.Duration(timeoutMs) * time.Millisecond
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := winio.DialPipe(pipePath, nil)
		if err == nil {
			c.activateConn(conn)
			return common.OkBool(true)
		}
		if os.IsNotExist(err) || isPipeBusy(err) {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		return common.ErrBoolCode(common.TransportErrorConnectFailed, "connect failed: "+err.Error())
	}
	return common.ErrBoolCode(common.TransportErrorConnectFailed, "connect failed: timeout waiting for pipe")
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

// serverImplWin 只保留 Windows 特有的部分：命名管道 listener、accept 循环
// 与 Stop。连接管理、帧处理、背压、写队列等全部在 serverState（平台无关）。
type serverImplWin struct {
	*serverState

	serverName string
	lifecycle  serverLifecycle
	pipePath   string
	pipeCfg    *winio.PipeConfig
	acceptWG   sync.WaitGroup
}

func newServerImplWin() Server {
	s := &serverImplWin{serverState: newServerState()}
	s.initBase()
	s.lifecycle.init()
	return s
}

// Start 校验服务名、构建多实例管道监听器并启动 accept 循环。
func (s *serverImplWin) Start(serverName string, callback ServerRecvDataCallback) common.BoolResult {
	common.LogInfo("IPC server starting", "server_name", serverName)
	if !s.lifecycle.beginStart() {
		return common.ErrBoolCode(common.TransportErrorAlreadyStarted, "server already running")
	}
	if nameErr, detail := common.ValidateServerName(serverName); nameErr != common.ServerNameOK {
		s.lifecycle.abortStart()
		return common.ErrBoolCode(common.TransportErrorInvalidArgument,
			fmt.Sprintf("invalid server name %q: %s", serverName, detail))
	}
	// 64KB 而不是 4MB：单次读块只有 64KB，更大的管道缓冲只会让每个实例
	// （默认 128 个）常驻 8MB 内核配额，对吞吐没有帮助。与 C++ 侧对齐。
	pipeCfg := &winio.PipeConfig{
		MessageMode:      false,
		InputBufferSize:  int32(ServerReadChunkSize),
		OutputBufferSize: int32(ServerReadChunkSize),
	}
	pipePath := `\\.\pipe\` + serverName

	backlog := s.currentOptions().ListenBacklog
	if backlog <= 0 {
		backlog = DefaultListenBacklog
	}
	listener, err := newPipeListener(pipePath, *pipeCfg, backlog)
	if err != nil {
		// 失败启动回滚：不保留回调、路径与配置，下一次 Start 可重试。
		s.lifecycle.abortStart()
		return common.ErrBoolCode(common.TransportErrorConnectFailed, "listen failed: "+err.Error())
	}
	gen := newServerGen(listener)
	s.mu.Lock()
	s.serverName = serverName
	s.pipePath = pipePath
	s.pipeCfg = pipeCfg
	s.mu.Unlock()
	s.setCallback(callback)
	s.lifecycle.commitStart(gen)
	s.acceptWG.Add(1)
	go s.acceptLoop(gen)
	return common.OkBool(true)
}

func (s *serverImplWin) acceptLoop(gen *serverGen) {
	defer s.acceptWG.Done()
	const (
		minAcceptBackoff = 5 * time.Millisecond
		maxAcceptBackoff = time.Second
	)
	backoff := minAcceptBackoff
	consecutiveErrors := 0
	for gen.running.Load() {
		cur := gen.listener
		conn, err := cur.Accept()
		if err != nil {
			if !gen.running.Load() {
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
		cid, ctx, ok := s.registerClient(conn, queryPeerCredentialsWin)
		if !ok {
			_ = conn.Close()
			continue
		}
		gen.wg.Add(1)
		go func() {
			defer gen.wg.Done()
			s.handleClient(cid, ctx, gen.running.Load)
		}()
	}
}

// Stop 停止 accept 循环、关闭监听器并断开所有客户端；可等待且可重复调用。
func (s *serverImplWin) Stop() {
	ok := s.lifecycle.stop(s.inCallback(), func(gen *serverGen) {
		s.acceptWG.Wait()
		closedIDs := s.drainAllClients()
		if gen != nil {
			gen.wg.Wait()
		}
		s.notifyStopDisconnected(closedIDs)
	})
	if !ok {
		common.LogError("IPC server Stop called inside a server callback; refused to avoid deadlock")
	}
}

// IsRunning 报告服务端当前是否处于监听状态。
func (s *serverImplWin) IsRunning() bool {
	return s.lifecycle.isRunning()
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
