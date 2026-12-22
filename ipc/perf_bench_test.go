// IPC 回显基准测试。
//
// 覆盖 64B / 4KB / 64KB / 256KB 四种负载的完整往返（建连、发送、服务端回显、
// 客户端接收），同时也作为 `go test -race` 下并发路径的压力用例。
package ipc

import (
	"fmt"
	"testing"
	"time"
)

// 端到端回显延迟与吞吐基准。
//
// 注意:每次 benchmark 使用唯一管道名,避免并行运行的基准互相干扰。
// 单独用 `go test -bench=. -run=NONE ./ipc/` 运行。
func startEchoSrv() (name string, stop func()) {
	name = fmt.Sprintf("tyke_bench_%d", time.Now().UnixNano())
	srv := NewIPCServer()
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
			send(clientId, data)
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
	return name, func() { close(done); <-stopped }
}

// benchEcho 对 size 字节消息做 b.N 次回显往返。
func benchEcho(b *testing.B, name string, size int) {
	conn := NewIPCConnection()
	if r := conn.Connect(name, 8000); !r.HasValue() {
		b.Fatalf("connect failed: %s", r.Err)
	}
	defer conn.Close()

	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	b.SetBytes(int64(size))
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		if r := conn.Write(payload, 30000); !r.HasValue() {
			b.Fatalf("write failed: %s", r.Err)
		}
		if r := conn.ReadLoop(func(data []byte) bool {
			return true
		}, 30000); r.Status() != ReadLoopStoppedByCallback {
			b.Fatalf("read failed: %s", r.Err)
		}
	}
}

func BenchmarkEcho_64B(b *testing.B) {
	name, stop := startEchoSrv()
	defer stop()
	benchEcho(b, name, 64)
}

func BenchmarkEcho_4KB(b *testing.B) {
	name, stop := startEchoSrv()
	defer stop()
	benchEcho(b, name, 4*1024)
}

func BenchmarkEcho_64KB(b *testing.B) {
	name, stop := startEchoSrv()
	defer stop()
	benchEcho(b, name, 64*1024)
}

func BenchmarkEcho_256KB(b *testing.B) {
	name, stop := startEchoSrv()
	defer stop()
	benchEcho(b, name, 256*1024)
}
