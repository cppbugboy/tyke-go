// Command go_stress_client 是跨语言压力测试客户端。
//
// 启动 N 个 goroutine，每个独占一条连接，各自发送 M 条消息并校验回显，
// 用于在真实传输上压 C++ 服务端（或 Go 服务端）。
//
// 输出一行 `STRESS: ...` 便于脚本抓取。
//
// 用法：
//
//	go run ./cmd/crosslang_test/go_stress_client [服务名] [客户端数] [每条消息数]
package main

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"tyke-go/ipc"
)

func atoiOr(s string, def int) int {
	if n, err := strconv.Atoi(s); err == nil && n > 0 {
		return n
	}
	return def
}

func main() {
	serverName := "large_transfer_test"
	if len(os.Args) > 1 {
		serverName = os.Args[1]
	}
	// argv: [0]=程序名 [1]=服务名 [2]=客户端数 [3]=每条消息数
	clients := atoiOr(arg(2), 16)
	perClient := atoiOr(arg(3), 100)

	fmt.Printf("[stress] 目标 '%s'，%d 客户端 x %d 条\n", serverName, clients, perClient)

	var connectFail, writeFail, readFail, mismatch, ok atomic.Int64

	start := time.Now()
	var wg sync.WaitGroup
	wg.Add(clients)

	for c := 0; c < clients; c++ {
		go func(cid int) {
			defer wg.Done()

			conn := ipc.NewIPCConnection()
			defer conn.Close()
			if r := conn.Connect(serverName, 10000); !r.HasValue() {
				connectFail.Add(1)
				return
			}

			// 每个客户端用不同内容，避免"串包"也能通过校验
			payload := bytes.Repeat([]byte{byte(cid%251) + 1}, 256+cid)

			for i := 0; i < perClient; i++ {
				if r := conn.Write(payload, 15000); !r.HasValue() {
					writeFail.Add(1)
					break
				}

				var recv []byte
				got := false
				if r := conn.ReadLoop(func(data []byte) bool {
					recv = append([]byte(nil), data...)
					got = true
					return true
				}, 20000); r.Status() != ipc.ReadLoopStoppedByCallback {
					readFail.Add(1)
					break
				}

				if !got || !bytes.Equal(recv, payload) {
					mismatch.Add(1)
					break
				}
				ok.Add(1)
			}
		}(c)
	}

	wg.Wait()
	elapsed := time.Since(start)

	total := int64(clients * perClient)
	rate := float64(ok.Load()) / elapsed.Seconds()
	fmt.Printf("STRESS: clients=%d per_client=%d total=%d ok=%d connect_fail=%d "+
		"write_fail=%d read_fail=%d mismatch=%d\n",
		clients, perClient, total, ok.Load(), connectFail.Load(),
		writeFail.Load(), readFail.Load(), mismatch.Load())
	fmt.Printf("STRESS: elapsed=%.2fs rate=%.0f msg/s\n", elapsed.Seconds(), rate)

	if ok.Load() != total {
		os.Exit(1)
	}
}

// arg 返回第 n 个位置参数（n 从 1 开始，跳过 argv[0] 程序名）。
func arg(n int) string {
	if len(os.Args) > n {
		return os.Args[n]
	}
	return ""
}
