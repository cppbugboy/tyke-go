// Command go_batch_client 是 Tyke 批量帧（MsgBatch 0x05）跨语言互操作测试客户端。
//
// 构造若干条完整逻辑消息（28B 协议头 + metadata），通过 ipc.IPCClientSendBatch
// 一次批量发送（即发即弃，不等待响应），用于对接 C++/Go 的批量回显服务端。
//
// 用法：
//  1. 启动批量回显服务端（C++: batch_transfer_test.exe cpp-batch-server [服务名]
//     或 Go: go run ./cmd/crosslang_test/go_batch_echo_server.go [服务名]）
//  2. 运行本客户端：
//     go run ./cmd/crosslang_test/go_batch_client.go [服务名]
//
// 覆盖用例：1 条 / 3 条 / 8 条 / 100 条 / 1024 条（MaxBatchCount 上限）。
// 服务端收到 kMsgBatch 帧后逐个回调子消息，日志输出可作为子消息条数的验证依据。
package main

import (
	"fmt"
	"os"
	"time"

	"tyke-go/ipc"
)

// buildLogicMessage 构造一条带合法 28B 协议头的完整逻辑消息。
// [4B magic "TYKE"][4B msg_type=1][12B reserved=0][4B meta_len][4B content_len][meta][content]
func buildLogicMessage(route string, contentSize int) []byte {
	meta := []byte(fmt.Sprintf(`{"route":"%s"}`, route))

	var msg []byte
	msg = append(msg, 'T', 'Y', 'K', 'E')
	msg = append(msg, 0x01, 0x00, 0x00, 0x00) // msg_type = 1（同步请求，LE）
	msg = append(msg, make([]byte, 12)...)    // 12B reserved = 0
	metaLen := uint32(len(meta))
	for i := 0; i < 4; i++ {
		msg = append(msg, byte((metaLen>>(8*i))&0xFF))
	}
	contentLen := uint32(contentSize)
	for i := 0; i < 4; i++ {
		msg = append(msg, byte((contentLen>>(8*i))&0xFF))
	}
	msg = append(msg, meta...)
	for i := 0; i < contentSize; i++ {
		msg = append(msg, byte((i%251)+1))
	}
	return msg
}

func main() {
	serverName := "batch_transfer_test"
	if len(os.Args) > 1 {
		serverName = os.Args[1]
	}

	fmt.Println("========================================")
	fmt.Println("  Tyke 批量帧跨语言传输测试 (Go 客户端)")
	fmt.Println("========================================")
	fmt.Printf("目标批量回显服务端: '%s'\n\n", serverName)

	// 用例：[子消息条数, 每条内容大小]
	type batchCase struct {
		count       int
		contentSize int
	}
	cases := []batchCase{
		{1, 1},    // 单条子消息
		{3, 16},   // 常规 3 条
		{8, 128},  // 8 条
		{100, 4},  // 100 条小消息
		{1024, 8}, // 达到 MaxBatchCount 上限
	}

	passed, failed := 0, 0

	for _, c := range cases {
		batch := make([][]byte, 0, c.count)
		for i := 0; i < c.count; i++ {
			batch = append(batch, buildLogicMessage(fmt.Sprintf("/api/batch/%d", i), c.contentSize))
		}

		fmt.Printf("[跨语言批量] 发送 %d 条子消息 (每条 %d B 内容)...\n", c.count, c.contentSize)

		if r := ipc.IPCClientSendBatch(serverName, batch, 30000); !r.HasValue() {
			fmt.Printf("[跨语言批量] ❌ 批量发送失败: %s\n", r.Err)
			failed++
			continue
		}
		fmt.Printf("[跨语言批量] ✅ 批量发送成功: %d 条\n", c.count)
		passed++
		time.Sleep(200 * time.Millisecond)
	}

	fmt.Println("\n========================================")
	fmt.Printf("  跨语言批量结果: %d/%d 通过\n", passed, passed+failed)
	if failed > 0 {
		fmt.Printf("  失败: %d\n", failed)
	}
	fmt.Println("========================================")

	if failed > 0 {
		os.Exit(1)
	}
}
