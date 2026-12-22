// Package component 提供tyke框架的核心可复用组件。
//
// 本文件实现了一个分层时间轮，用于高效的定时器管理。
// 时间轮支持一次性定时器和重复定时器，添加/删除操作的复杂度为O(1)。
//
// # 主要特性
//
// - 多级分层设计，支持宽时间范围
// - O(1)的添加和删除操作
// - 支持一次性定时器和重复定时器
// - 基于回调的到期处理
// - 线程安全操作
//
// # 架构
//
// 时间轮使用多个不同精度的层级。**高层刻度由 Init() 逐层推导**
// （tick[i] = tick[i-1] × slot[i-1]），以匹配 tick() 的级联语义：低层转满
// 一圈才推进高层一格。默认 4 层推导后的实际覆盖范围：
//   - 第0层: 200ms 刻度, 50 个槽位 → 覆盖 0–10s
//   - 第1层: 10s   刻度, 60 个槽位 → 覆盖 10s–610s
//   - 第2层: 600s  刻度, 6 个槽位  → 覆盖 610s–4210s
//   - 第3层: 3600s 刻度, 60 个槽位 → 覆盖 4210s 以上
//
// 调用方只需可靠地给出第 0 层的刻度；高层即使写了别的值也会被推导值覆盖
// 并打 WARN（写错的高层刻度会让长定时器延迟数十倍）。
//
// # 使用示例
//
//	tw := component.GetTimingWheel()
//	tw.Init()
//	defer tw.Stop()
//
//	// 添加一次性定时器
//	id := tw.AddTaskAt(time.Now().Add(5*time.Second), func() {
//	    fmt.Println("Timer fired!")
//	})
//
//	// 添加重复定时器
//	tw.AddRepeatedTask(1000, 500, func() {
//	    fmt.Println("Repeating!")
//	})
//
// # 作者
//
// Nick
package component

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cppbugboy/tyke-go/common"
)

// TimerId 是定时器任务的唯一标识符。
type TimerId uint64

// InvalidTimerId 表示无效或未设置的定时器ID。
const InvalidTimerId TimerId = 0

// TimerTask 表示一个已调度的定时器，可选支持重复行为。
//
// TimerTask 由 AddTaskAt/AddRepeatedTask/CancelTask 使用；任务落到分层时间轮
// 的槽位（TaskEntry）中，到期由 tick() 调用 callbacks[uuid] 触发。
type TimerTask struct {
	Id          TimerId   // 唯一标识符
	Callback    func()    // 到期时调用的函数
	ExpireTime  time.Time // 定时器应该触发的时间
	IntervalMs  uint32    // 重复间隔（0表示一次性）
	IsRepeating bool      // 是否为重复定时器
	Cancelled   bool      // 定时器是否已取消
}

// TaskEntry 表示时间轮槽位中的任务。
type TaskEntry struct {
	Uuid       string    // 任务的唯一标识符
	ExpireTime time.Time // 任务到期时间
	TimeoutMs  uint32    // 原始超时时间（毫秒）
}

// TimingWheelLevel 表示分层时间轮中的单个层级。
type TimingWheelLevel struct {
	tickIntervalMs uint32        // 每刻度的毫秒数
	slotCount      uint32        // 此层级的槽位数量
	currentSlot    uint32        // 当前槽位位置
	slots          [][]TaskEntry // 每个槽位的任务条目
}

// TimingWheelLevelConfig 配置时间轮的单个层级。
type TimingWheelLevelConfig struct {
	TickIntervalMs uint32 // 每刻度的毫秒数
	SlotCount      uint32 // 槽位数量
}

// TimingWheelConfig 包含所有时间轮层级的配置。
type TimingWheelConfig struct {
	Levels []TimingWheelLevelConfig
}

// TimingWheel 是一个具有多种精度的分层定时器管理器。
//
// 它提供高效的O(1)添加和删除定时器操作，
// 适用于高吞吐量的定时器管理场景。
type TimingWheel struct {
	levels       []TimingWheelLevel // 分层时间轮层级
	stopCh       chan struct{}      // 用于停止刻度循环的通道
	wg           sync.WaitGroup     // 用于优雅关闭的等待组
	mu           sync.Mutex         // 保护所有可变状态
	taskLocation map[string]string  // 将任务UUID映射到位置(level:slot)
	stopped      atomic.Bool        // 时间轮是否已停止
	initialized  atomic.Bool        // 时间轮是否已初始化

	timerTasks  map[TimerId]*TimerTask // 按ID索引的定时器任务
	callbacks   map[string]func()      // uuid -> 回调
	uuidToTask  map[string]*TimerTask  // uuid -> 任务，用于到期后重排重复任务
	nextTimerId atomic.Uint64          // 下一个定时器ID
}

