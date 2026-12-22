// Command batch_client 把多条完整消息拼成一条批量帧发送。
//
// # 这个示例想说明什么
//
// 每次 Write 都是一次系统调用 + 一次帧封装。要发很多条小消息时，用批量帧
// 把它们装进**一帧**，接收端会按 [4B len][msg] 逐条拆开并逐条回调——
// 语义上与分开发送完全一致，但系统调用次数少一个数量级。
//
// 关键约束（来自 PROTOCOL.md §8）：
//   - 单帧最多 1024 条子消息；
//   - 整帧载荷不超过 1 MiB（所以"1024 条 × 每条 1 MiB"是非法组合）。
//
// 框架在发送前会做这两项校验，超限直接返回错误，不会发出半套消息。
//
// # 运行方式
//
//	终端 A： go run ./examples/batch_server -addr tyke_demo_batch
//	终端 B： go run ./examples/batch_client -addr tyke_demo_batch -count 8
package main

import (
	"encoding/binary"
	"flag"
	"fmt"
	"os"

	"github.com/cppbugboy/tyke-go/common"
	"github.com/cppbugboy/tyke-go/core"
	"github.com/cppbugboy/tyke-go/ipc"
)

// buildMessage 构造一条带 28B 协议头的完整逻辑消息。
//
// 批量帧里的每条子消息都必须是**完整逻辑消息**（而不是裸内容），
// 因为接收端拆开后直接交给数据回调解析。
func buildMessage(route string, contentSize int) ([]byte, error) {
	content := make([]byte, contentSize)
	for i := range content {
		content[i] = byte(i%251) + 1
	}
	request := core.NewRequest().
		SetMessageType(common.MessageTypeRequest).
		SetRoute(route).
		SetContent(common.ContentTypeText, content)
	return core.EncodeRequest(request)
}

// verifyHeader 检查一条逻辑消息的协议头与长度字段是否自洽（示例里的防御性校验）。
func verifyHeader(msg []byte) bool {
	if len(msg) < common.ProtocolHeaderSize {
		return false
	}
	if string(msg[0:4]) != "TYKE" {
		return false
	}
	metaLen := binary.LittleEndian.Uint32(msg[20:24])
	contentLen := binary.LittleEndian.Uint32(msg[24:28])
	total := common.ProtocolHeaderSize + int(metaLen) + int(contentLen)
	return total == len(msg)
}

func main() {
	addr := flag.String("addr", "tyke_demo_batch", "目标服务端 IPC 服务名")
	count := flag.Int("count", 8, "子消息条数（1..1024）")
	flag.Parse()

	if *count < 1 || *count > common.MaxBatchCount {
		fmt.Fprintf(os.Stderr, "count must be in 1..%d\n", common.MaxBatchCount)
		os.Exit(2)
	}

	// ========================================================================
	// 1. 构造 N 条完整逻辑消息
	// ========================================================================
	messages := make([][]byte, 0, *count)
	for i := 0; i < *count; i++ {
		msg, err := buildMessage(fmt.Sprintf("/api/batch/%d", i), 16)
		if err != nil {
			fmt.Fprintf(os.Stderr, "encode message %d failed: %v\n", i, err)
			os.Exit(1)
		}
		if !verifyHeader(msg) {
			fmt.Fprintf(os.Stderr, "message %d header invalid\n", i)
			os.Exit(1)
		}
		messages = append(messages, msg)
	}

	// ========================================================================
	// 2. 一次调用发出整帧
	// ========================================================================
	//
	// IPCClientSendBatch 内部会：校验条数与总长 → 拼成 [4B len][msg]... 载荷 →
	// 用一条短连接发出。整帧要么全部到达、要么整帧被拒绝（不会只到一半）。
	if result := ipc.IPCClientSendBatch(*addr, messages, 10000); !result.HasValue() {
		fmt.Printf("[batch_client] send failed: %s\n", result.Err)
		os.Exit(1)
	}
	fmt.Printf("[batch_client] sent %d sub-messages in one batch frame\n", len(messages))
}
