// 协议解析的 fuzz 目标。
//
// 这三个入口直接消费**不可信的线上字节**：解码器、分片重组、批量帧解析。
// 它们的共同要求是"任意输入都不能 panic、不能越界、不能无界分配"。
//
// 运行方式（普通 `go test` 只跑种子语料，不会长时间 fuzz）：
//
//	go test ./ipc ./core -run '^$' -fuzz FuzzParseBatchPayload -fuzztime 30s
//	go test ./ipc -run '^$' -fuzz FuzzFragmentReassembly -fuzztime 30s
//	go test ./core -run '^$' -fuzz FuzzDecodeRequest -fuzztime 30s
package ipc

import (
	"github.com/cppbugboy/tyke-go/protocol"
	"testing"
)

// FuzzParseBatchPayload 验证任意字节都不会让批量帧解析 panic，
// 且解析成功时每条子消息长度字段与实际切片一致。
func FuzzParseBatchPayload(f *testing.F) {
	valid, err := protocol.BuildBatchPayload([][]byte{[]byte("a"), []byte("bc"), []byte("def")})
	if err == nil {
		f.Add(valid)
	}
	f.Add([]byte{})
	f.Add([]byte{0, 0, 0, 0})             // 长度为 0 的子消息
	f.Add([]byte{0xFF, 0xFF, 0xFF, 0xFF}) // 超限长度
	f.Add([]byte{0, 0, 0, 1})             // 截断

	f.Fuzz(func(t *testing.T, data []byte) {
		msgs, err := protocol.ParseBatchPayload(data)
		if err != nil {
			// 失败路径只要求"不 panic"。
			return
		}
		// 成功时所有子消息都非空且长度不超过 1MiB。
		for i, m := range msgs {
			if len(m) == 0 || uint32(len(m)) > protocol.MaxMessageSize {
				t.Fatalf("sub-message %d has invalid size %d", i, len(m))
			}
		}
		// 成功解析后重新构建，语义应当可往返（子消息数不变）。
		if again, buildErr := protocol.BuildBatchPayload(msgs); buildErr == nil {
			roundTrip, parseErr := protocol.ParseBatchPayload(again)
			if parseErr != nil || len(roundTrip) != len(msgs) {
				t.Fatalf("round-trip mismatch: %d -> %d (err=%v)", len(msgs), len(roundTrip), parseErr)
			}
		}
	})
}

// FuzzFragmentReassembly 验证任意分片载荷都不会让重组状态机 panic、
// 越界写或接受非法偏移。
func FuzzFragmentReassembly(f *testing.F) {
	f.Add(protocol.BuildFragmentPayload(8, 0, []byte("abcd")))
	f.Add(protocol.BuildFragmentPayload(1<<20, 0, nil))
	f.Add([]byte{0, 0, 0, 0})                         // totalSize = 0
	f.Add([]byte{0, 0, 0, 2, 0, 0, 0, 9})             // offset > totalSize
	f.Add([]byte{0xFF, 0xFF, 0xFF, 0xFF, 0, 0, 0, 0}) // 超大 totalSize

	f.Fuzz(func(t *testing.T, payload []byte) {
		total, offset, chunk, err := protocol.ParseFragmentHeader(payload)
		if err != nil {
			return
		}
		var reassembly protocol.FragmentReassembly
		reassembly.Reset(total)
		// 只有合法偏移才允许写入；非法偏移必须被拒绝。
		if !reassembly.ValidateOffset(offset, len(chunk)) {
			return
		}
		copy(reassembly.Buffer[offset:], chunk)
		reassembly.Received += uint32(len(chunk))
		// 不变量：已收到字节数永远不超过总大小。
		if reassembly.Received > reassembly.Total {
			t.Fatalf("received %d > total %d", reassembly.Received, reassembly.Total)
		}
	})
}