var (
	timingWheelInstance *TimingWheel
	timingWheelOnce     sync.Once
)

// GetTimingWheel 返回全局单例TimingWheel实例。
//
// 单例在首次调用时延迟初始化。
// 使用时间轮前请调用Init()。
//
// 返回：
//   - *TimingWheel: 全局时间轮实例。
func GetTimingWheel() *TimingWheel {
	timingWheelOnce.Do(func() {
		timingWheelInstance = &TimingWheel{
			taskLocation: make(map[string]string),
			timerTasks:   make(map[TimerId]*TimerTask),
			callbacks:    make(map[string]func()),
			uuidToTask:   make(map[string]*TimerTask),
			stopCh:       make(chan struct{}),
		}
		common.LogInfo("TimingWheel instance created")
	})
	return timingWheelInstance
}

// DefaultTimingWheelConfig 返回具有合理默认值的配置。
//
// 只声明基础刻度与各层槽数；高层刻度由 Init() **逐层推导**：
// tick[i] = tick[i-1] × slot[i-1]（与 C++ TimingWheel::Init 一致）。
// 推导后 4 层的实际刻度与覆盖范围是：
//   - 第0层: 200ms 刻度, 50 个槽位 → 覆盖 0–10s
//   - 第1层: 10s   刻度, 60 个槽位 → 覆盖 10s–610s
//   - 第2层: 600s  刻度, 6 个槽位  → 覆盖 610s–4210s
//   - 第3层: 3600s 刻度, 60 个槽位 → 覆盖 4210s 以上
//
// 推导依据：tick() 只在低层回绕到 0 时才推进高层一格，所以高层刻度
// 天然等于「低层刻度 × 低层槽数」。配置里若写了与推导值不一致的高层刻度
// （例如第 1 层写 1s），定时器会被放进离当前很远的槽位，实际触发时间被
// 放大数十倍。Init() 因此以推导值为准。
func DefaultTimingWheelConfig() TimingWheelConfig {
	return TimingWheelConfig{
		Levels: []TimingWheelLevelConfig{
			{TickIntervalMs: 200, SlotCount: 50},
			{TickIntervalMs: 0, SlotCount: 60},
			{TickIntervalMs: 0, SlotCount: 6},
			{TickIntervalMs: 0, SlotCount: 60},
		},
	}
}

// Init 使用可选的自定义配置初始化时间轮。
//
// 如果未提供配置，则使用DefaultTimingWheelConfig()。
// 此方法只能调用一次；后续调用将被忽略。
//
// 配置里**只需可靠地给出第 0 层的刻度**和各层槽数；高层刻度由本方法按
// tick[i] = tick[i-1] × slot[i-1] 逐层推导，以匹配 tick() 的级联语义
// （低层转满一圈才推进高层一格）。若调用方显式给了与推导值不一致的高层
// 刻度，只打 WARN 并以推导值为准——沿用错误值会让长定时器延迟数十倍。
//
// 参数：
//   - config: 可选的自定义配置。
func (tw *TimingWheel) Init(config ...TimingWheelConfig) {
	cfg := DefaultTimingWheelConfig()
	if len(config) > 0 {
		cfg = config[0]
	}

	tw.mu.Lock()
	defer tw.mu.Unlock()
	if tw.initialized.Load() {
		common.LogWarn("TimingWheel already initialized")
		return
	}

	// 逐层推导刻度：与 tick() 的"低层回绕才推进高层"严格对应。
	// 第 0 层使用调用方给的刻度（为 0 时回落到 200ms）。
	derivedTicks := make([]uint32, len(cfg.Levels))
	var prevTick uint32
	prevSlots := uint32(0)
	for i, lc := range cfg.Levels {
		if i == 0 {
			derivedTicks[i] = lc.TickIntervalMs
			if derivedTicks[i] == 0 {
				derivedTicks[i] = 200
			}
		} else {
			if prevSlots == 0 {
				prevSlots = 1
			}
			// 防溢出：上限钳到 24 小时，超出后不再增长。
			const maxTickMs = 24 * 60 * 60 * 1000
			next := uint64(prevTick) * uint64(prevSlots)
			if next > maxTickMs {
				next = maxTickMs
			}
			derivedTicks[i] = uint32(next)
			if lc.TickIntervalMs != 0 && lc.TickIntervalMs != derivedTicks[i] {
				common.LogWarn("TimingWheel level tick is inconsistent with cascade, using derived value",
					"level", i, "configured", lc.TickIntervalMs, "derived", derivedTicks[i])
			}
		}
		prevTick = derivedTicks[i]
		prevSlots = lc.SlotCount
	}

	tw.levels = nil
	for i, lc := range cfg.Levels {
		slotCount := lc.SlotCount
		if slotCount == 0 {
			slotCount = 1
		}
		level := TimingWheelLevel{
			tickIntervalMs: derivedTicks[i],
			slotCount:      slotCount,
			currentSlot:    0,
			slots:          make([][]TaskEntry, slotCount),
		}
		for j := range level.slots {
			level.slots[j] = make([]TaskEntry, 0)
		}
		tw.levels = append(tw.levels, level)
	}

	tw.taskLocation = make(map[string]string)
	tw.stopCh = make(chan struct{})
	tw.stopped.Store(false)
	tw.initialized.Store(true)

	tw.wg.Add(1)
	go tw.tickLoop()

	common.LogInfo("TimingWheel initialized", "levels", len(tw.levels))
}

