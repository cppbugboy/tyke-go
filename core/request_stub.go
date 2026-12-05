// Package core 实现 Tyke 框架内核。
//
// 本文件管理请求存根条目：以消息 UUID 为键的待处理异步回调 (funcEntry) 和
// Future (futureEntry)。提供了数据处理器和时间轮使用的添加/设置/执行/清理操作。
package core

import (
	"sync"
	"time"

	"tyke-go/common"
)

// StubOwner 标识存根条目的归属者
//
// 用 ipc.ClientId 的底层类型而不是直接引用 ipc 包：request_stub 属于 core 层，
// 反过来依赖 ipc 会形成 core -> ipc -> core 的循环。0 表示"无归属"，
// 行为与引入归属概念之前完全一致。
type StubOwner = uint64

// NoOwner 表示该条目不属于任何连接（进程级全局条目）。
const NoOwner StubOwner = 0

// futureEntry 跟踪一个等待中的 Future 响应通道。
type futureEntry struct {
	ch        chan *Response
	createdAt time.Time
	timeoutMs uint32
	// owner 是该条目归属的连接NoOwner 表示不参与按连接回收。
	owner StubOwner
}

// funcEntry 跟踪一个等待中的异步回调函数。
type funcEntry struct {
	fn        func(*Response)
	createdAt time.Time
	timeoutMs uint32
	// owner 语义同 futureEntry.owner。
	owner StubOwner
}

var (
	uuidFutureMap   = make(map[string]futureEntry)
	uuidFutureMapMu sync.Mutex
	uuidFuncMap     = make(map[string]funcEntry)
	uuidFuncMapMu   sync.Mutex
)

// RequestStubAddFuture 为指定的消息 UUID 注册一个 Future 通道。
// 过期清理统一由 framework 的周期扫描任务（RequestStubCleanupExpiredFutures）驱动，
// 不再为每个条目单独注册时间轮任务
func RequestStubAddFuture(uuid string, ch chan *Response, timeoutMs uint32) {
	RequestStubAddFutureWithOwner(uuid, ch, timeoutMs, NoOwner)
}

// RequestStubAddFutureWithOwner 与 RequestStubAddFuture 相同，但显式声明归属者
//
// 有归属的条目在连接断开时可被 RequestStubDeleteByOwner 一次性回收，
// 不必等 30s 超时——这对"客户端崩溃后服务端清理它的 pending"是必需的。
func RequestStubAddFutureWithOwner(uuid string, ch chan *Response, timeoutMs uint32, owner StubOwner) {
	uuidFutureMapMu.Lock()
	uuidFutureMap[uuid] = futureEntry{ch: ch, createdAt: time.Now(), timeoutMs: timeoutMs, owner: owner}
	uuidFutureMapMu.Unlock()
	common.LogDebug("Future entry added", "uuid", uuid, "timeout", timeoutMs, "owner", owner)
}

// RequestStubSetFuture 通过在其通道上发送响应来解析等待中的 Future。
func RequestStubSetFuture(response *Response) {
	var extractedCh chan *Response
	found := false

	uuidFutureMapMu.Lock()
	if entry, ok := uuidFutureMap[response.GetMsgUUID()]; ok {
		extractedCh = entry.ch
		delete(uuidFutureMap, response.GetMsgUUID())
		found = true
		common.LogDebug("Future result set", "uuid", response.GetMsgUUID())
	} else {
		common.LogWarn("Future entry not found for response", "uuid", response.GetMsgUUID())
	}
	uuidFutureMapMu.Unlock()

	if found {
		select {
		case extractedCh <- response:
		default:
			// 通道已满：消费者已超时退出，响应无处投递，丢弃。
			common.LogWarn("Future channel full, dropping response", "uuid", response.GetMsgUUID())
		}
	}
}

// RequestStubAddFunc 为指定的消息 UUID 注册一个回调函数。
// 过期清理统一由 framework 的周期扫描任务（RequestStubCleanupExpiredFuncs）驱动
func RequestStubAddFunc(uuid string, fn func(*Response), timeoutMs uint32) {
	RequestStubAddFuncWithOwner(uuid, fn, timeoutMs, NoOwner)
}

// RequestStubAddFuncWithOwner 与 RequestStubAddFunc 相同，但显式声明归属者
func RequestStubAddFuncWithOwner(uuid string, fn func(*Response), timeoutMs uint32, owner StubOwner) {
	uuidFuncMapMu.Lock()
	uuidFuncMap[uuid] = funcEntry{fn: fn, createdAt: time.Now(), timeoutMs: timeoutMs, owner: owner}
	uuidFuncMapMu.Unlock()
	common.LogDebug("Callback entry added", "uuid", uuid, "timeout", timeoutMs, "owner", owner)
}

// safeInvokeStub 执行用户注册的回调，并把 panic 收敛在本函数内。
func safeInvokeStub(fn func(*Response), response *Response, context string) {
	defer func() {
		if r := recover(); r != nil {
			common.LogError("Stub callback panicked", "context", context,
				"msg_uuid", response.GetMsgUUID(), "panic", r)
		}
	}()
	fn(response)
}

