// Package core implements the Tyke framework kernel.
//
// This file implements the pub/sub table: a process-wide, thread-safe mapping of
// topic -> subscriber(async_uuid) set. Subscribers are addressed by their
// listener async_uuid and events are pushed via SendAsync.

package core

import (
	"sync"
	"sync/atomic"

	"github.com/cppbugboy/tyke-go/common"
)

// SubscriberOwner 是订阅者归属的连接标识。
type SubscriberOwner = uint64

// SubscriberNoOwner 表示"进程级订阅、不随任何连接断开回收"的哨兵值。
//
// 与 stub 包的 NoOwner 同值（0）但不同名：两者都是"无归属"哨兵，语义一致，
// 但分属不同子系统，共用标识符会让"改一个影响另一个"变得可能。
const SubscriberNoOwner SubscriberOwner = 0

// subscriberSet 是某主题的订阅者集合（不可变快照）。
//
// 写路径整体替换（复制 + 修改 + 换指针），读路径只取指针，因此
// SubscribersOf 在锁内只做一次指针读取，遍历在锁外。
type subscriberSet struct {
	members map[string]struct{}
	// flat 是 members 的键快照，供 SubscribersOf 做 O(n) 拷贝时直接用。
	flat []string
}

func newSubscriberSet() *subscriberSet {
	return &subscriberSet{members: make(map[string]struct{})}
}

// with 返回一个"加入 u 后"的新集合（不修改自身）。
func (s *subscriberSet) with(u string) *subscriberSet {
	next := &subscriberSet{
		members: make(map[string]struct{}, len(s.members)+1),
		flat:    make([]string, 0, len(s.members)+1),
	}
	for k := range s.members {
		next.members[k] = struct{}{}
		next.flat = append(next.flat, k)
	}
	if _, ok := next.members[u]; !ok {
		next.members[u] = struct{}{}
		next.flat = append(next.flat, u)
	}
	return next
}

// without 返回一个"移除指定成员后"的新集合（不修改自身）。
func (s *subscriberSet) without(victims map[string]struct{}) *subscriberSet {
	next := &subscriberSet{
		members: make(map[string]struct{}, len(s.members)),
		flat:    make([]string, 0, len(s.members)),
	}
	for k := range s.members {
		if _, drop := victims[k]; drop {
			continue
		}
		next.members[k] = struct{}{}
		next.flat = append(next.flat, k)
	}
	return next
}

func (s *subscriberSet) has(u string) bool {
	_, ok := s.members[u]
	return ok
}

func (s *subscriberSet) size() int { return len(s.members) }

// topicSlot 让读路径完全无锁：SubscribersOf 只做一次 atomic.Load。
type topicSlot struct {
	ptr atomic.Pointer[subscriberSet]
}

// PubSub 维护 topic -> 订阅者(async_uuid) 集合的映射。
// 进程级单例，线程安全。供 DataCallback 处理 Subscribe/Unsubscribe/Publish 消息。
//
// # 订阅归属
//
// 每个订阅都必须声明归属连接（SubscriberOwner）。这样连接断开时可以调
// UnsubscribeAll 一次性回收该连接的全部订阅。
//
// 若订阅不绑定到任何连接（进程级订阅，例如某个常驻服务自订阅一个主题），
// 传 SubscriberNoOwner 显式声明——这个值不会被 UnsubscribeAll 清理。归属是必填参数
// 而不是默认值，因为它决定"连接断开时这条订阅会不会被回收"，属于必须由
// 调用方想清楚的语义，不该由默认值代劳。
//
// # 快照语义
type PubSub struct {
	mu sync.Mutex
	// topics 的读路径走 atomic.Pointer，写路径持 mu。
	topics map[string]*topicSlot
	// owner 记录 async_uuid -> 归属连接，用于按连接批量清理。
	owner map[string]SubscriberOwner
	// controlOwnerClosed 记录"被标记为短命控制连接"的 owner
	// 这些连接关闭时，其名下的订阅会转为进程级订阅而不是删除。
	controlOwnerClosed map[SubscriberOwner]struct{}
}