// AddTaskAt 调度一个回调在特定截止时间执行。
//
// 如果截止时间已过，回调会立即在新的goroutine中执行。
//
// 参数：
//   - deadline: 执行回调的时间。
//   - cb: 要执行的回调函数。
//
// 返回：
//   - TimerId: 用于取消的ID，如果已过期则返回InvalidTimerId。
//
// 示例：
//
//	id := tw.AddTaskAt(time.Now().Add(5*time.Second), func() {
//	    fmt.Println("Timer fired!")
//	})
func (tw *TimingWheel) AddTaskAt(deadline time.Time, cb func()) TimerId {
	if tw.stopped.Load() {
		common.LogWarn("TimingWheel not running, cannot add task at")
		return InvalidTimerId
	}

	delay := time.Until(deadline)
	if delay <= 0 {
		go safeInvoke(cb)
		return InvalidTimerId
	}

	id := TimerId(tw.nextTimerId.Add(1))
	uuid := timerUuid(id)

	tw.mu.Lock()
	if len(tw.levels) == 0 {
		tw.mu.Unlock()
		common.LogWarn("TimingWheel has no levels, cannot add task at")
		return InvalidTimerId
	}
	// 走**分层时间轮的槽位**，不再为每个 timer 起一个 goroutine。
	timeoutMs := uint32(delay.Milliseconds())
	if timeoutMs == 0 {
		timeoutMs = 1
	}
	levelIndex := tw.selectLevel(timeoutMs)
	slot := tw.calculateSlot(levelIndex, timeoutMs)

	// 惰性初始化：调用方可能直接 &TimingWheel{} 再 Init()，绕过
	// GetTimingWheel() 的构造函数初始化。
	if tw.timerTasks == nil {
		tw.timerTasks = make(map[TimerId]*TimerTask)
	}
	if tw.callbacks == nil {
		tw.callbacks = make(map[string]func())
	}
	if tw.uuidToTask == nil {
		tw.uuidToTask = make(map[string]*TimerTask)
	}
	if tw.taskLocation == nil {
		tw.taskLocation = make(map[string]string)
	}

	tw.timerTasks[id] = &TimerTask{
		Id:         id,
		Callback:   cb,
		ExpireTime: deadline,
	}
	tw.callbacks[uuid] = func() { tw.fireTimer(id, cb) }
	tw.uuidToTask[uuid] = tw.timerTasks[id]

	tw.levels[levelIndex].slots[slot] = append(tw.levels[levelIndex].slots[slot], TaskEntry{
		Uuid:       uuid,
		ExpireTime: deadline,
		TimeoutMs:  timeoutMs,
	})
	tw.taskLocation[uuid] = taskLocationKey(levelIndex, slot)
	tw.mu.Unlock()

	common.LogDebug("AddTaskAt registered on wheel", "timer_id", id, "delay_ms", delay.Milliseconds())
	return id
}

