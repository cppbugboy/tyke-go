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
	"net"
	"os"
	"sync"
	"time"

	"github.com/cppbugboy/tyke-go/common"
)

// clientConnectionImplUnix 是 Unix 域套接字的客户端连接（Linux 与 Windows AF_UNIX 共用）。
// 与命名管道共用 clientConnBase 提供的代际状态与写策略。
type clientConnectionImplUnix struct {
	clientConnBase
}

// Connect 连接 Unix 域套接字；成功后可重复调用（先发布新代再关闭旧代）。
// 失败时旧代原样保留。
func (c *clientConnectionImplUnix) Connect(serverName string, timeoutMs uint32) common.BoolResult {
	common.LogInfo("IPC client connecting", "server_name", serverName)
	addr := &net.UnixAddr{Name: unixSocketName(serverName), Net: "unix"}
	dialer := net.Dialer{Timeout: time.Duration(timeoutMs) * time.Millisecond}
	conn, err := dialer.Dial("unix", addr.Name)
	if err != nil {
		return common.ErrBoolCode(common.TransportErrorConnectFailed, "connect failed: "+err.Error())
	}
	c.activateConn(conn)
	return common.OkBool(true)
}

// serverImplUnix 是 Unix 域套接字的服务端实现。
//
// 只负责 listener 的创建/accept/Stop 与套接字文件的生命周期；连接管理、
// 帧处理、背压、写队列全部在 serverState（平台无关）。
type serverImplUnix struct {
	*serverState

	serverName string
	lifecycle  serverLifecycle
	// sockPath 是 Windows 下自行管理的 .sock 文件路径；Linux 为空。
	sockPath string
	// acceptWG 跟踪 accept goroutine；Stop 必须等它退出后才返回。
	acceptWG sync.WaitGroup
}

func newServerImplUnix() Server {
	s := &serverImplUnix{serverState: newServerState()}
	s.initBase()
	s.initBaseLifecycle()
	return s
}

func (s *serverImplUnix) initBaseLifecycle() {
	s.lifecycle.init()
}

// Start 校验服务名、创建监听并启动 accept 循环。
func (s *serverImplUnix) Start(serverName string, callback ServerRecvDataCallback) common.BoolResult {
	common.LogInfo("IPC server starting", "server_name", serverName)
	if !s.lifecycle.beginStart() {
		return common.ErrBoolCode(common.TransportErrorAlreadyStarted, "server already running")
	}
	if nameErr, detail := common.ValidateServerName(serverName); nameErr != common.ServerNameOK {
		s.lifecycle.abortStart()
		return common.ErrBoolCode(common.TransportErrorInvalidArgument,
			fmt.Sprintf("invalid server name %q: %s", serverName, detail))
	}
	addr := &net.UnixAddr{Name: unixSocketName(serverName), Net: "unix"}

	// Windows 的 AF_UNIX 落盘且关闭后不自动删除：启动前先删掉同名残留。
	if unixNeedsSocketFile {
		_ = os.Remove(addr.Name)
	}
	listener, err := net.ListenUnix("unix", addr)
	if err != nil {
		s.lifecycle.abortStart()
		return common.ErrBoolCode(common.TransportErrorConnectFailed, "listen failed: "+err.Error())
	}
	gen := newServerGen(listener)
	s.mu.Lock()
	s.serverName = serverName
	if unixNeedsSocketFile {
		s.sockPath = addr.Name
	} else {
		s.sockPath = ""
	}
	s.mu.Unlock()
	s.setCallback(callback)
	s.lifecycle.commitStart(gen)
	s.acceptWG.Add(1)
	go s.acceptLoop(gen)
	return common.OkBool(true)
}

func (s *serverImplUnix) acceptLoop(gen *serverGen) {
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
		cid, ctx, ok := s.registerClient(conn, unixPeerCredentials)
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

// Stop 停止 accept 循环、关闭监听并断开所有客户端；可等待且可重复调用。
func (s *serverImplUnix) Stop() {
	ok := s.lifecycle.stop(s.inCallback(), func(gen *serverGen) {
		s.acceptWG.Wait()
		closedIDs := s.drainAllClients()
		if gen != nil {
			gen.wg.Wait()
		}
		s.notifyStopDisconnected(closedIDs)
		if unixNeedsSocketFile {
			s.mu.Lock()
			path := s.sockPath
			s.sockPath = ""
			s.mu.Unlock()
			if path != "" {
				_ = os.Remove(path)
			}
		}
	})
	if !ok {
		common.LogError("IPC server Stop called inside a server callback; refused to avoid deadlock")
	}
}

// SendToClient 向指定客户端发送一条逻辑消息（含背压与写队列语义）。
func (s *serverImplUnix) SendToClient(id ClientId, data []byte) common.BoolResult {
	return s.serverState.SendToClient(id, data)
}

// IsRunning 报告服务端当前是否处于监听状态（Start 成功且尚未 Stop）。
func (s *serverImplUnix) IsRunning() bool {
	return s.lifecycle.isRunning()
}
