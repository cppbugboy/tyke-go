// Command stress_client 用多个并发连接同时压测服务端，校验数据不串、不丢。
//
// # 这个示例想说明什么
//
// 每条连接用一个**互不相同的字节模式**（以 clientIndex 为种子），回显回来后
// 逐字节比对。这样既能压出并发问题，也能发现"别的连接的数据串进来"这类
// 串话（一个连接上的服务端派发错误就会立刻暴露）。
//
// 与 pingpong_client 互补：
//
//	pingpong_client  一条连接，验证顺序
//	stress_client    多条连接，验证并发与连接隔离
//
// # 运行方式
//
//	终端 A： go run ./examples/echo_server -addr tyke_demo_echo
//	终端 B： go run ./examples/stress_client -addr tyke_demo_echo -clients 32 -messages 200
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"sync"
	"sync/atomic"

	"github.com/cppbugboy/tyke-go/ipc"
)

// worker 是一条连接的工作循环：连上后反复"发一条、收一条"并逐字节校验。
func worker(addr string, clientIndex, messages int, ok, failed *atomic.Int64) {
	conn := ipc.NewIPCConnection()
	defer conn.Close()
	if r := conn.Connect(addr, 10000); !r.HasValue() {
		// 连不上把这条连接的全部消息记为失败，避免总数对不上时难以定位。
		failed.Add(int64(messages))
		return
	}

	// 每条连接独有模式：第 i 字节 = clientIndex + i。
	payload := make([]byte, 256)
	for i := range payload {
		payload[i] = byte(clientIndex + i)
	}

	for m := 0; m < messages; m++ {
		if r := conn.Write(payload, 10000); !r.HasValue() {
			failed.Add(1)
			continue
		}

		var got []byte
		result := conn.ReadLoop(func(data []byte) bool {
			got = append([]byte(nil), data...)
			return true
		}, 10000)
		if result.Status() != ipc.ReadLoopStoppedByCallback || !bytes.Equal(got, payload) {
			failed.Add(1)
			continue
		}
		ok.Add(1)
	}
}

func main() {
	addr := flag.String("addr", "tyke_demo_echo", "目标服务端 IPC 服务名")
	clients := flag.Int("clients", 32, "并发连接数")
	messages := flag.Int("messages", 200, "每条连接的消息数")
	flag.Parse()

	var ok, failed atomic.Int64
	var wg sync.WaitGroup
	wg.Add(*clients)
	for i := 0; i < *clients; i++ {
		go func(index int) {
			defer wg.Done()
			worker(*addr, index, *messages, &ok, &failed)
		}(i)
	}
	wg.Wait()

	total := int64(*clients * *messages)
	fmt.Printf("[stress] clients=%d messages=%d ok=%d failed=%d\n",
		*clients, *messages, ok.Load(), failed.Load())
	if failed.Load() != 0 || ok.Load() != total {
		os.Exit(1)
	}
}