// fireTimer 在时间轮 tick 里被调用：执行一次回调，并在任务仍存在时清掉记录。
func (tw *TimingWheel) fireTimer(id TimerId, cb func()) {
	tw.mu.Lock()
	_, exists := tw.timerTasks[id]
	if exists {
		delete(tw.timerTasks, id)
	}
	uuid := timerUuid(id)
	delete(tw.callbacks, uuid)
	delete(tw.uuidToTask, uuid)
	tw.mu.Unlock()
	if exists && cb != nil {
		safeInvoke(cb)
	}
}

// timerUuid 把 TimerId 映射成槽位系统使用的 uuid 键。
//
// 两套系统（TimerId 与 uuid 字符串）共用一个轮子：TimerId 是对外 API，
// uuid 是槽位索引键。用固定前缀避免与用户自己 AddTask 传入的 uuid 冲突。
func timerUuid(id TimerId) string {
	return fmt.Sprintf("tw-timer-%d", uint64(id))
}

// safeInvoke 执行用户回调并吞掉 panic——用户的 bug 不该掀翻 tick 循环。
func safeInvoke(cb func()) {
	if cb == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			common.LogError("TimingWheel callback panicked", "panic", r)
		}
	}()
	cb()
}

// CancelTask 取消先前调度的定时器。
//
// 参数：
//   - id: 从AddTaskAt或AddRepeatedTask返回的定时器ID。
//
// 返回：
//   - bool: 如果找到并取消定时器返回true，否则返回false。
func (tw *TimingWheel) CancelTask(id TimerId) bool {
	tw.mu.Lock()
	defer tw.mu.Unlock()

	task, exists := tw.timerTasks[id]
	if !exists {
		return false
	}
	task.Cancelled = true
	delete(tw.timerTasks, id)

	uuid := timerUuid(id)
	delete(tw.taskLocation, uuid)
	delete(tw.callbacks, uuid)
	delete(tw.uuidToTask, uuid)

	common.LogDebug("Timer task cancelled", "timer_id", id)
	return true
}

// AddRepeatedTask 调度一个回调以固定间隔重复执行。
//
// 回调首先在initialDelayMs后执行，然后每隔intervalMs执行一次。
// 定时器持续运行，直到通过CancelTask取消或时间轮停止。
//
// 参数：
//   - initialDelayMs: 首次执行前的延迟（毫秒）。
//   - intervalMs: 执行间隔（毫秒）。
//   - cb: 要执行的回调函数。
//
// 返回：
//   - TimerId: 用于取消的ID。
//
// 示例：
//
//	id := tw.AddRepeatedTask(1000, 5000, func() {
//	    fmt.Println("Every 5 seconds after 1 second delay")
//	})
//	defer tw.CancelTask(id)
func (tw *TimingWheel) AddRepeatedTask(initialDelayMs uint32, intervalMs uint32, cb func()) TimerId {
	if tw.stopped.Load() {
		common.LogWarn("TimingWheel not running, cannot add repeated task")
		return InvalidTimerId
	}
	// 与 C++ 侧语义一致：interval <= 0 的重复任务没有意义，重排逻辑会把它
	// 夹到 1ms，从而变成一条永不停止的忙循环。宁可明确拒绝。
	if intervalMs == 0 {
		common.LogWarn("AddRepeatedTask rejected: interval must be > 0")
		return InvalidTimerId
	}

	id := TimerId(tw.nextTimerId.Add(1))
	uuid := timerUuid(id)

	tw.mu.Lock()
	if len(tw.levels) == 0 {
		tw.mu.Unlock()
		common.LogWarn("TimingWheel has no levels, cannot add repeated task")
		return InvalidTimerId
	}
	task := &TimerTask{
		Id:          id,
		Callback:    cb,
		IntervalMs:  intervalMs,
		IsRepeating: true,
		ExpireTime:  time.Now().Add(time.Duration(initialDelayMs) * time.Millisecond),
	}
	// 惰性初始化（同 AddTaskAt）。
	if tw.timerTasks == nil {
		tw.timerTasks = make(map[TimerId]*TimerTask)
	}
	if tw.callbacks == nil {
		tw.callbacks = make(map[string]func())
	}
	if tw.uuidToTask == nil {
		tw.uuidToTask = make(map[string]*TimerTask)
	}
	if tw.taskLocation == nil {
		tw.taskLocation = make(map[string]string)
	}
	tw.timerTasks[id] = task
	tw.uuidToTask[uuid] = task
	tw.callbacks[uuid] = func() { tw.fireRepeated(id, cb, intervalMs) }

	delayMs := initialDelayMs
	if delayMs == 0 {
		delayMs = 1
	}
	levelIndex := tw.selectLevel(delayMs)
	slot := tw.calculateSlot(levelIndex, delayMs)
	tw.levels[levelIndex].slots[slot] = append(tw.levels[levelIndex].slots[slot], TaskEntry{
		Uuid:       uuid,
		ExpireTime: task.ExpireTime,
		TimeoutMs:  delayMs,
	})
	tw.taskLocation[uuid] = taskLocationKey(levelIndex, slot)
	tw.mu.Unlock()

	common.LogDebug("AddRepeatedTask registered on wheel", "timer_id", id, "initial_delay", initialDelayMs, "interval", intervalMs)
	return id
}

