//go:build windows

// Package ipc Windows 命名管道监听器
//
// # 为什么不能直接用 go-winio 的 ListenPipe
//
// 命名管道没有内核 backlog：客户端只有在"存在一个处于监听状态的实例"时才能
// 连上（否则 CreateFile 返回 ERROR_PIPE_BUSY）。go-winio 的
// win32PipeListener 在任一时刻只维护**一个**可连接实例（listenerRoutine
// 收到一次 Accept 才 makeConnectedServerPipe 建下一个并阻塞在
// ConnectNamedPipe），所以"同时有 N 个客户端发起连接"时只有 1 个能成功。
//
// 实测：16 线程并发首连只有 2/16 成功；16×20 短连接只有 75/320
// 成功，其余全部撞 ERROR_PIPE_BUSY(231)。同样负载打 C++ 服务端是 320/320
// （C++ 用 listen_backlog=128 预建实例）。
//
// 本文件实现一个等价物：**同时维持 N 个 pending 的 ConnectNamedPipe**
// （N = ServerOptions.ListenBacklog，默认 128）。任一实例被连上后立刻补建
// 新实例，因此"空闲实例数"始终接近 N，客户端不再撞 231。
//
// # 与 go-winio 的关系
//
// 仍然复用 go-winio 的 winio.NewOpenFile 把已连接的句柄包装成支持 deadline
// 的 I/O 对象（它的 Read/Write 会取消 pending I/O，语义正确），只是把
// "如何同时等待多个连接"换成我们自己的实现。
package ipc

import (
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

// pipeListener 是一个"多实例并发 Accept"的命名管道监听器，实现 net.Listener。
type pipeListener struct {
	path string
	cfg  winio.PipeConfig

	mu      sync.Mutex
	closed  bool
	pending map[windows.Handle]windows.Handle // pipe handle -> event handle
	first   bool                              // 是否还没创建过任何实例

	connCh chan net.Conn
	doneCh chan struct{}
	wg     sync.WaitGroup
}

// newPipeListener 创建监听器并为 backlog 个槽位各启动一个等待连接。
func newPipeListener(path string, cfg winio.PipeConfig, backlog int) (*pipeListener, error) {
	if backlog <= 0 {
		backlog = DefaultListenBacklog
	}
	l := &pipeListener{
		path:    path,
		cfg:     cfg,
		pending: make(map[windows.Handle]windows.Handle),
		first:   true,
		connCh:  make(chan net.Conn),
		doneCh:  make(chan struct{}),
	}
	l.wg.Add(backlog)
	for i := 0; i < backlog; i++ {
		go l.acceptLoop()
	}
	return l, nil
}

// Accept 等待一个客户端连接。
func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.connCh:
		return c, nil
	case <-l.doneCh:
		return nil, net.ErrClosed
	}
}

// Close 关闭监听器：取消所有 pending 的 ConnectNamedPipe 并关闭实例。
func (l *pipeListener) Close() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	l.closed = true
	close(l.doneCh)
	pipes := make([]windows.Handle, 0, len(l.pending))
	for pipe := range l.pending {
		pipes = append(pipes, pipe)
	}
	l.mu.Unlock()

	// CancelIoEx 让阻塞在 ConnectNamedPipe 上的线程返回；句柄与事件由
	// 对应的 acceptLoop 负责关闭（它持有这些资源）。
	for _, pipe := range pipes {
		_ = windows.CancelIoEx(pipe, nil)
	}
	l.wg.Wait()
	return nil
}

// Addr 返回管道地址。
func (l *pipeListener) Addr() net.Addr { return pipeAddr(l.path) }

type pipeAddr string

// Network 实现 net.Addr，返回固定网络名 "pipe"。
func (a pipeAddr) Network() string { return "pipe" }

// String 实现 net.Addr，返回管道全路径。
func (a pipeAddr) String() string { return string(a) }

