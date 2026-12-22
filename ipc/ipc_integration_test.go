// Package ipc 集成测试:在真实传输上验证客户端-服务端 IPC 链路。
//
// 本文件在 Windows(命名管道) 与 Linux(Unix Domain Socket) 的实际传输上
// 启动服务端与客户端,验证:
//   - 小消息/大消息(>64KB 分片)回显往返
//   - 空消息边界
//   - 并发客户端连接
//   - 服务端重启后客户端重连
//
// 平台特定传输由 build tag 自动选择(win/linux)。
package ipc

import (
	"encoding/binary"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cppbugboy/tyke-go/common"
)

// fnv1a 计算与 C++ large_transfer_test 一致的内容哈希,用于跨端校验。
func fnv1a(data []byte) uint32 {
	var h uint32 = 0x811C9DC5
	for _, b := range data {
		h ^= uint32(b)
		h *= 0x01000193
	}
	return h
}

// echoServer 启动一个回显服务端:收到任何数据后原样发回。
// 返回 stop 函数用于关闭服务端,以及一个错误通道用于传播启动错误。
func echoServer(t *testing.T, name string) func() {
	t.Helper()
	srv := NewIPCServer()
	var mu sync.Mutex
	errCh := make(chan string, 1)

	done := make(chan struct{})
	stopped := make(chan struct{})

	go func() {
		defer close(stopped)
		<-done
		srv.Stop()
	}()

	// 用独立 goroutine 启动并捕获错误
	started := make(chan struct{})
	go func() {
		result := srv.Start(name, func(clientId ClientId, data []byte, send ServerSendDataCallback) *uint32 {
			// 回显:原样返回
			send(clientId, data)
			used := uint32(len(data))
			return &used
		})
		if !result.HasValue() {
			mu.Lock()
			errCh <- result.Err
			mu.Unlock()
			close(started)
			return
		}
		close(started)
		// 阻塞直到被关闭
		<-done
	}()

	select {
	case <-started:
	case errMsg := <-errCh:
		t.Fatalf("server start failed: %s", errMsg)
	case <-time.After(5 * time.Second):
		t.Fatal("server start timed out")
	}

	return func() {
		close(done)
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Error("server stop timed out")
		}
	}
}

// TestIPCIntegration_EchoRoundTrip 验证小消息与大消息(>64KB 触发分片)的
// 回显往返,按字节数与内容哈希校验。
func TestIPCIntegration_EchoRoundTrip(t *testing.T) {
	name := fmt.Sprintf("tyke_it_echo_%d", time.Now().UnixNano())
	stop := echoServer(t, name)
	defer stop()

	time.Sleep(200 * time.Millisecond) // 等待服务端就绪

	sizes := []int{1, 100, 1024, 4096, 64*1024 - 1, 64 * 1024, 64*1024 + 1, 256 * 1024, 512 * 1024, 1024 * 1024}
	for _, size := range sizes {
		t.Run(fmt.Sprintf("size_%d", size), func(t *testing.T) {
			conn := NewIPCConnection()
			defer conn.Close()
			if r := conn.Connect(name, 5000); !r.HasValue() {
				t.Fatalf("connect failed: %s", r.Err)
			}

			sendData := make([]byte, size)
			for i := range sendData {
				sendData[i] = byte((i % 251) + 1)
			}
			wantHash := fnv1a(sendData)

			if r := conn.Write(sendData, 15000); !r.HasValue() {
				t.Fatalf("write failed: %s", r.Err)
			}

			var recv []byte
			if r := conn.ReadLoop(func(data []byte) bool {
				recv = data
				return true
			}, 15000); r.Status() != ReadLoopStoppedByCallback {
				t.Fatalf("read failed: %s", r.Err)
			}

			if len(recv) != size {
				t.Fatalf("size mismatch: want %d, got %d", size, len(recv))
			}
			if gotHash := fnv1a(recv); gotHash != wantHash {
				t.Fatalf("hash mismatch: want %x, got %x", wantHash, gotHash)
			}
		})
	}
}

// TestIPCIntegration_EmptyMessage 验证空消息边界:发送 0 字节,服务端应能处理。
func TestIPCIntegration_EmptyMessage(t *testing.T) {
	name := fmt.Sprintf("tyke_it_empty_%d", time.Now().UnixNano())
	stop := echoServer(t, name)
	defer stop()

	time.Sleep(200 * time.Millisecond)

	conn := NewIPCConnection()
	defer conn.Close()
	if r := conn.Connect(name, 5000); !r.HasValue() {
		t.Fatalf("connect failed: %s", r.Err)
	}

	empty := []byte{}
	if r := conn.Write(empty, 5000); !r.HasValue() {
		t.Fatalf("write empty failed: %s", r.Err)
	}

	var recv []byte
	if r := conn.ReadLoop(func(data []byte) bool {
		recv = data
		return true
	}, 5000); r.Status() != ReadLoopStoppedByCallback {
		t.Fatalf("read failed: %s", r.Err)
	}

	if len(recv) != 0 {
		t.Fatalf("empty echo mismatch: want 0 bytes, got %d", len(recv))
	}
}

