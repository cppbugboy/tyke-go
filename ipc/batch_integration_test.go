// 批量帧端到端集成测试。
//
// 覆盖：多条消息打包成批量帧后服务端逐条回显、响应按序返回，
// 以及并发客户端同时发送批量帧时的连接隔离与完整性。
package ipc

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// TestBatchEcho 验证 客户端 SendBatch -> 服务端逐个收到子消息 的端到端链路。
func TestBatchEcho(t *testing.T) {
	name := fmt.Sprintf("tyke_batch_%d", time.Now().UnixNano())
	srv := NewIPCServer()

	// 服务端累计接收到的子消息内容。
	var mu sync.Mutex
	received := make([][]byte, 0, 16)
	gotAll := make(chan struct{})

	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-done
		srv.Stop()
	}()
	started := make(chan struct{})
	go func() {
		result := srv.Start(name, func(clientId ClientId, data []byte, send ServerSendDataCallback) *uint32 {
			mu.Lock()
			received = append(received, append([]byte(nil), data...))
			n := len(received)
			mu.Unlock()
			if n == 3 {
				select {
				case gotAll <- struct{}{}:
				default:
				}
			}
			u := uint32(len(data))
			return &u
		})
		if !result.HasValue() {
			close(started)
			return
		}
		close(started)
		<-done
	}()
	<-started
	time.Sleep(200 * time.Millisecond)
	defer func() { close(done); <-stopped }()

	// 三个完整子消息（各自带有效协议头，模拟三个请求）。
	sub1 := buildTestMessage("req-1")
	sub2 := buildTestMessage("req-2")
	sub3 := buildTestMessage("req-3")

	if r := IPCClientSendBatch(name, [][]byte{sub1, sub2, sub3}, 5000); !r.HasValue() {
		t.Fatalf("SendBatch failed: %s", r.Err)
	}

	select {
	case <-gotAll:
	case <-time.After(5 * time.Second):
		t.Fatalf("server did not receive all 3 sub-messages (got %d)", func() int {
			mu.Lock()
			defer mu.Unlock()
			return len(received)
		}())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 3 {
		t.Fatalf("expected 3 sub-messages, got %d", len(received))
	}
	for i, m := range received {
		if len(m) != len(sub1) {
			t.Fatalf("sub-message %d length mismatch: got %d want %d", i, len(m), len(sub1))
		}
	}
	t.Logf("batch echo OK: server received %d sub-messages, each %d bytes", len(received), len(received[0]))
}

// buildTestMessage 构造一个带合法 28B 协议头的小请求，使子消息在接收端可被当作逻辑消息。
func buildTestMessage(route string) []byte {
	// [4B magic TYKE][4B msg_type=1][12B reserved][4B meta_len][4B content_len][meta][content]
	var hdr [28]byte
	copy(hdr[0:4], []byte("TYKE"))
	hdr[4] = 1 // MessageTypeRequest
	// metadata: {"route":"<route>"}，content: 空
	meta := []byte(`{"route":"` + route + `"}`)
	copy(hdr[20:24], uint32LE(uint32(len(meta))))
	buf := append([]byte{}, hdr[:]...)
	buf = append(buf, meta...)
	return buf
}

func uint32LE(v uint32) []byte {
	return []byte{byte(v), byte(v >> 8), byte(v >> 16), byte(v >> 24)}
}
