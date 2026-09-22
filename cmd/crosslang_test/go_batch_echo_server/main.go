// Command go_batch_echo_server 是 Tyke 批量帧（MsgBatch 0x05）跨语言回显服务端。
//
// 通过 IPCServer 接收客户端数据；服务端对 kMsgBatch 帧逐个拆出子消息并
// 逐个回调（见 ipc_platform_win.go / ipc_platform_linux.go 的 processFrames），
// 日志输出收到每个子消息的大小，可验证批量帧的子消息级分发。
//
// 用法：
//  1. 启动本服务端（默认监听名 "batch_transfer_test"）：
//     go run ./cmd/crosslang_test/go_batch_echo_server.go [服务名]
//  2. 运行批量客户端（C++: batch_transfer_test.exe cpp-batch-client [服务名]
//     或 Go: go run ./cmd/crosslang_test/go_batch_client.go [服务名]）
package main

import (
	"fmt"
	"os"

	"tyke-go/common"
	"tyke-go/component"
	"tyke-go/ipc"
)

func main() {
	serverName := "batch_transfer_test"
	if len(os.Args) > 1 {
		serverName = os.Args[1]
	}

	fmt.Printf("[Go 批量回显服务端] 正在启动，监听名称: '%s'...\n", serverName)

	// IPCServer 在收到帧后通过全局协程池异步执行回调，必须初始化协程池/时间轮。
	component.GetCoroutinePoolInstance().Init(8)
	component.GetTimingWheel().Init()

	srv := ipc.NewIPCServer()

	msgCount := 0
	callback := func(cid ipc.ClientId, data []byte, sendCb ipc.ServerSendDataCallback) *uint32 {
		msgCount++
		fmt.Printf("[Go 批量回显服务端] 收到第 %d 条子消息，大小: %d 字节，正在回显\n", msgCount, len(data))
		sendCb(cid, data)
		used := uint32(len(data))
		return &used
	}

	result := srv.Start(serverName, callback)
	if !result.HasValue() {
		fmt.Fprintf(os.Stderr, "[Go 批量回显服务端] 启动失败: %s\n", result.Err)
		os.Exit(1)
	}

	fmt.Println("[Go 批量回显服务端] 启动成功，按 Ctrl+C 停止")
	common.LogInfo("Go batch echo server is running", "server_name", serverName)

	// 阻塞，直到进程被终止。
	select {}
}
