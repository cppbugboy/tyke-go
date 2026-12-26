// 服务端生命周期状态机（Start/Stop 可等待转换）。
//
// 规则（v1.6，C++/Go/Rust 三端共同术语）：
//   - Stopped → Starting → Running → Stopping → Stopped；
//   - Start 在 Running 时返回 AlreadyStarted；在 Stopping 时等待上一次 Stop
//     完全结束后再尝试启动下一代（下一代可重新监听同一名字）；
//   - Start 失败回滚到 Stopped（回调、listener、socket 文件、pipe 配置均不保留）；
//   - Stop 由第一个调用者执行拆除：关闭 listener → 等 accept 循环退出 →
//     回收本代连接并等待写 goroutine 退出 → 断开通知只发一次 → 清理 socket 文件；
//   - 其他并发 Stop 调用者等待同一个完成信号，返回时与首个调用者看到相同的完成条件；
//   - 在服务端回调（数据回调在协程池任务中，或连接/断开/身份/过载回调）内部调用
//     Stop 会被拒绝并记录错误，调用方必须在回调之外调用 Stop，避免自我等待死锁；
//   - 在 Stop 触发的断开通知回调里再次调用 Stop 同样被拒绝（该 Stop 已在进行中）。
package ipc

import (
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cppbugboy/tyke-go/component"
)

type serverPhase int

const (
	serverStopped serverPhase = iota
	serverStarting
	serverRunning
	serverStopping
)

// serverGen 是一次 Start 对应的服务端运行代。
// 旧代的 accept 循环与连接处理只观察旧代的 running，不会影响下一代。
type serverGen struct {
	running  atomic.Bool
	listener net.Listener
	// wg 跟踪本代 handleClient goroutine；Stop 等它们全部退出后才算完成。
	wg sync.WaitGroup
}

func newServerGen(listener net.Listener) *serverGen {
	g := &serverGen{listener: listener}
	g.running.Store(true)
	return g
}

// serverLifecycle 提供可等待的 Starting/Running/Stopping/Stopped 转换。
type serverLifecycle struct {
	mu       sync.Mutex
	cond     *sync.Cond
	phase    serverPhase
	stopDone chan struct{}
	gen      *serverGen
}

func (l *serverLifecycle) init() {
	l.cond = sync.NewCond(&l.mu)
}

// beginStart 请求开始一次启动。在 Stopping 时等待其完成；Running/Starting
// 时返回 false（AlreadyStarted）。
func (l *serverLifecycle) beginStart() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for l.phase == serverStopping {
		l.cond.Wait()
	}
	if l.phase != serverStopped {
		return false
	}
	l.phase = serverStarting
	return true
}

// abortStart 回滚失败的启动。
func (l *serverLifecycle) abortStart() {
	l.mu.Lock()
	if l.phase == serverStarting {
		l.phase = serverStopped
	}
	l.cond.Broadcast()
	l.mu.Unlock()
}

// commitStart 提交成功启动并保存本代。
func (l *serverLifecycle) commitStart(gen *serverGen) {
	l.mu.Lock()
	l.gen = gen
	l.phase = serverRunning
	l.cond.Broadcast()
	l.mu.Unlock()
}

// isRunning 报告服务端是否处于监听状态。
func (l *serverLifecycle) isRunning() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.phase == serverRunning
}

// stop 执行一次可等待的停止转换。
//
// insideCallback 为 true 时拒绝；否则首个调用者执行 fn，其余调用者等待同一完成信号。
func (l *serverLifecycle) stop(insideCallback bool, fn func(gen *serverGen)) bool {
	if insideCallback {
		return false
	}
	l.mu.Lock()
	for l.phase == serverStarting {
		l.cond.Wait()
	}
	if l.phase == serverStopped {
		l.mu.Unlock()
		return true
	}
	if l.phase == serverStopping {
		done := l.stopDone
		l.mu.Unlock()
		<-done
		return true
	}
	// Running -> Stopping
	l.phase = serverStopping
	done := make(chan struct{})
	l.stopDone = done
	gen := l.gen
	l.mu.Unlock()

	if gen != nil {
		gen.running.Store(false)
		if gen.listener != nil {
			_ = gen.listener.Close()
		}
	}
	fn(gen)

	l.mu.Lock()
	l.gen = nil
	l.phase = serverStopped
	l.stopDone = nil
	close(done)
	l.cond.Broadcast()
	l.mu.Unlock()
	return true
}

// currentGoroutineID 返回当前 goroutine 的编号（仅用于回调内 Stop 的拒绝判定，
// 低频路径）。
func currentGoroutineID() uint64 {
	var buf [64]byte
	n := runtime.Stack(buf[:], false)
	// "goroutine 123 [running]:"
	fields := strings.Fields(string(buf[:n]))
	if len(fields) >= 2 {
		if id, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
			return id
		}
	}
	return 0
}

// inCallback 报告当前调用栈是否位于服务端回调内部。
func (s *serverBase) inCallback() bool {
	if component.IsInsideTaskCallback() {
		return true
	}
	gid := currentGoroutineID()
	s.cbMu.Lock()
	n := s.callbackGIDs[gid]
	s.cbMu.Unlock()
	return n > 0
}

func (s *serverBase) enterCallback() {
	gid := currentGoroutineID()
	if gid == 0 {
		return
	}
	s.cbMu.Lock()
	if s.callbackGIDs == nil {
		s.callbackGIDs = make(map[uint64]int)
	}
	s.callbackGIDs[gid]++
	s.cbMu.Unlock()
}

func (s *serverBase) leaveCallback() {
	gid := currentGoroutineID()
	if gid == 0 {
		return
	}
	s.cbMu.Lock()
	if s.callbackGIDs[gid] <= 1 {
		delete(s.callbackGIDs, gid)
	} else {
		s.callbackGIDs[gid]--
	}
	s.cbMu.Unlock()
}