func RequestStubExecFunc(response *Response) {
	var extractedFn func(*Response)
	found := false

	uuidFuncMapMu.Lock()
	if entry, ok := uuidFuncMap[response.GetMsgUUID()]; ok {
		extractedFn = entry.fn
		delete(uuidFuncMap, response.GetMsgUUID())
		found = true
	} else {
		common.LogWarn("Callback entry not found for response", "uuid", response.GetMsgUUID())
	}
	uuidFuncMapMu.Unlock()

	if found {
		common.LogDebug("Executing callback for response", "uuid", response.GetMsgUUID())
		safeInvokeStub(extractedFn, response, "exec_func")
	}
}

// RequestStubDeleteFunc 强制删除指定的回调条目（不执行回调）。
// 供发送失败等路径清理已注册但不会再收到响应的条目使用。
func RequestStubDeleteFunc(uuid string) {
	uuidFuncMapMu.Lock()
	delete(uuidFuncMap, uuid)
	uuidFuncMapMu.Unlock()
}

// RequestStubDeleteFuture 强制删除指定的 Future 条目。
// 供发送失败等路径清理已注册但不会再收到响应的条目使用。
func RequestStubDeleteFuture(uuid string) {
	uuidFutureMapMu.Lock()
	delete(uuidFutureMap, uuid)
	uuidFutureMapMu.Unlock()
}

// RequestStubCleanupExpiredFuture 通过在其通道上发送超时响应
// 来清理过期的 Future。
func RequestStubCleanupExpiredFuture(uuid string) {
	var extractedCh chan *Response
	found := false

	uuidFutureMapMu.Lock()
	if entry, ok := uuidFutureMap[uuid]; ok {
		// 仅当条目仍确实过期时才删除：扫描与删除之间可能被
		// RequestStubSetFuture 新设同 UUID 条目（超时竞态），重查过期性
		// 可避免误删一条刚注册的条目。
		if time.Since(entry.createdAt) >= time.Duration(entry.timeoutMs)*time.Millisecond {
			extractedCh = entry.ch
			delete(uuidFutureMap, uuid)
			found = true
			common.LogWarn("Expired future cleaned up", "uuid", uuid)
		} else {
			common.LogDebug("Future entry refreshed after scan, skipping cleanup", "uuid", uuid)
		}
	}
	uuidFutureMapMu.Unlock()

	if found {
		timeoutResp := NewResponse()
		timeoutResp.SetMsgUUID(uuid)
		timeoutResp.SetResult(int(common.StatusTimeout), "future timeout")
		select {
		case extractedCh <- timeoutResp:
		default:
			common.LogWarn("Future channel full on timeout, dropping", "uuid", uuid)
		}
	}
}

// RequestStubCleanupExpiredFunc 通过用超时响应调用回调函数
// 来清理过期的回调。
func RequestStubCleanupExpiredFunc(uuid string) {
	var extractedFn func(*Response)
	found := false

	uuidFuncMapMu.Lock()
	if entry, ok := uuidFuncMap[uuid]; ok {
		// 同上:重查条目是否仍过期,避免误删扫描后新注册的同 UUID 条目
		if time.Since(entry.createdAt) >= time.Duration(entry.timeoutMs)*time.Millisecond {
			extractedFn = entry.fn
			delete(uuidFuncMap, uuid)
			found = true
			common.LogWarn("Expired func cleaned up, notifying with timeout", "uuid", uuid)
		} else {
			common.LogDebug("Func entry refreshed after scan, skipping cleanup", "uuid", uuid)
		}
	}
	uuidFuncMapMu.Unlock()

	if found {
		timeoutResp := NewResponse()
		timeoutResp.SetMsgUUID(uuid)
		timeoutResp.SetResult(int(common.StatusTimeout), "func callback timeout")
		safeInvokeStub(extractedFn, timeoutResp, "cleanup_expired_func")
	}
}

func RequestStubCleanupExpiredFutures() {
	now := time.Now()
	var expired []string

	// 仍保持两阶段：先收集候选，再逐个清理。每个候选在
	// RequestStubCleanupExpiredFuture 内仍会重查 map（若期间已被新响应
	// 解析/被 SetFuture 消费则自然跳过），因此扫描与删除之间若条目已被消费，
	// 清理操作只会发现条目已不存在而安全跳过，不会误删新条目。
	uuidFutureMapMu.Lock()
	for uuid, entry := range uuidFutureMap {
		if now.Sub(entry.createdAt) >= time.Duration(entry.timeoutMs)*time.Millisecond {
			expired = append(expired, uuid)
		}
	}
	uuidFutureMapMu.Unlock()

	for _, uuid := range expired {
		RequestStubCleanupExpiredFuture(uuid)
	}
}

