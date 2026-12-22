// Package core 实现 Tyke 框架内核。
//
// 本文件定义运行指标快照与回调式导出接口。
//
// 设计目标与 C++ 侧 tyke/core/metrics.h 一致：把分散在各子系统（协程池、
// IPC 服务端、存根表）的指标汇总成一份**平台无关、跨语言同构**的快照，
// 通过注册回调交给宿主。tyke 不绑定任何后端（Prometheus / OTLP / 日志）。
package core

import (
	"sync"
	"time"

	"github.com/cppbugboy/tyke-go/common"
	"github.com/cppbugboy/tyke-go/component"
)

// MetricsSnapshot 是一次运行指标快照（值语义，可安全跨 goroutine 传递）。
//
// 字段名与语义与 C++ 侧 `tyke::MetricsSnapshot` 逐项对齐（见
// `tyke-cpp/tyke/include/tyke/core/metrics.h`）。跨语言比较指标是这套框架
// 的常规用法，字段名漂移会让对拍脚本失效。
type MetricsSnapshot struct {
	// TimestampMs 是快照采集时刻（Unix 毫秒）。
	TimestampMs uint64

	// --- 协程池（累计） ---
	TasksSubmitted uint64 // 累计提交任务数
	TasksCompleted uint64 // 累计完成任务数
	TasksDropped   uint64 // 累计丢弃任务数（池停止时提交）
	TasksTimeout   uint64 // 累计超时任务数

	// --- 协程池（瞬时） ---
	QueueSize     int32 // 当前队列大小
	ActiveWorkers int32 // 当前活跃工作协程数
	IdleWorkers   int32 // 当前空闲工作协程数
	PeakQueueSize int32 // 队列大小峰值

	// --- IPC / 存根 ---
	ConnectedClients int64 // 当前已建立连接数
	PendingStubs     int64 // 当前等待响应的存根条目数
}

// MetricsSink 是指标导出回调。宿主在其中把快照转成自家后端格式。
type MetricsSink func(MetricsSnapshot)

// DefaultMetricsInterval 是后台指标推送周期（与 C++ 侧 kMetricsIntervalMs 一致）。
const DefaultMetricsInterval = 5 * time.Second

var (
	metricsSinkMu sync.Mutex
	metricsSink   MetricsSink
)

// CollectMetrics 采集一份指标快照。
//
// 连接数经 common 的传输钩子读取，因此本函数不依赖 IPCServer 类型。
//
// 采集只读原子量与短临界区（协程池队列长度、存根表长度），不阻塞业务；
// 可以在任意 goroutine 调用。
func CollectMetrics() MetricsSnapshot {
	snapshot := MetricsSnapshot{
		TimestampMs: uint64(time.Now().UnixMilli()),
	}

	// 协程池：GetMetrics 返回的是一致快照（锁内拷贝 + 原子读）。
	pool := component.GetCoroutinePoolInstance().GetMetrics()
	snapshot.TasksSubmitted = pool.TotalTasksSubmitted
	snapshot.TasksCompleted = pool.TotalTasksCompleted
	snapshot.TasksDropped = pool.TotalTasksDropped
	snapshot.TasksTimeout = pool.TotalTasksTimeout
	snapshot.QueueSize = pool.CurrentQueueSize
	snapshot.ActiveWorkers = pool.CurrentActiveWorkers
	snapshot.IdleWorkers = pool.CurrentIdleWorkers
	snapshot.PeakQueueSize = pool.PeakQueueSize

	// 连接数经 common 的传输钩子读取：指标层因此不必知道 IPCServer 类型。
	snapshot.ConnectedClients = common.SafeTransportConnectedClients()
	snapshot.PendingStubs = int64(RequestStubPendingCount())

	return snapshot
}

// SetMetricsSink 注册指标导出回调；传 nil 取消注册。
//
// 注册后 Framework.Start 会挂一个后台重复任务按 DefaultMetricsInterval
// 推送快照。需要更细粒度时请自行轮询 CollectMetrics。
func SetMetricsSink(sink MetricsSink) {
	metricsSinkMu.Lock()
	defer metricsSinkMu.Unlock()
	metricsSink = sink
}

// GetMetricsSink 返回当前注册的指标导出回调（可能为 nil）。
func GetMetricsSink() MetricsSink {
	metricsSinkMu.Lock()
	defer metricsSinkMu.Unlock()
	return metricsSink
}

// EmitMetrics 把当前快照推送给已注册的 sink（未注册时是空操作）。
//
// Framework 的后台任务调用它；宿主也可以直接调用来"按需推送一次"
// （例如进程收到 SIGUSR1 时）。
func EmitMetrics() {
	// 先在锁外拷贝回调：宿主在 sink 里反手调 SetMetricsSink 是合法用法，
	// 持锁调用会自死锁。
	sink := GetMetricsSink()
	if sink == nil {
		return
	}
	sink(CollectMetrics())
}