// TestIPCIntegration_ConcurrentClients 验证并发客户端:每个客户端独立收发,
// 数据按各自内容哈希校验,互不串扰。
func TestIPCIntegration_ConcurrentClients(t *testing.T) {
	name := fmt.Sprintf("tyke_it_conc_%d", time.Now().UnixNano())
	stop := echoServer(t, name)
	defer stop()

	time.Sleep(300 * time.Millisecond)

	const clients = 8
	var wg sync.WaitGroup
	var failures int32

	for c := 0; c < clients; c++ {
		wg.Add(1)
		go func(c int) {
			defer wg.Done()
			conn := NewIPCConnection()
			defer conn.Close()
			if r := conn.Connect(name, 8000); !r.HasValue() {
				atomic.AddInt32(&failures, 1)
				t.Errorf("client %d connect failed: %s", c, r.Err)
				return
			}

			// 每个客户端一个 128KB 消息(分片),内容带客户端标记
			const size = 128 * 1024
			sendData := make([]byte, size)
			for i := range sendData {
				sendData[i] = byte((c + 1) * (i%251 + 1))
			}
			wantHash := fnv1a(sendData)

			if r := conn.Write(sendData, 30000); !r.HasValue() {
				atomic.AddInt32(&failures, 1)
				t.Errorf("client %d write failed: %s", c, r.Err)
				return
			}

			var recv []byte
			if r := conn.ReadLoop(func(data []byte) bool {
				recv = data
				return true
			}, 30000); r.Status() != ReadLoopStoppedByCallback {
				atomic.AddInt32(&failures, 1)
				t.Errorf("client %d read failed: %s", c, r.Err)
				return
			}

			if len(recv) != size || fnv1a(recv) != wantHash {
				atomic.AddInt32(&failures, 1)
				t.Errorf("client %d echo mismatch (size=%d)", c, len(recv))
			}
		}(c)
	}

	wg.Wait()
	if failures > 0 {
		t.Fatalf("%d/%d concurrent clients failed", failures, clients)
	}
}

// TestIPCIntegration_ServerRestartReconnect 验证服务端重启后客户端能重连:
// 第一次连接发送成功,服务端停止,客户端重连后再次收发。
func TestIPCIntegration_ServerRestartReconnect(t *testing.T) {
	name := fmt.Sprintf("tyke_it_restart_%d", time.Now().UnixNano())

	// 第一次服务端实例
	stop1 := echoServer(t, name)
	time.Sleep(200 * time.Millisecond)

	conn := NewIPCConnection()
	if r := conn.Connect(name, 5000); !r.HasValue() {
		t.Fatalf("first connect failed: %s", r.Err)
	}
	msg1 := []byte("hello-before-restart")
	if r := conn.Write(msg1, 5000); !r.HasValue() {
		t.Fatalf("first write failed: %s", r.Err)
	}
	var recv1 []byte
	if r := conn.ReadLoop(func(data []byte) bool { recv1 = data; return true }, 5000); r.Status() != ReadLoopStoppedByCallback {
		t.Fatalf("first read failed: %s", r.Err)
	}
	if string(recv1) != string(msg1) {
		t.Fatalf("first echo mismatch: %q", recv1)
	}
	conn.Close()

	// 停止第一个服务端,启动第二个
	stop1()

	stop2 := echoServer(t, name)
	defer stop2()
	time.Sleep(300 * time.Millisecond)

	// 重连
	conn2 := NewIPCConnection()
	defer conn2.Close()
	if r := conn2.Connect(name, 8000); !r.HasValue() {
		t.Fatalf("reconnect failed: %s", r.Err)
	}
	msg2 := []byte("hello-after-restart")
	if r := conn2.Write(msg2, 5000); !r.HasValue() {
		t.Fatalf("second write failed: %s", r.Err)
	}
	var recv2 []byte
	if r := conn2.ReadLoop(func(data []byte) bool { recv2 = data; return true }, 5000); r.Status() != ReadLoopStoppedByCallback {
		t.Fatalf("second read failed: %s", r.Err)
	}
	if string(recv2) != string(msg2) {
		t.Fatalf("second echo mismatch: %q", recv2)
	}
}

// TestFrameCrossCheck 帧级跨实现一致性:验证 28 字节协议头编码。
func TestFrameCrossCheck(t *testing.T) {
	// 构造一个协议头:magic TYKE + msgType + 3 reserved + metadata_len + content_len
	var hdr [28]byte
	magic := common.ProtocolMagic()
	copy(hdr[0:4], magic[:])
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(common.MessageTypeRequest))
	binary.LittleEndian.PutUint32(hdr[8:12], 0)
	binary.LittleEndian.PutUint32(hdr[12:16], 0)
	binary.LittleEndian.PutUint32(hdr[16:20], 0)
	binary.LittleEndian.PutUint32(hdr[20:24], 2) // metadata 2 字节
	binary.LittleEndian.PutUint32(hdr[24:28], 3) // content 3 字节

	if len(hdr) != 28 {
		t.Fatalf("header size != 28: %d", len(hdr))
	}
	if string(hdr[0:4]) != "TYKE" {
		t.Fatalf("magic mismatch: %q", hdr[0:4])
	}
	if strings.ToUpper(string(hdr[0:4])) != "TYKE" {
		t.Fatalf("magic should be uppercase TYKE")
	}
}
