// Package ipc 提供进程间通信层。
//
// 本文件定义了 ConnectionPool，一个按服务器 UUID 管理可重用 IPC 连接的池，
// 具备空闲清理、连接数限制和获取/释放生命周期管理。
package ipc

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cppbugboy/tyke-go/common"
)

// ConnectionPoolConfig 保存 ConnectionPool 的配置参数。
type ConnectionPoolConfig struct {
	MaxConnections     int
	MinIdleConnections int
	IdleTimeoutMs      uint32
	ConnectTimeoutMs   uint32
	RwTimeoutMs        uint32
	AcquireTimeoutMs   uint32
}

// DefaultConnectionPoolConfig 返回一个具有合理默认值的 ConnectionPoolConfig。
func DefaultConnectionPoolConfig() ConnectionPoolConfig {
	return ConnectionPoolConfig{
		MaxConnections:     IPCDefaultMaxConnections,
		MinIdleConnections: 1,
		IdleTimeoutMs:      IPCDefaultIdleTimeoutMs,
		ConnectTimeoutMs:   IPCDefaultTimeoutMs,
		RwTimeoutMs:        IPCDefaultTimeoutMs,
		AcquireTimeoutMs:   3000,
	}
}

// ConnectionPool 管理单个服务器 UUID 的可重用 IPC 连接池。
// 支持延迟创建、空闲超时清理以及可配置的最大/最小连接数。
type ConnectionPool struct {
	serverUuid string
	config     ConnectionPoolConfig
	idle       []*IPCConnection
	active     int32
	// total 是 idle + active 的总数，即"已占用或已空闲的连接数"。
	total            int32
	mu               sync.Mutex
	available        chan struct{}
	stopCh           chan struct{}
	wg               sync.WaitGroup
	createConnection func() *IPCConnection
	stopped          atomic.Bool
}

// NewConnectionPool 为指定的服务器 UUID 创建一个新的 ConnectionPool。
func NewConnectionPool(serverUuid string, config ConnectionPoolConfig) *ConnectionPool {
	p := &ConnectionPool{
		serverUuid: serverUuid,
		config:     config,
		stopCh:     make(chan struct{}),
		available:  make(chan struct{}, 1),
	}
	p.createConnection = p.defaultCreateConnection

	if config.IdleTimeoutMs > 0 {
		p.wg.Add(1)
		go p.cleanupLoop()
	}

	common.LogInfo("Connection pool created", "server_uuid", serverUuid, "max", config.MaxConnections,
		"min_idle", config.MinIdleConnections, "idle_timeout_ms", config.IdleTimeoutMs)
	return p
}

// Acquire 从池中获取一个连接，可以是空闲的或新建的连接。
// 如果池已达容量上限且没有可用连接，则带超时阻塞等待。
// 连接池错误的哨兵值，供调用方用 errors.Is 判定。
//
// Acquire 返回的是 error 接口（不是 Result[T]），所以用哨兵错误而不是
// TransportErrorCode：Go 的惯用做法是 errors.Is/errors.As。
var (
	// ErrPoolStopped 池已停止。
	ErrPoolStopped = errors.New("connection pool is stopped")
	// ErrPoolExhausted 池已耗尽（达到上限且取连接超时）。
	ErrPoolExhausted = errors.New("connection pool exhausted")
	// ErrPoolCreateFailed 建连失败（池内连接无法建立）。
	ErrPoolCreateFailed = errors.New("connection pool failed to create connection")
)

