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

// futureEntry 跟踪一个等待中的 Future 响应通道。
type futureEntry struct {
	ch        chan *Response
	createdAt time.Time
	timeoutMs uint32
}

// funcEntry 跟踪一个等待中的异步回调函数。
type funcEntry struct {
	fn        func(*Response)
	createdAt time.Time
	timeoutMs uint32
}

var (
	uuidFutureMap   = make(map[string]futureEntry)
	uuidFutureMapMu sync.Mutex
	uuidFuncMap     = make(map[string]funcEntry)
	uuidFuncMapMu   sync.Mutex
)

// RequestStubAddFuture 为指定的消息 UUID 注册一个 Future 通道。
// 过期清理统一由 framework 的周期扫描任务（RequestStubCleanupExpiredFutures）驱动，
// 不再为每个条目单独注册时间轮任务（与 C++ 端 stub 清理机制对齐，见 C-1/G-9）。
func RequestStubAddFuture(uuid string, ch chan *Response, timeoutMs uint32) {
	uuidFutureMapMu.Lock()
	uuidFutureMap[uuid] = futureEntry{ch: ch, createdAt: time.Now(), timeoutMs: timeoutMs}
	uuidFutureMapMu.Unlock()
	common.LogDebug("Future entry added", "uuid", uuid, "timeout", timeoutMs)
}

// RequestStubSetFuture 通过在其通道上发送响应来解析等待中的 Future。
//
// R2 重构：对象由 GC 管理，不再有所有权转移语义。
// 通道满（cap=1）时响应被丢弃并记录警告——通道容量为 1，
// 仅当消费者已超时退出后才可能满，此时响应确实无处可去。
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
// 过期清理统一由 framework 的周期扫描任务（RequestStubCleanupExpiredFuncs）驱动（见 C-1/G-9）。
func RequestStubAddFunc(uuid string, fn func(*Response), timeoutMs uint32) {
	uuidFuncMapMu.Lock()
	uuidFuncMap[uuid] = funcEntry{fn: fn, createdAt: time.Now(), timeoutMs: timeoutMs}
	uuidFuncMapMu.Unlock()
	common.LogDebug("Callback entry added", "uuid", uuid, "timeout", timeoutMs)
}

// RequestStubExecFunc 为响应的消息 UUID 执行已注册的回调函数。
// 回调函数获得响应的只读访问权。R2：对象由 GC 管理，无手动归还。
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
		extractedFn(response)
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
		// 仅当条目仍确实过期时才删除（G-M3）：扫描与删除之间可能被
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
		// 同上:重查条目是否仍过期,避免误删扫描后新注册的同 UUID 条目(G-M3)。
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
		extractedFn(timeoutResp)
	}
}

// RequestStubCleanupExpiredFutures 扫描所有 Future 条目并清理过期的条目。
// 为避免 G-M3 的 TOCTOU：每个过期条目的"验证仍过期 + 删除 + 取通道"在
// 同一次持锁内完成，此处仅负责收集候选 UUID（先解引用再去调用，见下）。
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

// RequestStubExecFuncOrSetFuture 依次尝试在回调表和 Future 表中
// 匹配响应的 UUID。如果找到匹配则返回 true。
// 在响应路由器没有匹配路由时作为回退方案使用。
//
// R2 重构：返回值仅保留 matched（对象由 GC 管理，无所有权转移）。
func RequestStubExecFuncOrSetFuture(response *Response) (matched bool) {
	uuid := response.GetMsgUUID()

	uuidFuncMapMu.Lock()
	if entry, ok := uuidFuncMap[uuid]; ok {
		extractedFn := entry.fn
		delete(uuidFuncMap, uuid)
		uuidFuncMapMu.Unlock()

		common.LogDebug("Executing fallback func for response", "uuid", uuid)
		extractedFn(response)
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
