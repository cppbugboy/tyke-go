// Command echo_server 是 ipc 层最小回显服务端（不经过 Framework）。
//
// # 这个示例想说明什么
//
// 如果不需要路由/编解码/异步响应这些"高层能力"，可以只用 ipc 层：
// 它只认字节，收到一段就回调一次，适合做自定义协议的基座。
//
// 演示点：
//
//  1. IPCServer 的 Start/Stop 与 ServerOptions（连接数上限）。
//  2. 三个回调：连接建立 / 连接断开 / 对端身份（pid/uid/gid）。
//  3. 数据回调如何在同一条连接上"原样回发"（ServerSendDataCallback）。
//  4. Ctrl+C 后按正常顺序 Stop。
//
// # 运行方式
//
//	终端 A： go run ./examples/echo_server -addr tyke_demo_echo
//	终端 B： go run ./examples/echo_client -addr tyke_demo_echo -mode long
//
// 注意：ipc 层不做编解码，发送/接收的都是**原始字节**。要让 tyke 与对端
// 解释这些字节（msg_uuid、路由、状态码），请改用 Framework（见 server 示例）。
package main

import (
	"flag"
	"fmt"
	"os"
	"sync/atomic"

	"github.com/cppbugboy/tyke-go/examples/internal/exampleutil"
	"github.com/cppbugboy/tyke-go/ipc"
)

func main() {
	addr := flag.String("addr", "tyke_demo_echo", "IPC 服务名")
	maxConn := flag.Int("max-conn", 64, "最大并发连接数，0 表示不限制")
	transport := flag.String("transport", "auto", "Windows 传输后端：auto|afunix|pipe（Linux 固定 epoll 套接字）")
	flag.Parse()

	if err := selectTransport(*transport); err != nil {
		fmt.Fprintf(os.Stderr, "transport: %v\n", err)
		os.Exit(2)
	}
	fmt.Printf("[echo_server] transport=%s\n", transportName())

	// ========================================================================
	// 服务端参数
	// ========================================================================
	server := ipc.NewIPCServer()
	options := ipc.DefaultServerOptions()
	options.MaxConnections = *maxConn
	// 其余字段保持默认：每连接待派发 4096 条 / 64MB、待写 4MB、读块 64KB。
	// 0 表示"不限制"——示例里千万不要把整份 ServerOptions 写成 0，
	// 那会关闭全部背压保护。
	server.SetOptions(options)

	// ========================================================================
	// 生命周期回调（都可选）
	// ========================================================================
	server.SetConnectedCallback(func(id ipc.ClientId) {
		fmt.Printf("[echo_server] connected id=%d\n", id)
	})
	server.SetDisconnectedCallback(func(id ipc.ClientId) {
		// 连接销毁后触发（含服务端自身 Stop 关闭存量连接）。
		fmt.Printf("[echo_server] disconnected id=%d\n", id)
	})
	server.SetCredentialsCallback(func(id ipc.ClientId, creds ipc.PeerCredentials) {
		// Linux: SO_PEERCRED；Windows: GetNamedPipeClientProcessId。
		// tyke 不做认证，是否据此放行由业务决定。
		fmt.Printf("[echo_server] credentials id=%d pid=%d uid=%d gid=%d\n",
			id, creds.Pid, creds.Uid, creds.Gid)
	})

	// ========================================================================
	// 数据回调：收到一段字节 → 原样发回
	// ========================================================================
	//
	// 返回值是"本条消息消费了多少字节"：
	//   - 返回指针且值为完整长度：处理完一条消息；
	//   - 返回 0：整段丢弃；
	//   - 返回 nil：数据不完整，等下一批字节再拼。
	// ipc 层拿到的是**已经完整的一条逻辑消息**，所以这里直接全消费。
	//
	// 数据回调会被多个连接的派发协程并发调用，计数用原子量。
	var messageCount atomic.Int64
	result := server.Start(*addr, func(id ipc.ClientId, data []byte, send ipc.ServerSendDataCallback) *uint32 {
		n := messageCount.Add(1)
		fmt.Printf("[echo_server] #%d from id=%d size=%d\n", n, id, len(data))
		if send != nil {
			// send 失败通常意味着对端已断开，示例里忽略即可。
			send(id, data)
		}
		consumed := uint32(len(data))
		return &consumed
	})
	if !result.HasValue() {
		fmt.Fprintf(os.Stderr, "start failed: %s\n", result.Err)
		os.Exit(1)
	}

	fmt.Printf("[echo_server] listening on %q (max_conn=%d)\n", *addr, *maxConn)

	exampleutil.WaitForStopSignal()

	// Stop 会关闭监听并断开所有存量连接（每个连接都会触发一次断开回调）。
	server.Stop()
	fmt.Printf("[echo_server] stopped, served %d messages\n", messageCount.Load())
}