func (p *ConnectionPool) Acquire() (*IPCConnection, error) {
	p.mu.Lock()

	if p.stopped.Load() {
		p.mu.Unlock()
		return nil, fmt.Errorf("%w, server=%s", ErrPoolStopped, p.serverUuid)
	}

	if conn := p.takeIdleLocked(); conn != nil {
		atomic.AddInt32(&p.active, 1)
		conn.UpdateLastUsedTime()
		idleSnapshot := len(p.idle)
		p.mu.Unlock()
		common.LogDebug("Acquired idle connection from pool", "server", p.serverUuid,
			"idle", idleSnapshot, "active", atomic.LoadInt32(&p.active))
		return conn, nil
	}

	// MaxConnections == 0 表示"不限制"，与 C++ 侧
	// `if (max_connections == 0 || total < max_connections)` 对齐。
	//
	// 口径与 C++ 一致：比较的是 total（idle + active），而不是只有 active。
	canCreate := p.config.MaxConnections == 0 ||
		int(atomic.LoadInt32(&p.total)) < p.config.MaxConnections
	if canCreate {
		atomic.AddInt32(&p.active, 1)
		atomic.AddInt32(&p.total, 1)
	}
	// 锁内取空闲数用于日志,避免解锁后无锁读 len(p.idle) 的数据竞争
	idleSnapshot := len(p.idle)
	p.mu.Unlock()

	if canCreate {
		conn := p.createConnection()
		if conn != nil {
			common.LogDebug("Created new connection in pool", "server", p.serverUuid,
				"idle", idleSnapshot, "active", atomic.LoadInt32(&p.active))
			return conn, nil
		}
		atomic.AddInt32(&p.active, -1)
		atomic.AddInt32(&p.total, -1)
		// 通知一个等待者重试，避免其只能等到 AcquireTimeout 超时
		select {
		case p.available <- struct{}{}:
		default:
		}
		return nil, fmt.Errorf("%w, server=%s", ErrPoolCreateFailed, p.serverUuid)
	}

	timer := time.NewTimer(time.Duration(p.config.AcquireTimeoutMs) * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case <-p.available:
			if p.stopped.Load() {
				return nil, fmt.Errorf("%w, server=%s", ErrPoolStopped, p.serverUuid)
			}
		case <-timer.C:
			return nil, fmt.Errorf("%w, server=%s", ErrPoolExhausted, p.serverUuid)
		case <-p.stopCh:
			return nil, fmt.Errorf("%w, server=%s", ErrPoolStopped, p.serverUuid)
		}

		p.mu.Lock()
		if p.stopped.Load() {
			p.mu.Unlock()
			return nil, fmt.Errorf("%w, server=%s", ErrPoolStopped, p.serverUuid)
		}

		if conn := p.takeIdleLocked(); conn != nil {
			atomic.AddInt32(&p.active, 1)
			conn.UpdateLastUsedTime()
			p.mu.Unlock()
			return conn, nil
		}

		// 这里也必须处理 MaxConnections == 0，且口径与首轮一致（total 而非 active）。
		canCreateAgain := p.config.MaxConnections == 0 ||
			int(atomic.LoadInt32(&p.total)) < p.config.MaxConnections
		if canCreateAgain {
			atomic.AddInt32(&p.active, 1)
			atomic.AddInt32(&p.total, 1)
			p.mu.Unlock()
			conn := p.createConnection()
			if conn != nil {
				return conn, nil
			}
			atomic.AddInt32(&p.active, -1)
			atomic.AddInt32(&p.total, -1)
			// 创建失败，通知其他等待者重试
			select {
			case p.available <- struct{}{}:
			default:
			}
			return nil, fmt.Errorf("%w, server=%s", ErrPoolCreateFailed, p.serverUuid)
		}

		p.mu.Unlock()
	}
}

// takeIdleLocked 在持锁状态下从 idle 尾部取出一个有效连接；
// 取出过程中发现的所有失效连接就地销毁并同步 total。
// 没有可用连接时返回 nil。
func (p *ConnectionPool) takeIdleLocked() *IPCConnection {
	for len(p.idle) > 0 {
		conn := p.takeIdleOneLocked()
		if conn != nil {
			return conn
		}
	}
	return nil
}

// takeIdleOneLocked 从 idle 尾部取一条连接：有效则返回（已从 idle 摘除），
// 无效则关闭、递减 total 并返回 nil。调用方须持有 p.mu。
//
// 必须递减 total：idle 连接已经计入 total，销毁后若不回收名额，
// canCreate/canCreateAgain 会永远判定为"已满"，池在无连接可用的假象下超时。
func (p *ConnectionPool) takeIdleOneLocked() *IPCConnection {
	if len(p.idle) == 0 {
		return nil
	}
	conn := p.idle[len(p.idle)-1]
	p.idle = p.idle[:len(p.idle)-1]

	if conn.IsValid() {
		return conn
	}
	common.LogWarn("Idle connection invalid, destroying", "server", p.serverUuid)
	conn.Close()
	atomic.AddInt32(&p.total, -1)
	return nil
}

