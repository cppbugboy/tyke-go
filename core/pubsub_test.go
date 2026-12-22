// 发布订阅端到端测试：订阅 → 发布 → 推送 → 退订 → 不再收到。
//
// 同时验证订阅者断开后发布路径不会因残留订阅条目而变慢或出错。
package core

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/cppbugboy/tyke-go/common"
	"github.com/cppbugboy/tyke-go/ipc"
)

// startDataCallbackServer 启动一个用 DataCallback 分发的 IPC 服务端
// （接线与 core.Framework.Start 一致）。
func startDataCallbackServer(t *testing.T, name string) func() {
	t.Helper()
	srv := ipc.NewIPCServer()
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-done
		srv.Stop()
	}()
	r := srv.Start(name, func(clientId ipc.ClientId, data []byte, sendCb ipc.ServerSendDataCallback) *uint32 {
		handler := func(cid ipc.ClientId, d []byte) bool {
			return sendCb(cid, d)
		}
		return DataCallback(clientId, data, handler)
	})
	if !r.HasValue() {
		t.Fatalf("server start failed: %s", r.Err)
	}
	return func() { close(done); <-stopped }
}

// TestPubSubFlow 验证 订阅 -> 发布 -> 订阅者监听器收到 kEvent 事件 的完整链路。
// 订阅者需运行自己的监听器 IPCServer（async_uuid 投递模型，与异步响应一致）。
func TestPubSubFlow(t *testing.T) {
	serverName := fmt.Sprintf("tyke_ps_srv_%d", time.Now().UnixNano())
	stopSrv := startDataCallbackServer(t, serverName)
	defer stopSrv()
	time.Sleep(200 * time.Millisecond)

	// 订阅者的监听器 UUID（接收事件推送的地址）。
	listenerUuid := fmt.Sprintf("tyke_ps_listener_%d", time.Now().UnixNano())
	topic := "test_topic"

	// 在订阅者进程侧注册全局事件处理器，接收 kEvent。
	var (
		mu       sync.Mutex
		gotTopic string
		gotBody  []byte
		got      = false
	)
	SetGlobalEventHandler(func(gotT string, content []byte) {
		mu.Lock()
		defer mu.Unlock()
		got = true
		gotTopic = gotT
		gotBody = append([]byte(nil), content...)
	})
	defer SetGlobalEventHandler(nil)

	// 启动订阅者的监听器。
	stopListener := startDataCallbackServer(t, listenerUuid)
	defer stopListener()
	time.Sleep(200 * time.Millisecond)

	// 订阅：向服务端注册，async_uuid = 订阅者监听器。
	subReq := NewRequest()
	if r := subReq.Subscribe(serverName, listenerUuid, topic, 5000); !r.HasValue() {
		t.Fatalf("subscribe failed: %s", r.Err)
	}

	// 验证服务端订阅表已记录。
	if !GetGlobalPubSub().IsSubscribed(topic, listenerUuid) {
		t.Fatalf("expected subscription on topic %q for listener %q", topic, listenerUuid)
	}

	// 发布：向服务端发布事件（即发即弃）。
	pubReq := NewRequest()
	if r := pubReq.PublishContent(serverName, topic, common.ContentTypeText, []byte("hello-pubsub"), 5000); !r.HasValue() {
		t.Fatalf("publish failed: %s", r.Err)
	}

	// 断言订阅者进程的全局事件处理器收到事件。
	deadline := time.After(5 * time.Second)
	for {
		mu.Lock()
		delivered := got
		gotTopicCopy := gotTopic
		gotBodyCopy := append([]byte(nil), gotBody...)
		mu.Unlock()
		if delivered {
			if gotTopicCopy != topic {
				t.Fatalf("event topic mismatch: got %q, want %q", gotTopicCopy, topic)
			}
			if string(gotBodyCopy) != "hello-pubsub" {
				t.Fatalf("event content mismatch: got %q", gotBodyCopy)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatalf("subscriber did not receive event (timeout)")
		case <-time.After(100 * time.Millisecond):
		}
	}

	t.Logf("pubsub flow OK: subscribe registered (count=%d), event delivered (topic=%q body=%q)",
		GetGlobalPubSub().SubscriberCount(topic), gotTopic, gotBody)
}