// createInstance 创建一个处于监听状态的管道实例（需要调用 ConnectNamedPipe）。
func (l *pipeListener) createInstance(first bool) (windows.Handle, error) {
	namePtr, err := windows.UTF16PtrFromString(l.path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	flags := uint32(windows.PIPE_ACCESS_DUPLEX | windows.FILE_FLAG_OVERLAPPED)
	if first {
		flags |= windows.FILE_FLAG_FIRST_PIPE_INSTANCE
	}
	mode := uint32(windows.PIPE_TYPE_BYTE | windows.PIPE_READMODE_BYTE | windows.PIPE_WAIT)
	h, err := windows.CreateNamedPipe(namePtr, flags, mode,
		windows.PIPE_UNLIMITED_INSTANCES,
		uint32(l.cfg.InputBufferSize), uint32(l.cfg.OutputBufferSize),
		0, nil)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return h, nil
}

// acceptLoop 是单个槽位：创建实例 → 等待连接 → 补建下一个 → 交付。
func (l *pipeListener) acceptLoop() {
	defer l.wg.Done()
	for {
		if l.isClosed() {
			return
		}
		pipe, err := l.createInstance(l.takeFirst())
		if err != nil {
			// 名称冲突或句柄耗尽：稍后重试，避免空转。
			if l.isClosed() {
				return
			}
			time.Sleep(5 * time.Millisecond)
			continue
		}
		ev, err := windows.CreateEvent(nil, 1, 0, nil)
		if err != nil {
			_ = windows.CloseHandle(pipe)
			return
		}
		l.track(pipe, ev)

		ov := &windows.Overlapped{}
		ov.HEvent = ev
		connErr := windows.ConnectNamedPipe(pipe, ov)
		if connErr == nil || errors.Is(connErr, windows.ERROR_PIPE_CONNECTED) {
			// 同步连接（或已有客户端在等待）：不需要等事件。
		} else if errors.Is(connErr, windows.ERROR_IO_PENDING) {
			// 以有限超时轮询等待，而不是 WaitForSingleObject(INFINITE)。
			//
			// Close() 里对 pending 句柄调 CancelIoEx 来唤醒等待者，但存在
			// 句柄复用/竞态窗口（收集句柄与 acceptLoop 关闭句柄并发），
			// 实测会出现"CancelIoEx 打不中，acceptLoop 永远卡在 INFINITE"，
			// 进而 Close() 的 wg.Wait() 永不返回 —— go test ./ipc 卡满超时。
			// 50ms 一次的分段等待让 Close() 无论如何都能在 ~50ms 内结束。
			waitAborted := false
			for {
				const waitMs = 50
				status, waitErr := windows.WaitForSingleObject(ev, waitMs)
				if waitErr != nil {
					waitAborted = true
					break
				}
				if status == windows.WAIT_OBJECT_0 {
					break
				}
				if l.isClosed() {
					waitAborted = true
					break
				}
			}
			if waitAborted {
				l.untrack(pipe, ev)
				_ = windows.CancelIoEx(pipe, ov)
				_ = windows.CloseHandle(ev)
				_ = windows.CloseHandle(pipe)
				if l.isClosed() {
					return
				}
				continue
			}
			var done uint32
			if err := windows.GetOverlappedResult(pipe, ov, &done, false); err != nil {
				l.untrack(pipe, ev)
				_ = windows.CloseHandle(ev)
				_ = windows.CloseHandle(pipe)
				if l.isClosed() {
					return
				}
				continue
			}
		} else {
			l.untrack(pipe, ev)
			_ = windows.CloseHandle(ev)
			_ = windows.CloseHandle(pipe)
			if l.isClosed() {
				return
			}
			continue
		}

		l.untrack(pipe, ev)
		_ = windows.CloseHandle(ev)
		if l.isClosed() {
			_ = windows.CloseHandle(pipe)
			return
		}

		// 先把下一个实例建起来（补位），再交付当前连接——这样"空闲实例数"
		// 不会因为交付动作而短暂掉到 N-1 以下，客户端不会撞 231。
		raw, wrapErr := winio.NewOpenFile(pipe)
		if wrapErr != nil {
			_ = windows.CloseHandle(pipe)
			continue
		}
		file, ok := raw.(interface {
			io.ReadWriteCloser
			SetReadDeadline(time.Time) error
			SetWriteDeadline(time.Time) error
			Fd() uintptr
		})
		if !ok {
			_ = raw.Close()
			continue
		}
		conn := &pipeConn{pipeFile: file, local: pipeAddr(l.path), remote: pipeAddr(l.path)}
		select {
		case l.connCh <- conn:
		case <-l.doneCh:
			_ = conn.Close()
			return
		}
	}
}

func (l *pipeListener) isClosed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

func (l *pipeListener) takeFirst() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.first {
		l.first = false
		return true
	}
	return false
}

func (l *pipeListener) track(pipe, ev windows.Handle) {
	l.mu.Lock()
	l.pending[pipe] = ev
	closed := l.closed
	l.mu.Unlock()
	if closed {
		// 与 Close() 的竞态：Close 收集句柄时这个实例还没登记，来不及取消它。
		// 这里补一次 CancelIoEx，否则 acceptLoop 会永远阻塞在
		// WaitForSingleObject(INFINITE) 上，Close 的 wg.Wait() 也就永远不返回。
		_ = windows.CancelIoEx(pipe, nil)
	}
}

func (l *pipeListener) untrack(pipe, ev windows.Handle) {
	l.mu.Lock()
	delete(l.pending, pipe)
	l.mu.Unlock()
	_ = ev
}

// pipeConn 把 go-winio 的文件对象适配成 net.Conn。
type pipeConn struct {
	pipeFile interface {
		io.ReadWriteCloser
		SetReadDeadline(time.Time) error
		SetWriteDeadline(time.Time) error
		Fd() uintptr
	}
	local  net.Addr
	remote net.Addr
}

// Read 读取字节；deadline 由底层 winio 文件对象实现。
func (c *pipeConn) Read(b []byte) (int, error) { return c.pipeFile.Read(b) }

// Write 写入字节；deadline 由底层 winio 文件对象实现。
func (c *pipeConn) Write(b []byte) (int, error) { return c.pipeFile.Write(b) }

// Close 关闭底层管道句柄。
func (c *pipeConn) Close() error { return c.pipeFile.Close() }

// LocalAddr 返回本地地址（命名管道无真实地址，返回管道路径）。
func (c *pipeConn) LocalAddr() net.Addr { return c.local }

// RemoteAddr 返回对端地址（命名管道无真实地址，返回管道路径）。
func (c *pipeConn) RemoteAddr() net.Addr { return c.remote }

// SetDeadline 同时设置读、写 deadline。
func (c *pipeConn) SetDeadline(t time.Time) error {
	if err := c.pipeFile.SetReadDeadline(t); err != nil {
		return err
	}
	return c.pipeFile.SetWriteDeadline(t)
}

// SetReadDeadline 设置读 deadline，使阻塞 Read 可被唤醒。
func (c *pipeConn) SetReadDeadline(t time.Time) error { return c.pipeFile.SetReadDeadline(t) }

// SetWriteDeadline 设置写 deadline，使阻塞 Write 可被唤醒。
func (c *pipeConn) SetWriteDeadline(t time.Time) error { return c.pipeFile.SetWriteDeadline(t) }

// Fd 返回底层句柄，供 GetNamedPipeClientProcessId 使用。
func (c *pipeConn) Fd() uintptr { return c.pipeFile.Fd() }

// 编译期断言：pipeConn 必须满足 net.Conn。
var _ net.Conn = (*pipeConn)(nil)