// MarkOwnerClosed 标记某个 owner 对应的连接是"用完即弃的控制连接"
//
// 断连回调先调用本方法再调用 UnsubscribeAll，即可让订阅转为进程级。
func (p *PubSub) MarkOwnerClosed(owner SubscriberOwner) {
	if owner == SubscriberNoOwner {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.controlOwnerClosed == nil {
		p.controlOwnerClosed = make(map[SubscriberOwner]struct{})
	}
	p.controlOwnerClosed[owner] = struct{}{}
}

var (
	pubSubInstance *PubSub
	pubSubOnce     sync.Once
)

// GetGlobalPubSub 返回进程级 PubSub 单例。
func GetGlobalPubSub() *PubSub {
	pubSubOnce.Do(func() {
		pubSubInstance = &PubSub{
			topics: make(map[string]*topicSlot),
			owner:  make(map[string]SubscriberOwner),
		}
	})
	return pubSubInstance
}

// Subscribe 将订阅方 asyncUuid 加入 topic 的订阅者集合。
//
// owner 是必填参数：连接内的订阅传该连接的 ClientId，进程级订阅传 NoOwner。
// topic 或 asyncUuid 为空返回 false。
func (p *PubSub) Subscribe(topic, asyncUuid string, owner SubscriberOwner) bool {
	if topic == "" || asyncUuid == "" {
		common.LogWarn("PubSub Subscribe with empty topic/async_uuid", "topic", topic, "async_uuid", asyncUuid)
		return false
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	slot := p.topics[topic]
	if slot == nil {
		slot = &topicSlot{}
		slot.ptr.Store(newSubscriberSet())
		p.topics[topic] = slot
	}
	cur := slot.ptr.Load()
	if !cur.has(asyncUuid) {
		slot.ptr.Store(cur.with(asyncUuid))
	}
	// 归属无论如何都更新（重连后可能复用同一个监听器地址）。
	p.owner[asyncUuid] = owner

	common.LogDebug("PubSub Subscribe", "async_uuid", asyncUuid, "topic", topic, "owner", owner)
	return true
}

// Unsubscribe 将订阅方 asyncUuid 从 topic 的订阅者集合移除。
func (p *PubSub) Unsubscribe(topic, asyncUuid string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	slot := p.topics[topic]
	if slot == nil {
		return
	}
	cur := slot.ptr.Load()
	if !cur.has(asyncUuid) {
		return
	}
	victims := map[string]struct{}{asyncUuid: {}}
	next := cur.without(victims)
	if next.size() == 0 {
		delete(p.topics, topic)
	} else {
		slot.ptr.Store(next)
	}
	if !p.hasSubscriberLocked(asyncUuid) {
		delete(p.owner, asyncUuid)
	}
	common.LogDebug("PubSub Unsubscribe", "async_uuid", asyncUuid, "topic", topic)
}

// hasSubscriberLocked 判断 asyncUuid 是否仍订阅着任意主题。
// 调用方必须持有 p.mu。仅在取消订阅时调用，主题数量通常很小。
func (p *PubSub) hasSubscriberLocked(asyncUuid string) bool {
	for _, slot := range p.topics {
		if slot.ptr.Load().has(asyncUuid) {
			return true
		}
	}
	return false
}

// UnsubscribeAll 清理某个连接的全部订阅，返回被清理的订阅条数。
//
// 由 Framework 的断连回调调用。owner 传 SubscriberNoOwner 是空操作——否则会把所有
// 进程级订阅一次性清掉。
//
// 若该 owner 之前被 MarkOwnerClosed 标记过（说明它是一条"用完即弃的
// 控制连接"，见 MarkOwnerClosed 的说明），名下订阅会被**转为进程级**
// （owner 改为 SubscriberNoOwner）而不是删除。
func (p *PubSub) UnsubscribeAll(owner SubscriberOwner) int {
	if owner == SubscriberNoOwner {
		return 0
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if _, isControl := p.controlOwnerClosed[owner]; isControl {
		delete(p.controlOwnerClosed, owner)
		kept := 0
		for asyncUuid, o := range p.owner {
			if o == owner {
				p.owner[asyncUuid] = SubscriberNoOwner
				kept++
			}
		}
		if kept > 0 {
			common.LogInfo("PubSub: control connection closed, subscriptions promoted to process-level",
				"owner", owner, "subscriptions", kept)
		}
		return 0
	}

	victims := make(map[string]struct{}, 8)
	for asyncUuid, o := range p.owner {
		if o == owner {
			victims[asyncUuid] = struct{}{}
		}
	}
	if len(victims) == 0 {
		return 0
	}

	removed := 0
	for topic, slot := range p.topics {
		cur := slot.ptr.Load()
		touched := false
		for v := range victims {
			if cur.has(v) {
				touched = true
				break
			}
		}
		if !touched {
			continue
		}
		before := cur.size()
		next := cur.without(victims)
		removed += before - next.size()
		if next.size() == 0 {
			delete(p.topics, topic)
		} else {
			slot.ptr.Store(next)
		}
	}
	for v := range victims {
		delete(p.owner, v)
	}

	common.LogInfo("PubSub UnsubscribeAll",
		"owner", owner, "subscribers", len(victims), "topic_entries", removed)
	return removed
}

// IsSubscribed 判断订阅方 asyncUuid 是否已订阅某主题。线程安全，无锁读。
func (p *PubSub) IsSubscribed(topic, asyncUuid string) bool {
	p.mu.Lock()
	slot := p.topics[topic]
	p.mu.Unlock()
	if slot == nil {
		return false
	}
	return slot.ptr.Load().has(asyncUuid)
}

// SubscribersOf 返回某主题的全部订阅者 asyncUuid 快照。主题不存在时返回 nil。
//
// 锁内只做一次 atomic.Load（O(1)），返回的是快照副本，调用方可安全遍历。
func (p *PubSub) SubscribersOf(topic string) []string {
	p.mu.Lock()
	slot := p.topics[topic]
	p.mu.Unlock()
	if slot == nil {
		return nil
	}
	cur := slot.ptr.Load()
	out := make([]string, len(cur.flat))
	copy(out, cur.flat)
	return out
}

// SubscriberCount 返回某主题的订阅者数量。线程安全。
func (p *PubSub) SubscriberCount(topic string) int {
	p.mu.Lock()
	slot := p.topics[topic]
	p.mu.Unlock()
	if slot == nil {
		return 0
	}
	return slot.ptr.Load().size()
}
