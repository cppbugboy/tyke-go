// Command crosslang_test 提供 Tyke 跨语言互操作测试套件。
//
// go_large_client 是一个大消息（大数据量传输）测试客户端，用于对接
// C++ 侧 large_transfer_test.cpp 提供的字节回显服务端（cpp-echo-server）。
//
// 用法（配合 C++ 回显服务端）：
//  1. 启动 C++ 回显服务端（默认监听名 "large_transfer_test"）：
//     large_transfer_test.exe cpp-echo-server [服务名]
//  2. 运行本跨语言大消息客户端：
//     go run ./cmd/crosslang_test/go_large_client.go [服务名]
//
// 本客户端通过 Go 的 IPCConnection 发送从 1B 到 1MB 的多种大小数据，
// 对端 C++ 回显服务端原样回显；本端接收并校验字节数与内容哈希，
// 从而验证"跨语言 + 大消息分片/重组"传输端到端正确。
package main

import (
	"fmt"
	"os"
	"time"

	"tyke-go/ipc"
)

// simpleHash 计算与 C++ 侧 large_transfer_test.cpp 一致的 FNV-1a 32 位哈希，
// 用于跨语言校验传输内容的一致性。
func simpleHash(data []byte) uint32 {
	var h uint32 = 0x811C9DC5
	for _, b := range data {
		h ^= uint32(b)
		h *= 0x01000193
	}
	return h
}

func formatSize(size int) string {
	switch {
	case size < 1024:
		return fmt.Sprintf("%d B", size)
	case size < 1024*1024:
		return fmt.Sprintf("%d KB", size/1024)
	default:
		return fmt.Sprintf("%d MB", size/(1024*1024))
	}
}

func main() {
	serverName := "large_transfer_test"
	if len(os.Args) > 1 {
		serverName = os.Args[1]
	}

	fmt.Println("========================================")
	fmt.Println("  Tyke 跨语言大消息传输测试 (Go 客户端)")
	fmt.Println("========================================")
	fmt.Printf("目标 C++ 回显服务端: '%s'\n\n", serverName)

	conn := ipc.NewIPCConnection()
	defer conn.Close()
	cResult := conn.Connect(serverName, 10000)
	if !cResult.HasValue() {
		fmt.Printf("[跨语言] 连接失败: %s\n", cResult.Err)
		os.Exit(1)
	}
	fmt.Println("[跨语言] 连接成功！")
	fmt.Println()

	sizes := []int{
		1, 64, 1024, 4096,
		64*1024 - 1,
		64 * 1024,
		64*1024 + 1,
		128 * 1024,
		256 * 1024,
		512 * 1024,
		768 * 1024,
		1024 * 1024, // 1MB（最大限制）
	}

	passed, failed := 0, 0

	for _, size := range sizes {
		sendData := make([]byte, size)
		for i := range sendData {
			sendData[i] = byte((i % 251) + 1)
		}
		expectedHash := simpleHash(sendData)

		fmt.Printf("[跨语言] 发送 %d 字节 (%s)...\n", size, formatSize(size))

		wrTimeout := uint32(30000)
		rdTimeout := uint32(30000)
		if size >= 1024*1024 {
			wrTimeout = 120000
			rdTimeout = 120000
		}

		wrResult := conn.Write(sendData, wrTimeout)
		if !wrResult.HasValue() {
			fmt.Printf("[跨语言] 写入失败: %s\n", wrResult.Err)
			failed++
			continue
		}

		var receivedData []byte
		rlResult := conn.ReadLoop(func(recv []byte) bool {
			receivedData = recv
			return true
		}, rdTimeout)
		if !rlResult.HasValue() {
			fmt.Printf("[跨语言] 读取失败: %s\n", rlResult.Err)
			failed++
			continue
		}

		ok := true
		if len(receivedData) != size {
			fmt.Printf("[跨语言] 字节数不匹配: 期望 %d，实际 %d\n", size, len(receivedData))
			ok = false
		} else if simpleHash(receivedData) != expectedHash {
			fmt.Printf("[跨语言] 哈希校验失败 (size=%d)\n", size)
			ok = false
		}

		if ok {
			fmt.Printf("[跨语言] 成功: %s (%d 字节)，校验通过\n", formatSize(size), size)
			passed++
		} else {
			failed++
		}
		time.Sleep(200 * time.Millisecond)
	}

	fmt.Println("\n========================================")
	fmt.Printf("  跨语言大消息结果: %d/%d 通过\n", passed, passed+failed)
	if failed > 0 {
		fmt.Printf("  失败: %d\n", failed)
	}
	fmt.Println("========================================")

	if failed > 0 {
		os.Exit(1)
	}
}
