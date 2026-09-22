// Command crosslang_test 提供 Tyke 跨语言互操作测试套件。
//
// go_large_echo_server 是一个大消息（大数据量传输）字节回声服务端，
// 用于对接 C++ 侧 large_transfer_test.cpp 的客户端模式（cpp-client）。
//
// 用法（配合 C++ 大消息测试客户端）：
//  1. 启动本 Go 回声服务端（默认监听名 "large_transfer_test"）：
//     go run ./cmd/crosslang_test/go_large_echo_server.go [服务名]
//  2. 运行 C++ 大消息测试客户端：
//     large_transfer_test.exe cpp-client [服务名]
//
// 本服务端通过 IPCServer 接收客户端原始字节并原样回显，用于验证
// "跨语言 + 大消息分片/重组"传输端到端正确。
package main

import (
	"fmt"
	"os"

	"tyke-go/common"
	"tyke-go/component"
	"tyke-go/ipc"
)

func main() {
	serverName := "large_transfer_test"
	if len(os.Args) > 1 {
		serverName = os.Args[1]
	}

	fmt.Printf("[Go Echo 服务端] 正在启动，监听名称: '%s'...\n", serverName)

	// IPCServer 在收到帧后通过全局协程池异步执行回调。
	// 必须在此初始化协程池/时间轮（等价于 framework.Start 的底层引导），
	// 否则作为回调执行器使用的 CoroutinePool 处于 Idle 状态，
	// Enqueue 直接返回失败，回调永不执行，导致 C++ 客户端等待回显超时。
	component.GetCoroutinePoolInstance().Init(8)
	component.GetTimingWheel().Init()

	srv := ipc.NewIPCServer()

	msgCount := 0
	callback := func(cid ipc.ClientId, data []byte, sendCb ipc.ServerSendDataCallback) *uint32 {
		msgCount++
		fmt.Printf("[Go Echo 服务端] 收到第 %d 条消息，大小: %d 字节，正在回显\n", msgCount, len(data))
		sendCb(cid, data)
		used := uint32(len(data))
		return &used
	}

	result := srv.Start(serverName, callback)
	if !result.HasValue() {
		fmt.Fprintf(os.Stderr, "[Go Echo 服务端] 启动失败: %s\n", result.Err)
		os.Exit(1)
	}

	fmt.Println("[Go Echo 服务端] 启动成功，按 Ctrl+C 停止")
	common.LogInfo("Go echo server is running", "server_name", serverName)

	// 阻塞，直到进程被终止。
	select {}
}
