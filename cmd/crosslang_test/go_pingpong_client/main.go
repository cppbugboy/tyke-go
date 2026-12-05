// Command go_pingpong_client 是跨语言保序回显压测客户端。
//
// 在**一条**长连接上连续发送 N 条带序号的字节，逐条等待回显并比对内容与
// 序号，用它验证：
//   - C++ 服务端（或 Go 服务端）对同一连接严格保序；
//   - 跨语言边界上不会出现"序列号错位"这种静默错误。
//
// 用法：
//
//	go run ./cmd/crosslang_test/go_pingpong_client [服务名] [条数]
package main

import (
	"bytes"
	"fmt"
	"os"
	"strconv"

	"tyke-go/ipc"
)

func main() {
	serverName := "large_transfer_test"
	if len(os.Args) > 1 {
		serverName = os.Args[1]
	}
	rounds := 1000
	if len(os.Args) > 2 {
		if n, err := strconv.Atoi(os.Args[2]); err == nil {
			rounds = n
		}
	}

	fmt.Printf("[pingpong] 目标 '%s'，%d 条\n", serverName, rounds)

	conn := ipc.NewIPCConnection()
	defer conn.Close()
	if r := conn.Connect(serverName, 10000); !r.HasValue() {
		fmt.Printf("[pingpong] 连接失败: %s\n", r.Err)
		os.Exit(1)
	}

	passed, failed := 0, 0
	for i := 0; i < rounds; i++ {
		// 内容 = 8 字节大端序号 + 填充，便于定位错位的是哪一条
		send := bytes.Repeat([]byte{byte(i%251) + 1}, 64)
		seq := []byte{
			byte(i >> 24), byte(i >> 16), byte(i >> 8), byte(i),
		}
		copy(send, seq)

		if r := conn.Write(send, 10000); !r.HasValue() {
			fmt.Printf("[pingpong] 第 %d 条写入失败: %s\n", i, r.Err)
			failed++
			break
		}

		var recv []byte
		got := false
		if r := conn.ReadLoop(func(data []byte) bool {
			recv = append([]byte(nil), data...)
			got = true
			return true
		}, 15000); r.Status() != ipc.ReadLoopStoppedByCallback {
			fmt.Printf("[pingpong] 第 %d 条读取失败: %s\n", i, r.Err)
			failed++
			break
		}

		if !got || !bytes.Equal(recv, send) {
			fmt.Printf("[pingpong] 第 %d 条内容不匹配 (recv=%d err)\n", i, len(recv))
			failed++
			// 内容错位后继续跑没有意义，直接退出
			break
		}
		passed++
	}

	fmt.Printf("  跨语言保序结果: %d/%d 通过\n", passed, passed+failed)
	if failed > 0 {
		os.Exit(1)
	}
}
