// Command pingpong_client 在一条长连接上连续发送带序号的字节并校验回显。
//
// # 这个示例想说明什么
//
// tyke 的每条连接内部是**串行派发**的：同一连接上的消息按到达顺序进业务
// 回调，不同连接之间才并行。本示例用序号 + 内容校验来证明这一点——
// 任意一条回显错位或丢失都会让计数对不上。
//
// 与 stress_client 正好互补：
//
//	pingpong_client  一条连接，验证**顺序**
//	stress_client    多条连接，验证**并发与隔离**
//
// # 运行方式
//
//	终端 A： go run ./examples/echo_server -addr tyke_demo_echo
//	终端 B： go run ./examples/pingpong_client -addr tyke_demo_echo -count 1000
package main

import (
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
	"os"

	"github.com/cppbugboy/tyke-go/ipc"
)

func main() {
	addr := flag.String("addr", "tyke_demo_echo", "目标服务端 IPC 服务名")
	count := flag.Int("count", 1000, "往返条数")
	flag.Parse()

	conn := ipc.NewIPCConnection()
	defer conn.Close()
	if r := conn.Connect(*addr, 10000); !r.HasValue() {
		fmt.Printf("[pingpong] connect failed: %s\n", r.Err)
		os.Exit(1)
	}

	passed := 0
	for i := 0; i < *count; i++ {
		// 载荷 = [4B 大端序号][填充字节]，填充内容也依赖序号，双重校验。
		payload := make([]byte, 64)
		binary.BigEndian.PutUint32(payload[0:4], uint32(i))
		for j := 4; j < len(payload); j++ {
			payload[j] = byte(i + j)
		}

		if r := conn.Write(payload, 5000); !r.HasValue() {
			fmt.Printf("[pingpong] write #%d failed: %s\n", i, r.Err)
			break
		}

		var got []byte
		result := conn.ReadLoop(func(data []byte) bool {
			got = append([]byte(nil), data...)
			return true
		}, 5000)
		if result.Status() != ipc.ReadLoopStoppedByCallback {
			fmt.Printf("[pingpong] read #%d failed: %s (%s)\n", i, result.Status(), result.Err)
			break
		}
		if !bytes.Equal(got, payload) {
			fmt.Printf("[pingpong] mismatch at #%d (got seq=%d)\n", i, binary.BigEndian.Uint32(got[0:4]))
			break
		}
		passed++
	}

	fmt.Printf("[pingpong] verified %d/%d\n", passed, *count)
	if passed != *count {
		os.Exit(1)
	}
}