// Release 将连接归还到池中。如果 shouldReconnect 为 true 或连接无效，
// 则直接关闭连接而不是将其归还到空闲列表。
func (p *ConnectionPool) Release(conn *IPCConnection, shouldReconnect bool) {
	if conn == nil {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.stopped.Load() {
		conn.Close()
		atomic.AddInt32(&p.active, -1)
		atomic.AddInt32(&p.total, -1)
		return
	}

	if shouldReconnect || !conn.IsValid() {
		common.LogWarn("Releasing broken connection", "server", p.serverUuid)
		conn.Close()
		// 连接被销毁：total（idle + active）同步递减；归还到 idle 的连接仍计入 total。
		atomic.AddInt32(&p.total, -1)
	} else {
		conn.UpdateLastUsedTime()
		p.idle = append(p.idle, conn)
		common.LogDebug("Released connection to pool", "server", p.serverUuid,
			"idle", len(p.idle), "active", atomic.LoadInt32(&p.active)-1)
	}

	atomic.AddInt32(&p.active, -1)
	select {
	case p.available <- struct{}{}:
	default:
	}
}

// GetIdleCount 返回当前空闲连接数（并发安全）。
func (p *ConnectionPool) GetIdleCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.idle)
}

// GetActiveCount 返回当前被借出的连接数（并发安全）。
func (p *ConnectionPool) GetActiveCount() int {
	return int(atomic.LoadInt32(&p.active))
}

// GetServerUuid 返回连接池对应的服务端 UUID。
func (p *ConnectionPool) GetServerUuid() string {
	return p.serverUuid
}

// Stop 关闭连接池，停止清理循环，并关闭所有空闲连接。
func (p *ConnectionPool) Stop() {
	if !p.stopped.CompareAndSwap(false, true) {
		return
	}

	close(p.stopCh)
	select {
	case p.available <- struct{}{}:
	default:
	}
	p.wg.Wait()

	p.mu.Lock()
	defer p.mu.Unlock()
	for _, conn := range p.idle {
		conn.Close()
	}
	atomic.AddInt32(&p.total, -int32(len(p.idle)))
	p.idle = nil
	// 不重置 active：活跃连接仍可能被调用方持有，由其 Release 时自然递减。
	// 强置为 0 会导致后续 Release 让 active 变为负数。

	common.LogInfo("Connection pool stopped", "server_uuid", p.serverUuid)
}

func (p *ConnectionPool) defaultCreateConnection() *IPCConnection {
	conn := NewIPCConnection()
	// 与 C++ 侧 ConnectionPool::CreateConnection 一致：用 config.ConnectTimeoutMs
	// 建连、用 config.RwTimeoutMs 作为后续 I/O 的默认超时。
	conn.SetRWTimeout(p.config.RwTimeoutMs)
	result := conn.Connect(p.serverUuid, p.config.ConnectTimeoutMs)
	if !result.HasValue() {
		common.LogError("Failed to connect new connection", "server", p.serverUuid, "error", result.Err)
		conn.Close()
		return nil
	}
	common.LogDebug("Created and connected new connection", "server", p.serverUuid)
	return conn
}

func (p *ConnectionPool) cleanupLoop() {
	defer p.wg.Done()

	interval := time.Duration(p.config.IdleTimeoutMs) * time.Millisecond / 2
	if interval < time.Second {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-p.stopCh:
			return
		case <-ticker.C:
			p.cleanupIdleConnections()
		}
	}
}

func (p *ConnectionPool) cleanupIdleConnections() {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	timeout := time.Duration(p.config.IdleTimeoutMs) * time.Millisecond

	i := 0
	for i < len(p.idle) {
		conn := p.idle[i]
		shouldRemove := false

		elapsed := now.Sub(conn.GetLastUsedTime())
		if elapsed > timeout {
			shouldRemove = true
			common.LogDebug("Idle connection timeout, removing", "server", p.serverUuid)
		}

		if !conn.IsValid() {
			shouldRemove = true
			common.LogDebug("Idle connection invalid, removing", "server", p.serverUuid)
		}

		remaining := len(p.idle) + int(atomic.LoadInt32(&p.active))
		if shouldRemove && remaining <= p.config.MinIdleConnections {
			i++
			continue
		}

		if shouldRemove {
			conn.Close()
			p.idle = append(p.idle[:i], p.idle[i+1:]...)
			atomic.AddInt32(&p.total, -1)
		} else {
			i++
		}
	}
}
