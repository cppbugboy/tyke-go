// Command echo_client 是 echo_server 的配对客户端：同一条连接收发的三种用法。
//
// # 这个示例想说明什么
//
// ipc 层客户端只有三个原语：
//
//	Connect(name, timeout)  建立连接
//	Write(bytes, timeout)   发一段字节（超过 64 KiB 自动分片）
//	ReadLoop(cb, timeout)   读，直到回调返回 true 或出错/超时
//
// 三种用法：
//
//	long   一条连接连续收发 N 条 —— 最接近真实的长连接 RPC
//	short  每条消息独占一条连接  —— 请求少、偶尔用一次时更简单
//	large  覆盖分片边界（<64KB / =64KB / >64KB / 1MB）—— 验证自动分片与重组
//
// # 运行方式
//
//	终端 A： go run ./examples/echo_server -addr tyke_demo_echo
//	终端 B： go run ./examples/echo_client -addr tyke_demo_echo -mode long -count 20
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"

	"github.com/cppbugboy/tyke-go/ipc"
)

// roundTrip 在一条连接上做一次"发一条、收一条"。
//
// ReadLoop 的回调返回 true 表示"读到想要的就停"；回调收到的参数是该次
// 读到的**完整逻辑消息**（分片已重组、批量已拆分）。
func roundTrip(conn *ipc.IPCConnection, payload []byte) ([]byte, error) {
	if r := conn.Write(payload, 5000); !r.HasValue() {
		return nil, fmt.Errorf("write: %s", r.Err)
	}

	var received []byte
	result := conn.ReadLoop(func(data []byte) bool {
		// data 的生命周期只到回调返回，需要保留时自己拷贝一份。
		received = append([]byte(nil), data...)
		return true // 拿到一条就结束本次 ReadLoop
	}, 5000)
	if result.Status() != ipc.ReadLoopStoppedByCallback {
		// 用 Status() 区分结束原因，不要用错误串做匹配。
		return nil, fmt.Errorf("read: %s (%s)", result.Status(), result.Err)
	}
	return received, nil
}

// makePayload 生成 size 字节可校验内容（第 i 字节 = i % 251 + 1，永不为 0）。
func makePayload(size int) []byte {
	out := make([]byte, size)
	for i := range out {
		out[i] = byte(i%251) + 1
	}
	return out
}

// ============================================================================
// long：一条连接连续收发
// ============================================================================
func runLong(addr string, count int) int {
	fmt.Printf("[long] one connection, %d messages\n", count)

	conn := ipc.NewIPCConnection()
	defer conn.Close()
	if r := conn.Connect(addr, 5000); !r.HasValue() {
		fmt.Printf("[long] connect failed: %s\n", r.Err)
		return 1
	}

	passed := 0
	for i := 0; i < count; i++ {
		payload := []byte(fmt.Sprintf("long-%d", i))
		got, err := roundTrip(conn, payload)
		if err != nil {
			fmt.Printf("[long] #%d failed: %v\n", i, err)
			continue
		}
		if bytes.Equal(got, payload) {
			passed++
		}
	}
	fmt.Printf("[long] verified %d/%d\n", passed, count)
	if passed != count {
		return 1
	}
	return 0
}

// ============================================================================
// short：每条消息独占连接
// ============================================================================
func runShort(addr string, count int) int {
	fmt.Printf("[short] one connection per message, %d messages\n", count)
	passed := 0
	for i := 0; i < count; i++ {
		conn := ipc.NewIPCConnection()
		if r := conn.Connect(addr, 5000); r.HasValue() {
			payload := []byte(fmt.Sprintf("short-%d", i))
			if got, err := roundTrip(conn, payload); err == nil && bytes.Equal(got, payload) {
				passed++
			}
		}
		conn.Close()
	}
	fmt.Printf("[short] verified %d/%d\n", passed, count)
	if passed != count {
		return 1
	}
	return 0
}

// ============================================================================
// large：覆盖分片边界
// ============================================================================
//
// 协议规定单帧载荷上限 1 MiB、分片块 64 KiB。这里特意选了边界值：
// 64K-1 / 64K / 64K+1 走不同的分片路径，1 MiB 是上限本身。
func runLarge(addr string) int {
	sizes := []int{1, 1024, 64*1024 - 1, 64 * 1024, 64*1024 + 1, 256 * 1024, 1024 * 1024}

	conn := ipc.NewIPCConnection()
	defer conn.Close()
	if r := conn.Connect(addr, 10000); !r.HasValue() {
		fmt.Printf("[large] connect failed: %s\n", r.Err)
		return 1
	}

	passed := 0
	for _, size := range sizes {
		payload := makePayload(size)
		got, err := roundTrip(conn, payload)
		if err != nil {
			fmt.Printf("[large] size=%d failed: %v\n", size, err)
			continue
		}
		if bytes.Equal(got, payload) {
			passed++
			fmt.Printf("[large] size=%d ok\n", size)
		} else {
			fmt.Printf("[large] size=%d mismatch (%d bytes back)\n", size, len(got))
		}
	}
	fmt.Printf("[large] verified %d/%d\n", passed, len(sizes))
	if passed != len(sizes) {
		return 1
	}
	return 0
}

func main() {
	addr := flag.String("addr", "tyke_demo_echo", "目标服务端 IPC 服务名")
	mode := flag.String("mode", "long", "long | short | large")
	count := flag.Int("count", 20, "long/short 模式的消息条数")
	transport := flag.String("transport", "auto", "Windows 传输后端：auto|afunix|pipe（Linux 固定 epoll 套接字）")
	flag.Parse()

	if err := selectTransport(*transport); err != nil {
		fmt.Fprintf(os.Stderr, "transport: %v\n", err)
		os.Exit(2)
	}
	fmt.Printf("[echo_client] transport=%s\n", transportName())

	var code int
	switch *mode {
	case "long":
		code = runLong(*addr, *count)
	case "short":
		code = runShort(*addr, *count)
	case "large":
		code = runLarge(*addr)
	default:
		fmt.Fprintf(os.Stderr, "unknown mode %q (expected long|short|large)\n", *mode)
		code = 2
	}
	os.Exit(code)
}
