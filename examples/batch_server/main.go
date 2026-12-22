// Command batch_server 演示批量帧（protocol.MsgBatch）在服务端的处理方式。
//
// # 这个示例想说明什么
//
// 批量帧对**服务端是透明的**：ipc 层收到一整帧后，会按 [4B len][msg]
// 拆成多条消息，再逐条调用数据回调。所以本服务端与 echo_server 几乎一样，
// 唯一区别是日志里多打一个"子消息序号"，方便核对条数与顺序。
//
// 想验证"帧是原子的"：客户端发 8 条，这里就应该看到连续 8 条回调；
// 中途不会出现其他连接的子消息穿插（不同连接之间仍然并行）。
//
// # 运行方式
//
//	终端 A： go run ./examples/batch_server -addr tyke_demo_batch
//	终端 B： go run ./examples/batch_client -addr tyke_demo_batch -count 8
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
	addr := flag.String("addr", "tyke_demo_batch", "IPC 服务名")
	flag.Parse()

	server := ipc.NewIPCServer()

	// ipc 层已经把批量帧拆好，这里收到的每次 data 都是一条完整逻辑消息。
	var messageCount atomic.Int64
	result := server.Start(*addr, func(id ipc.ClientId, data []byte, send ipc.ServerSendDataCallback) *uint32 {
		n := messageCount.Add(1)
		fmt.Printf("[batch_server] sub-message #%d from id=%d size=%d\n", n, id, len(data))
		if send != nil {
			send(id, data)
		}
		consumed := uint32(len(data))
		return &consumed
	})
	if !result.HasValue() {
		fmt.Fprintf(os.Stderr, "start failed: %s\n", result.Err)
		os.Exit(1)
	}

	fmt.Printf("[batch_server] listening on %q\n", *addr)

	exampleutil.WaitForStopSignal()

	server.Stop()
	fmt.Printf("[batch_server] stopped, total sub-messages=%d\n", messageCount.Load())
}
