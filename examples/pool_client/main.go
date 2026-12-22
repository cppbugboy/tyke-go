// Command pool_client 演示连接池：获取 → 使用 → 归还 → 复用。
//
// # 这个示例想说明什么
//
// 短连接每次都要建连（命名管道/Unix socket 的握手成本不低）。连接池把用过的
// 连接留着，下次 Acquire() 直接复用。
//
// 关键语义：
//
//   - Acquire() 返回的连接**使用完由调用方 Release 归还**（不像 C++ 的
//     PooledConnection 那样析构自动归还——Go 没有确定性的析构时机）；
//   - 池满时 Acquire() 会阻塞等待，直到有连接归还或超时；
//   - IdleTimeoutMs > 0 时，后台会关闭超过阈值且超过 MinIdleConnections 的
//     空闲连接。
//
// # 运行方式
//
//	终端 A： go run ./examples/echo_server -addr tyke_demo_echo
//	终端 B： go run ./examples/pool_client -addr tyke_demo_echo -io 4 -min-idle 1 -idle-ms 30000
package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/cppbugboy/tyke-go/ipc"
)

func main() {
	addr := flag.String("addr", "tyke_demo_echo", "目标服务端 IPC 服务名")
	maxConn := flag.Int("io", 4, "池内连接上限，0 表示不限制")
	minIdle := flag.Int("min-idle", 1, "回收时保留的最小空闲连接数")
	idleMs := flag.Uint("idle-ms", 30000, "空闲回收阈值（毫秒），0 表示不回收")
	flag.Parse()

	// ========================================================================
	// 池配置
	// ========================================================================
	config := ipc.DefaultConnectionPoolConfig()
	config.MaxConnections = *maxConn
	config.MinIdleConnections = *minIdle
	config.IdleTimeoutMs = uint32(*idleMs)
	// ConnectTimeoutMs / RwTimeoutMs / AcquireTimeoutMs 保持默认。

	pool := ipc.NewConnectionPool(*addr, config)
	defer pool.Stop()

	fmt.Printf("[pool] max=%d min_idle=%d idle_timeout=%dms\n", *maxConn, *minIdle, *idleMs)

	// ========================================================================
	// 一次取多条：前几条会新建连接
	// ========================================================================
	const rounds = 3
	connections := make([]*ipc.IPCConnection, 0, rounds)
	for i := 0; i < rounds; i++ {
		conn, err := pool.Acquire()
		if err != nil {
			fmt.Printf("[pool] acquire #%d failed: %s\n", i, err)
			os.Exit(1)
		}
		connections = append(connections, conn)
		fmt.Printf("[pool] acquire #%d ok (idle=%d active=%d)\n",
			i, pool.GetIdleCount(), pool.GetActiveCount())
	}

	// ========================================================================
	// 用池里的连接收发
	// ========================================================================
	if r := connections[0].Write([]byte("pool message"), 5000); !r.HasValue() {
		fmt.Printf("[pool] write failed: %s\n", r.Err)
	}

	var got []byte
	result := connections[0].ReadLoop(func(data []byte) bool {
		got = append([]byte(nil), data...)
		return true
	}, 5000)
	if result.Status() == ipc.ReadLoopStoppedByCallback {
		fmt.Printf("[pool] echo=%q\n", string(got))
	} else {
		fmt.Printf("[pool] read failed: %s\n", result.Err)
	}

	// ========================================================================
	// 归还：调用 Release(conn, reconnect)
	// ========================================================================
	//
	// 第二个参数 shouldReconnect：true 表示归还前先尝试重连（用于断线恢复）。
	// 这里连接是好的，传 false 直接放回空闲表。
	for i, conn := range connections {
		pool.Release(conn, false)
		fmt.Printf("[pool] release #%d (idle=%d active=%d)\n",
			i, pool.GetIdleCount(), pool.GetActiveCount())
	}

	// ========================================================================
	// 再取一次：应当命中刚归还的空闲连接，而不是新建
	// ========================================================================
	conn, err := pool.Acquire()
	if err != nil {
		fmt.Printf("[pool] re-acquire failed: %s\n", err)
		os.Exit(1)
	}
	fmt.Printf("[pool] re-acquire reused an idle connection (idle=%d active=%d)\n",
		pool.GetIdleCount(), pool.GetActiveCount())
	pool.Release(conn, false)

	// ========================================================================
	// 等待空闲回收（仅当 idle-ms > 0）
	// ========================================================================
	if *idleMs > 0 {
		wait := time.Duration(*idleMs) + time.Second
		fmt.Printf("[pool] waiting %s for idle reclamation...\n", wait)
		time.Sleep(wait) // 让清理协程有观察窗口
		fmt.Printf("[pool] idle=%d active=%d\n", pool.GetIdleCount(), pool.GetActiveCount())
	}
}