// fireRepeated 执行一次重复任务并把它按 interval 重新排进时间轮。
func (tw *TimingWheel) fireRepeated(id TimerId, cb func(), intervalMs uint32) {
	tw.mu.Lock()
	task, exists := tw.timerTasks[id]
	if !exists || task.Cancelled {
		uuid := timerUuid(id)
		delete(tw.callbacks, uuid)
		delete(tw.uuidToTask, uuid)
		tw.mu.Unlock()
		return
	}
	if len(tw.levels) > 0 {
		ms := intervalMs
		if ms == 0 {
			ms = 1
		}
		levelIndex := tw.selectLevel(ms)
		slot := tw.calculateSlot(levelIndex, ms)
		uuid := timerUuid(id)
		task.ExpireTime = time.Now().Add(time.Duration(ms) * time.Millisecond)
		tw.levels[levelIndex].slots[slot] = append(tw.levels[levelIndex].slots[slot], TaskEntry{
			Uuid:       uuid,
			ExpireTime: task.ExpireTime,
			TimeoutMs:  ms,
		})
		tw.taskLocation[uuid] = taskLocationKey(levelIndex, slot)
	}
	tw.mu.Unlock()

	safeInvoke(cb)
}

// Stop 优雅地关闭时间轮。
//
// 所有定时器被取消，刻度循环停止。
// 时间轮可以在停止后重新初始化。
func (tw *TimingWheel) Stop() {
	if !tw.initialized.Load() || tw.stopped.Swap(true) {
		return
	}

	close(tw.stopCh)
	tw.wg.Wait()

	tw.mu.Lock()
	defer tw.mu.Unlock()
	tw.taskLocation = make(map[string]string)
	tw.timerTasks = make(map[TimerId]*TimerTask)
	tw.callbacks = make(map[string]func())
	tw.uuidToTask = make(map[string]*TimerTask)
	tw.levels = nil
	tw.initialized.Store(false)

	common.LogInfo("TimingWheel stopped")
}

// selectLevel 为给定的超时时间选择适当的时间轮层级。
//
// 较短的超时进入较低（更精确）的层级。
// 较长的超时进入较高（较不精确）的层级。
func (tw *TimingWheel) selectLevel(timeoutMs uint32) int {
	maxRangeMs := uint32(0)
	for i, level := range tw.levels {
		maxRangeMs += level.tickIntervalMs * level.slotCount
		if timeoutMs <= maxRangeMs {
			return i
		}
	}
	return len(tw.levels) - 1
}

// calculateSlot 确定在层级内的哪个槽位放置任务。
func (tw *TimingWheel) calculateSlot(levelIndex int, timeoutMs uint32) uint32 {
	level := &tw.levels[levelIndex]
	tick := level.tickIntervalMs
	if tick == 0 {
		tick = 1
	}
	// 向上取整 + 至少一格：tick() 先把 currentSlot 前进再处理该槽位，
	// 若算出 0 格，任务会落进"马上就要被跳过"的当前槽，必须等整圈
	// （默认第 0 层 50 × 200ms = 10s）才触发。
	ticksAhead := (timeoutMs + tick - 1) / tick
	if ticksAhead == 0 {
		ticksAhead = 1
	}
	targetSlot := (level.currentSlot + ticksAhead) % level.slotCount
	return targetSlot
}

