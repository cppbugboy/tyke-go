package core

import (
	"sync"
	"testing"

	"github.com/cppbugboy/tyke-go/common"
	"github.com/cppbugboy/tyke-go/ipc"
)

// resetEventHandlers 清空全局与按 topic 的处理器，避免用例间互相影响。
func resetEventHandlers() {
	SetGlobalEventHandler(nil)
	eventHandlerMu.Lock()
	eventHandlerReserved := make([]string, 0, len(topicEventHandlers))
	for topic := range topicEventHandlers {
		eventHandlerReserved = append(eventHandlerReserved, topic)
	}
	eventHandlerMu.Unlock()
	for _, topic := range eventHandlerReserved {
		UnsubscribeEventHandler(topic)
	}
}

// encodeEvent 构造一条 kEvent 帧（topic + 内容），用于驱动 DataCallback。
func encodeEvent(t *testing.T, topic string, content []byte) []byte {
	t.Helper()
	event := NewResponse()
	event.SetMessageType(common.MessageTypeEvent).
		SetTopic(topic).
		SetContent(common.ContentTypeText, content)
	payload, err := EncodeResponse(event)
	if err != nil {
		t.Fatalf("encode event failed: %v", err)
	}
	return payload
}

// TestEventHandlerFor_TopicWinsOverGlobal 验证：注册了 topic 专属处理器后，
// 该 topic 只投递给专属处理器，全局处理器不再被调用。
func TestEventHandlerFor_TopicWinsOverGlobal(t *testing.T) {
	resetEventHandlers()
	defer resetEventHandlers()

	var globalCalls, topicCalls int
	SetGlobalEventHandler(func(string, []byte) { globalCalls++ })
	SubscribeEventHandler("orders", func(string, []byte) { topicCalls++ })

	handler := EventHandlerFor("orders")
	if handler == nil {
		t.Fatal("EventHandlerFor(orders) = nil, want topic handler")
	}
	handler("orders", []byte("x"))
	if topicCalls != 1 || globalCalls != 0 {
		t.Fatalf("after topic handler: topicCalls=%d globalCalls=%d, want 1/0", topicCalls, globalCalls)
	}

	// 未注册的 topic 回落到全局处理器。
	fallback := EventHandlerFor("other")
	if fallback == nil {
		t.Fatal("EventHandlerFor(other) = nil, want global fallback")
	}
	fallback("other", []byte("y"))
	if globalCalls != 1 {
		t.Fatalf("global fallback calls = %d, want 1", globalCalls)
	}
}

// TestEventHandlerFor_NoHandlers 验证两者都没注册时返回 nil。
func TestEventHandlerFor_NoHandlers(t *testing.T) {
	resetEventHandlers()
	defer resetEventHandlers()
	if handler := EventHandlerFor("nothing"); handler != nil {
		t.Fatal("EventHandlerFor with no registration should be nil")
	}
}

// TestSubscribeEventHandler_OverwriteAndRemove 验证覆盖注册与注销语义。
func TestSubscribeEventHandler_OverwriteAndRemove(t *testing.T) {
	resetEventHandlers()
	defer resetEventHandlers()

	var first, second int
	SubscribeEventHandler("t", func(string, []byte) { first++ })
	SubscribeEventHandler("t", func(string, []byte) { second++ })

	if handler := EventHandlerFor("t"); handler == nil {
		t.Fatal("EventHandlerFor(t) = nil")
	} else {
		handler("t", nil)
	}
	if first != 0 || second != 1 {
		t.Fatalf("overwrite failed: first=%d second=%d, want 0/1", first, second)
	}

	// handler 为 nil 等价于注销：之后回落到全局处理器（这里没有全局处理器）。
	SubscribeEventHandler("t", nil)
	if handler := EventHandlerFor("t"); handler != nil {
		t.Fatal("SubscribeEventHandler(t, nil) should remove the handler")
	}

	// 重复注销是空操作。
	UnsubscribeEventHandler("t")

	// 空 topic 被忽略，不会 panic / 注册。
	SubscribeEventHandler("", func(string, []byte) {})
	if handler := EventHandlerFor(""); handler != nil {
		t.Fatal("empty topic must not be registered")
	}
}

// TestDataCallback_RoutesEventToTopicHandler 验证端到端：事件帧经 DataCallback
// 解码后投递给 topic 专属处理器，且内容与 topic 正确。
func TestDataCallback_RoutesEventToTopicHandler(t *testing.T) {
	resetEventHandlers()
	defer resetEventHandlers()

	var (
		mu         sync.Mutex
		gotTopic   string
		gotContent []byte
		globalHits int
	)
	SetGlobalEventHandler(func(string, []byte) {
		mu.Lock()
		globalHits++
		mu.Unlock()
	})
	SubscribeEventHandler("/demo/orders", func(topic string, content []byte) {
		mu.Lock()
		gotTopic = topic
		gotContent = append([]byte(nil), content...)
		mu.Unlock()
	})

	payload := encodeEvent(t, "/demo/orders", []byte("hello"))
	used := DataCallback(ipc.ClientId(1), payload, func(ipc.ClientId, []byte) bool { return true })
	if used == nil || *used != uint32(len(payload)) {
		t.Fatalf("DataCallback consumed %v, want %d", used, len(payload))
	}

	mu.Lock()
	defer mu.Unlock()
	if gotTopic != "/demo/orders" {
		t.Fatalf("topic handler got topic %q, want /demo/orders", gotTopic)
	}
	if string(gotContent) != "hello" {
		t.Fatalf("topic handler got content %q, want hello", string(gotContent))
	}
	if globalHits != 0 {
		t.Fatalf("global handler called %d times for a topic with a dedicated handler, want 0", globalHits)
	}
}

// TestDataCallback_UnregisteredTopicFallsBackToGlobal 验证端到端兜底路径。
func TestDataCallback_UnregisteredTopicFallsBackToGlobal(t *testing.T) {
	resetEventHandlers()
	defer resetEventHandlers()

	var (
		mu       sync.Mutex
		gotTopic string
	)
	SetGlobalEventHandler(func(topic string, _ []byte) {
		mu.Lock()
		gotTopic = topic
		mu.Unlock()
	})
	SubscribeEventHandler("other", func(string, []byte) {
		t.Fatal("dedicated handler for an unrelated topic must not be called")
	})

	payload := encodeEvent(t, "/demo/orders", []byte("hello"))
	used := DataCallback(ipc.ClientId(1), payload, func(ipc.ClientId, []byte) bool { return true })
	if used == nil {
		t.Fatal("DataCallback returned nil")
	}

	mu.Lock()
	defer mu.Unlock()
	if gotTopic != "/demo/orders" {
		t.Fatalf("global handler got topic %q, want /demo/orders", gotTopic)
	}
}
