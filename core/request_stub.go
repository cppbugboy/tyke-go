// Package core 实现 Tyke 框架内核。
//
// 本文件管理请求存根条目：以消息 UUID 为键的待处理异步回调 (funcEntry) 和
// Future (futureEntry)。提供了数据处理器和时间轮使用的添加/设置/执行/清理操作。
package core

import (
	"sync"
	"time"

	"github.com/cppbugboy/tyke-go/common"
)

// StubOwner 标识存根条目的归属者
//
// 用 ipc.ClientId 的底层类型而不是直接引用 ipc 包：request_stub 属于 core 层，
// 反过来依赖 ipc 会形成 core -> ipc -> core 的循环。0 表示"无归属"，
// 未声明归属（NoOwner）时，条目不参与按连接批量回收。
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
//
// owner 是必填参数：连接内的条目传该连接的 ClientId，进程级条目传 NoOwner。
// 有归属的条目在连接断开时可被 RequestStubDeleteByOwner 一次性回收，不必等
// 超时——这对"客户端崩溃后服务端清理它的 pending"是必需的。
//
// 过期清理统一由 framework 的周期扫描任务（RequestStubCleanupExpiredFutures）驱动。
func RequestStubAddFuture(uuid string, ch chan *Response, timeoutMs uint32, owner StubOwner) {
	uuidFutureMapMu.Lock()
	uuidFutureMap[uuid] = futureEntry{ch: ch, createdAt: time.Now(), timeoutMs: timeoutMs, owner: owner}
	uuidFutureMapMu.Unlock()
	common.LogDebug("Future entry added", "uuid", uuid, "timeout", timeoutMs, "owner", owner)
}

// setFutureEntry 通过在其通道上发送响应来解析等待中的 Future。
func setFutureEntry(response *Response) {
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
//
// owner 语义同 RequestStubAddFuture。过期清理统一由 framework 的周期扫描任务
// （RequestStubCleanupExpiredFuncs）驱动。
func RequestStubAddFunc(uuid string, fn func(*Response), timeoutMs uint32, owner StubOwner) {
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

// execFuncEntry 匹配并执行一个已注册的回调。
func execFuncEntry(response *Response) {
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

// RequestStubCleanupExpiredFutures 清理所有已过期的 Future 条目，
// 并以 StatusTimeout 唤醒各自等待方。
//
// 收集候选与删除分两次持锁：删除时要向通道发送，持锁发送会与消费者形成锁序问题。
// 删除时在锁内复查过期性——扫描与删除之间可能被新响应消费或被同 UUID 的新条目
// 覆盖，复查可避免误删刚注册的条目。
func RequestStubCleanupExpiredFutures() {
	now := time.Now()
	var expired []string

	uuidFutureMapMu.Lock()
	for uuid, entry := range uuidFutureMap {
		if now.Sub(entry.createdAt) >= time.Duration(entry.timeoutMs)*time.Millisecond {
			expired = append(expired, uuid)
		}
	}
	uuidFutureMapMu.Unlock()

	for _, uuid := range expired {
		var ch chan *Response
		uuidFutureMapMu.Lock()
		if entry, ok := uuidFutureMap[uuid]; ok &&
			time.Since(entry.createdAt) >= time.Duration(entry.timeoutMs)*time.Millisecond {
			ch = entry.ch
			delete(uuidFutureMap, uuid)
		}
		uuidFutureMapMu.Unlock()
		if ch == nil {
			continue
		}
		common.LogWarn("Expired future cleaned up", "uuid", uuid)
		timeoutResp := NewResponse()
		timeoutResp.SetMsgUUID(uuid)
		timeoutResp.SetResult(common.StatusTimeout, "future timeout")
		select {
		case ch <- timeoutResp:
		default:
			common.LogWarn("Future channel full on timeout, dropping", "uuid", uuid)
		}
	}
}

// RequestStubCleanupExpiredFuncs 扫描所有回调条目并清理过期的条目。
// RequestStubCleanupExpiredFuncs 清理所有已过期的回调条目，
// 并以 StatusTimeout 调用一次回调，让调用方知道超时。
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
		var fn func(*Response)
		uuidFuncMapMu.Lock()
		if entry, ok := uuidFuncMap[uuid]; ok &&
			time.Since(entry.createdAt) >= time.Duration(entry.timeoutMs)*time.Millisecond {
			fn = entry.fn
			delete(uuidFuncMap, uuid)
		}
		uuidFuncMapMu.Unlock()
		if fn == nil {
			continue
		}
		common.LogWarn("Expired func cleaned up, notifying with timeout", "uuid", uuid)
		timeoutResp := NewResponse()
		timeoutResp.SetMsgUUID(uuid)
		timeoutResp.SetResult(common.StatusTimeout, "func callback timeout")
		safeInvokeStub(fn, timeoutResp, "cleanup_expired_func")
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
		resp.SetResult(common.StatusPeerDisconnected, "peer disconnected")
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