// tickLoop 是推进时间轮的主循环。
//
// 使用**时间基准 + 补帧**，而不是依赖 time.Ticker 的节拍计数：
// time.Ticker 会丢弃积压的 tick（"drop ticks to make up for slow
// receivers"）。进程被长时间挂起后，只按 Ticker 的节拍推进会让大量定时器
// 白等一整圈。这里每次唤醒都按"当前时间与上次推进时间差了多少格"逐格
// 推进，保证挂起期间到期的定时器在恢复后立即触发。
//
// 补帧设有上限（maxCatchUpTicks），避免长时间冻结后一次补几十万格打满 CPU。
func (tw *TimingWheel) tickLoop() {
	defer tw.wg.Done()

	tickInterval := time.Duration(tw.levels[0].tickIntervalMs) * time.Millisecond
	if tickInterval <= 0 {
		tickInterval = 200 * time.Millisecond
	}
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()

	common.LogInfo("TimingWheel tick loop started", "tick", tickInterval)

	lastTick := time.Now()
	for {
		select {
		case <-tw.stopCh:
			return
		case <-ticker.C:
			if tw.stopped.Load() {
				return
			}
			now := time.Now()
			missed := int(now.Sub(lastTick) / tickInterval)
			if missed < 1 {
				missed = 1
			}
			if missed > maxCatchUpTicks {
				common.LogWarn("TimingWheel fell behind, clamping catch-up",
					"missed", missed, "applied", maxCatchUpTicks)
				missed = maxCatchUpTicks
			}
			for i := 0; i < missed; i++ {
				tw.tick()
			}
			lastTick = now
		}
	}
}

// maxCatchUpTicks 是单次补帧的上限
//
// base_tick=200ms 时 1000 格 = 200 秒跨度。超过这个量说明进程被挂起过很久，
// 与其逐格补推把 CPU 打满，不如告警并直接对齐到当前时间：定时器只需要在
// 恢复后尽快触发，不必重放错过的每一格。
const maxCatchUpTicks = 1000

// tick 将时间轮推进一个刻度并处理到期任务。
func (tw *TimingWheel) tick() {
	// 持锁推进所有层级并收集已到期任务；用户回调必须在释放锁之后执行，
	// 否则回调内任何对时间轮的写操作（AddTaskAt/CancelTask）会因
	// sync.Mutex 不可重入而自死锁
	var expired []TaskEntry

	tw.mu.Lock()
	for i := range tw.levels {
		level := &tw.levels[i]
		level.currentSlot = (level.currentSlot + 1) % level.slotCount

		tasks := level.slots[level.currentSlot]
		level.slots[level.currentSlot] = make([]TaskEntry, 0)

		if len(tasks) > 0 {
			expired = append(expired, tw.processExpiredTasks(tasks)...)
		}

		if level.currentSlot != 0 {
			break
		}
	}
	tw.mu.Unlock()

	// 锁外分发到期回调，避免死锁。所有存活任务都来自 AddTaskAt /
	// AddRepeatedTask，回调存放在 callbacks[uuid]；取消/竞态导致回调缺失时
	// 直接跳过该条目。
	for _, entry := range expired {
		tw.mu.Lock()
		cb, hasCb := tw.callbacks[entry.Uuid]
		tw.mu.Unlock()
		if hasCb {
			safeInvoke(cb)
		}
	}
}

// processExpiredTasks 处理已到达其槽位的任务，返回本次真正到期的条目。
//
// 尚未到达精确到期时间的任务会被重新调度到更精确的层级。
// 调用方必须持有 tw.mu，并且不能在持锁期间执行返回条目的回调。
func (tw *TimingWheel) processExpiredTasks(tasks []TaskEntry) []TaskEntry {
	now := time.Now()
	var expired []TaskEntry

	for _, entry := range tasks {
		if _, exists := tw.taskLocation[entry.Uuid]; !exists {
			continue
		}

		if entry.ExpireTime.After(now) {
			remaining := uint32(entry.ExpireTime.Sub(now).Milliseconds())
			if remaining == 0 {
				remaining = 1
			}
			levelIndex := tw.selectLevel(remaining)
			slot := tw.calculateSlot(levelIndex, remaining)
			tw.levels[levelIndex].slots[slot] = append(tw.levels[levelIndex].slots[slot], entry)
			tw.taskLocation[entry.Uuid] = taskLocationKey(levelIndex, slot)
			continue
		}

		delete(tw.taskLocation, entry.Uuid)
		expired = append(expired, entry)
	}

	return expired
}

// taskLocationKey 创建用于任务位置查找的字符串键。
func taskLocationKey(levelIndex int, slot uint32) string {
	return fmt.Sprintf("%d:%d", levelIndex, slot)
}
