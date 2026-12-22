// 发布路径的内容类型回退回归测试。
//
// 背景：Go 侧 PublishHandler 曾把"字符串 → ContentType 枚举"写成
//
//	ctype := common.ContentTypeBinary
//	if ct := common.ParseContentType(contentType); ct >= 0 { ctype = ct }
//
// 而 ParseContentType 的返回值恒为合法枚举（未知值已回落 Text），于是
// `ct >= 0` 永远成立、"未知回退 binary"成为死代码：一条 content_type 为
// "xml" 或空串的发布请求会被 Go 服务端按 text 扇出，被 C++ 服务端按
// binary 扇出——跨语言可见的语义分歧。
//
// 本文件锁住修复后的契约：**未知值与空串一律按 binary 交付**（与 C++ 侧
// data_handler.cpp 的 PublishHandler 严格一致），只有协议允许的三个名字
// 才被原样透传。
package core

import (
	"fmt"
	"testing"
	"time"

	"github.com/cppbugboy/tyke-go/common"
)

// subscribeForPublishTest 在全局订阅表里登记一个订阅者，并在测试结束时摘除。
//
// 全局 PubSub 是进程级单例，因此每个子测试都用唯一的 topic / listener
// 名字，避免与其它测试交叉污染。
func subscribeForPublishTest(t *testing.T, topic, listener string) {
	t.Helper()
	ps := GetGlobalPubSub()
	if !ps.Subscribe(topic, listener, SubscriberNoOwner) {
		t.Fatalf("subscribe setup failed: topic=%q listener=%q", topic, listener)
	}
	t.Cleanup(func() { ps.Unsubscribe(topic, listener) })
}

// TestPublishHandler_ContentTypeFallback 验证扇出事件的 content_type：
// 协议允许的三个名字原样透传，未知值与空串回退 binary（与 C++ 一致）。
func TestPublishHandler_ContentTypeFallback(t *testing.T) {
	cases := []struct {
		name     string
		wireType string
		want     common.ContentType
	}{
		{"known text", "text", common.ContentTypeText},
		{"known json", "json", common.ContentTypeJson},
		{"known binary", "binary", common.ContentTypeBinary},
		// 以下两条是真正的回归点：修复前都会变成 text。
		{"unknown falls back to binary", "xml", common.ContentTypeBinary},
		{"empty falls back to binary", "", common.ContentTypeBinary},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			// 只记录、不做真实 I/O 的传输替身（见 transceiver_test.go）。
			fake := withFakeTransceiver(t)

			unique := time.Now().UnixNano()
			topic := fmt.Sprintf("tyke_ctype_topic_%d", unique)
			listener := fmt.Sprintf("tyke_ctype_listener_%d", unique)
			subscribeForPublishTest(t, topic, listener)

			payload := []byte("payload-" + c.wireType)
			request := NewRequest().
				SetModule("m").
				SetRoute("/topic/publish").
				SetTopic(topic).
				SetContent(common.ContentTypeText, payload)
			// 直接改写线上的 content_type 字符串，模拟"对端发来任意取值"，
			// 这正是解码后 reach 到此处的形态（SDK 自身的 SetContent 只接枚举）。
			request.metadata.SetContentType(c.wireType)

			PublishHandler(request, nil)

			sendCalls, asyncCalls := fake.calls()
			if sendCalls != 0 || asyncCalls != 1 {
				t.Fatalf("event sends: sync=%d async=%d, want sync=0 async=1", sendCalls, asyncCalls)
			}
			if fake.lastServer != listener {
				t.Fatalf("event sent to %q, want listener %q", fake.lastServer, listener)
			}

			event := NewResponse()
			var used uint32
			if !DecodeResponse(fake.lastRequest, event, &used) {
				t.Fatalf("decode event failed (consumed %d of %d bytes)", used, len(fake.lastRequest))
			}
			if event.GetMessageType() != common.MessageTypeEvent {
				t.Fatalf("event msg_type = %d, want %d",
					event.GetMessageType(), common.MessageTypeEvent)
			}
			if event.GetTopic() != topic {
				t.Fatalf("event topic = %q, want %q", event.GetTopic(), topic)
			}
			if event.GetAsyncUUID() != listener {
				t.Fatalf("event async_uuid = %q, want %q", event.GetAsyncUUID(), listener)
			}

			gotType, gotContent := event.GetContent()
			if wantType := common.ContentTypeString(c.want); gotType != wantType {
				t.Fatalf("event content_type = %q, want %q (wire input %q)",
					gotType, wantType, c.wireType)
			}
			if string(gotContent) != string(payload) {
				t.Fatalf("event content = %q, want %q", gotContent, payload)
			}
		})
	}
}

// TestPublishHandler_NoSubscribersIsNoop 验证无订阅者时不发送任何事件，
// 也不因"没有接收方"而报错（即发即弃语义）。
func TestPublishHandler_NoSubscribersIsNoop(t *testing.T) {
	fake := withFakeTransceiver(t)

	request := NewRequest().
		SetModule("m").
		SetRoute("/topic/publish").
		SetTopic(fmt.Sprintf("tyke_ctype_nobody_%d", time.Now().UnixNano())).
		SetContent(common.ContentTypeText, []byte("nobody-listening"))

	PublishHandler(request, nil)

	if sendCalls, asyncCalls := fake.calls(); sendCalls != 0 || asyncCalls != 0 {
		t.Fatalf("event sends: sync=%d async=%d, want 0 and 0", sendCalls, asyncCalls)
	}
}
