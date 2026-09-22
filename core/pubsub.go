// Package core implements the Tyke framework kernel.
//
// This file implements the pub/sub table: a process-wide, thread-safe mapping of
// topic -> subscriber(async_uuid) set. Subscribers are addressed by their
// listener async_uuid and events are pushed via SendAsync.

package core

import (
	"sync"

	"tyke-go/common"
)

// PubSub 维护 topic -> 订阅者(async_uuid) 集合的映射。
// 进程级单例，线程安全。供 DataCallback 处理 Subscribe/Unsubscribe/Publish 消息。
//
// 订阅键为订阅方的监听器 async_uuid（string）：服务端通过 ipc.IPCClientSendAsync
// 向订阅者的 async_uuid 推送 kEvent 消息，与框架既有的异步响应投递模型保持一致。
type PubSub struct {
	mu          sync.RWMutex
	subscribers map[string]map[string]struct{}
}

var (
	pubSubInstance *PubSub
	pubSubOnce     sync.Once
)

// GetGlobalPubSub 返回进程级 PubSub 单例。
func GetGlobalPubSub() *PubSub {
	pubSubOnce.Do(func() {
		pubSubInstance = &PubSub{subscribers: make(map[string]map[string]struct{})}
	})
	return pubSubInstance
}

// Subscribe 将订阅方 asyncUuid 加入 topic 的订阅者集合。topic 或 asyncUuid 为空返回 false。
func (p *PubSub) Subscribe(topic, asyncUuid string) bool {
	if topic == "" || asyncUuid == "" {
		common.LogWarn("PubSub Subscribe with empty topic/async_uuid", "topic", topic, "async_uuid", asyncUuid)
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	subs := p.subscribers[topic]
	if subs == nil {
		subs = make(map[string]struct{})
		p.subscribers[topic] = subs
	}
	subs[asyncUuid] = struct{}{}
	common.LogDebug("PubSub Subscribe", "async_uuid", asyncUuid, "topic", topic)
	return true
}

// Unsubscribe 将订阅方 asyncUuid 从 topic 的订阅者集合移除。
func (p *PubSub) Unsubscribe(topic, asyncUuid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	subs, ok := p.subscribers[topic]
	if !ok {
		return
	}
	delete(subs, asyncUuid)
	if len(subs) == 0 {
		delete(p.subscribers, topic)
	}
	common.LogDebug("PubSub Unsubscribe", "async_uuid", asyncUuid, "topic", topic)
}

// IsSubscribed 判断订阅方 asyncUuid 是否已订阅某主题。线程安全。
func (p *PubSub) IsSubscribed(topic, asyncUuid string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	subs, ok := p.subscribers[topic]
	if !ok {
		return false
	}
	_, ok = subs[asyncUuid]
	return ok
}

// SubscribersOf 返回某主题的全部订阅者 asyncUuid 快照。主题不存在时返回空集合。线程安全。
func (p *PubSub) SubscribersOf(topic string) []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	subs, ok := p.subscribers[topic]
	if !ok {
		return nil
	}
	out := make([]string, 0, len(subs))
	for u := range subs {
		out = append(out, u)
	}
	return out
}

// SubscriberCount 返回某主题的订阅者数量。线程安全。
func (p *PubSub) SubscriberCount(topic string) int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	subs, ok := p.subscribers[topic]
	if !ok {
		return 0
	}
	return len(subs)
}
