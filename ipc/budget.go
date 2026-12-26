package ipc

// 本文件是服务端级 / 进程级容量预算计数器（对齐 C++ `tyke/include/tyke/ipc/ipc_budget.h`
// 与 Rust `crates/transport/src/budget.rs`，术语见 PROTOCOL.md §8.1）。
//
//   - BudgetCounter：原子占用 TryReserve、饱和归还 Release、高水位 HighWater 与
//     拒绝计数 Rejected；Limit == 0 表示不限制（默认）。
//   - ServerBudget：每个服务端实例一份，待派发（Dispatch）与待写（Write）分开计费。
//   - 进程级预算：进程内所有服务端实例共享的单一账本（待派发 + 待写合计），
//     默认不限制，由 SetProcessBudgetLimit 配置。
//   - 过载回包免计费与延迟唤醒（deferred dispatch）分别在 dispatch_policy.go 与
//     budget_deferred.go 中实现。

import (
	"sync/atomic"
)

// CounterSnapshot 是单个预算计数器的只读快照（审计/诊断用）。
//
// 字段与 C++ `CounterSnapshot`、Rust `CounterSnapshot` 一一对应：
// Limit 是当前上限（0 表示不限制）、Used 是当前已占用量、HighWater 是历史峰值、
// Rejected 是因本计数器拒绝的累计次数。
type CounterSnapshot struct {
	Limit     int64
	Used      int64
	HighWater int64
	Rejected  uint64
}

// ServerBudgetSnapshot 是服务端级预算快照：待派发与待写分开计费。
type ServerBudgetSnapshot struct {
	Dispatch CounterSnapshot
	Write    CounterSnapshot
}

// BudgetCounter 是可配置上限的字节计数器（不可拷贝；每个账本一个实例）。
//
// 语义与 C++ `BudgetCounter`、Rust `CounterInner` 逐项对齐：Limit == 0 时直接
// 累加；否则 CAS 循环，n > limit || current > limit-n 计入 Rejected 并拒绝；
// Release 为饱和减法（调用方账本不平衡时不回绕）。
type BudgetCounter struct {
	limit     atomic.Int64
	used      atomic.Int64
	highWater atomic.Int64
	rejected  atomic.Uint64
}

// SetLimit 设置上限（字节，0 = 不限制）；只影响后续占用。
func (c *BudgetCounter) SetLimit(limit int64) {
	if limit < 0 {
		limit = 0
	}
	c.limit.Store(limit)
}

// Limit 返回当前上限（字节，0 = 不限制）。
func (c *BudgetCounter) Limit() int64 {
	return c.limit.Load()
}

// TryReserve 原子占用 n 字节；Limit == 0 表示不限制。失败计入 Rejected。
func (c *BudgetCounter) TryReserve(n int64) bool {
	if n <= 0 {
		return true
	}
	limit := c.limit.Load()
	if limit == 0 {
		now := c.used.Add(n)
		c.noteHighWater(now)
		return true
	}
	current := c.used.Load()
	for {
		if n > limit || current > limit-n {
			c.rejected.Add(1)
			return false
		}
		if c.used.CompareAndSwap(current, current+n) {
			c.noteHighWater(current + n)
			return true
		}
		current = c.used.Load()
	}
}

// Release 归还 n 字节（饱和减法）。
func (c *BudgetCounter) Release(n int64) {
	if n <= 0 {
		return
	}
	current := c.used.Load()
	for {
		next := current - n
		if next < 0 {
			next = 0
		}
		if c.used.CompareAndSwap(current, next) {
			return
		}
		current = c.used.Load()
	}
}

func (c *BudgetCounter) noteHighWater(now int64) {
	peak := c.highWater.Load()
	for now > peak {
		if c.highWater.CompareAndSwap(peak, now) {
			return
		}
		peak = c.highWater.Load()
	}
}

// Snapshot 返回计数器快照。
func (c *BudgetCounter) Snapshot() CounterSnapshot {
	return CounterSnapshot{
		Limit:     c.limit.Load(),
		Used:      c.used.Load(),
		HighWater: c.highWater.Load(),
		Rejected:  c.rejected.Load(),
	}
}

// ServerBudget 是服务端级预算：待派发与待写分开计费。
//
// 必须作为字段嵌入 serverState 并通过指针访问（包含 atomic，不可拷贝）。
type ServerBudget struct {
	Dispatch BudgetCounter
	Write    BudgetCounter
}

// Snapshot 返回服务端级预算快照。
func (b *ServerBudget) Snapshot() ServerBudgetSnapshot {
	return ServerBudgetSnapshot{
		Dispatch: b.Dispatch.Snapshot(),
		Write:    b.Write.Snapshot(),
	}
}

// processBudget 是进程级预算单例（待派发 + 待写合计），默认不限制。
var processBudget BudgetCounter

// SetProcessBudgetLimit 设置进程级待派发 + 待写字节上限（0 = 不限制；默认 0）。
//
// 进程内所有服务端实例的已入队待派发逻辑消息字节与已入队待写帧字节合计
// 共用这一账本。可在任意时刻调用，只影响后续占用（已占用额度不受影响）。
// 与 C++ `SetProcessBudgetLimit`、Rust `budget::set_process_budget` 同构。
func SetProcessBudgetLimit(limit int64) {
	processBudget.SetLimit(limit)
}

// GetProcessBudgetSnapshot 读取进程级预算快照（审计/诊断用）。
func GetProcessBudgetSnapshot() CounterSnapshot {
	return processBudget.Snapshot()
}

// releaseDispatchBudget 归还服务端级与进程级待派发预算（charged 条目才计费）。
func (s *serverState) releaseDispatchBudget(n int) {
	if n <= 0 {
		return
	}
	s.budget.Dispatch.Release(int64(n))
	processBudget.Release(int64(n))
}