// RequestStubCleanupExpiredFuncs 扫描所有回调条目并清理过期的条目。
func RequestStubCleanupExpiredFuncs() {
	now := time.Now()
	var expired []string

	uuidFuncMapMu.Lock()
	for uuid, entry := range uuidFuncMap {
		if now.Sub(entry.createdAt) >= time.Duration(entry.timeoutMs)*time.Millisecond {
			expired = append(expired, uuid)
		}
	}
	uuidFuncMapMu.Unlock()

	for _, uuid := range expired {
		RequestStubCleanupExpiredFunc(uuid)
	}
}

// RequestStubDeleteByOwner 回收某个连接名下的全部存根条目
//
// 语义与 C++ 侧 tyke::stub::DeleteByOwner 严格一致：
//   - Future 条目：以 StatusPeerDisconnected 的响应写入通道，唤醒等待方。
//     这一点是关键——若直接删除通道，等待方会永远阻塞在 <-ch 上；
//   - 回调条目：直接删除（它没有"等待方"，通知一个回调说明对端已断
//     反而会让上层误以为收到业务响应）。
//
// 收集候选与删除分两次持锁：删除动作里会向通道发送，持锁发送可能与
// 消费者形成锁序问题，因此在锁外完成。
func RequestStubDeleteByOwner(owner StubOwner) (deleted int) {
	if owner == NoOwner {
		// NoOwner 的条目不属于任何连接，按连接回收不应波及它们。
		return 0
	}

	var futureUUIDs []string
	var futureChans []chan *Response

	uuidFutureMapMu.Lock()
	for uuid, entry := range uuidFutureMap {
		if entry.owner == owner {
			futureUUIDs = append(futureUUIDs, uuid)
			futureChans = append(futureChans, entry.ch)
			delete(uuidFutureMap, uuid)
		}
	}
	uuidFutureMapMu.Unlock()

	for i, ch := range futureChans {
		resp := NewResponse()
		resp.SetMsgUUID(futureUUIDs[i])
		resp.SetResult(int(common.StatusPeerDisconnected), "peer disconnected")
		select {
		case ch <- resp:
		default:
			common.LogWarn("Future channel full on owner cleanup, dropping", "uuid", futureUUIDs[i])
		}
	}

	var funcUUIDs []string
	uuidFuncMapMu.Lock()
	for uuid, entry := range uuidFuncMap {
		if entry.owner == owner {
			funcUUIDs = append(funcUUIDs, uuid)
			delete(uuidFuncMap, uuid)
		}
	}
	uuidFuncMapMu.Unlock()

	deleted = len(futureChans) + len(funcUUIDs)
	if deleted > 0 {
		common.LogInfo("Stub entries reclaimed by owner",
			"owner", owner, "futures", len(futureChans), "funcs", len(funcUUIDs))
	}
	return deleted
}

// RequestStubPendingCount 返回当前存根条目总数
func RequestStubPendingCount() int {
	uuidFutureMapMu.Lock()
	n := len(uuidFutureMap)
	uuidFutureMapMu.Unlock()

	uuidFuncMapMu.Lock()
	n += len(uuidFuncMap)
	uuidFuncMapMu.Unlock()
	return n
}

// RequestStubPendingCountByOwner 返回某个归属者名下的存根条目数
func RequestStubPendingCountByOwner(owner StubOwner) int {
	uuidFutureMapMu.Lock()
	n := 0
	for _, entry := range uuidFutureMap {
		if entry.owner == owner {
			n++
		}
	}
	uuidFutureMapMu.Unlock()

	uuidFuncMapMu.Lock()
	for _, entry := range uuidFuncMap {
		if entry.owner == owner {
			n++
		}
	}
	uuidFuncMapMu.Unlock()
	return n
}

// RequestStubExecFuncOrSetFuture 依次尝试在回调表和 Future 表中
// 匹配响应的 UUID。如果找到匹配则返回 true。
// 在响应路由器没有匹配路由时作为回退方案使用。
func RequestStubExecFuncOrSetFuture(response *Response) (matched bool) {
	uuid := response.GetMsgUUID()

	uuidFuncMapMu.Lock()
	if entry, ok := uuidFuncMap[uuid]; ok {
		extractedFn := entry.fn
		delete(uuidFuncMap, uuid)
		uuidFuncMapMu.Unlock()

		common.LogDebug("Executing fallback func for response", "uuid", uuid)
		safeInvokeStub(extractedFn, response, "exec_func_or_set_future")
		return true
	}
	uuidFuncMapMu.Unlock()

	uuidFutureMapMu.Lock()
	if entry, ok := uuidFutureMap[uuid]; ok {
		extractedCh := entry.ch
		delete(uuidFutureMap, uuid)
		uuidFutureMapMu.Unlock()

		common.LogDebug("Setting fallback future for response", "uuid", uuid)
		select {
		case extractedCh <- response:
		default:
			// 通道已满：消费者已超时退出，响应无处投递，丢弃。
			common.LogWarn("Fallback future channel full, dropping response", "uuid", uuid)
		}
		return true
	}
	uuidFutureMapMu.Unlock()

	return false
}
