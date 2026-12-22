// 覆盖时间轮"层级刻度必须由低层推导"这一契约。
//
// tick() 只在低层回绕到 0 时才推进高层一格，所以高层刻度天然等于
// 「低层刻度 × 低层槽数」。如果配置里写一个更小的高层刻度，任务会被放进
// 离当前很远的槽位，实际触发时间被放大数十倍。
package component

import (
	"testing"
	"time"
)

// TestTimingWheel_DerivesLevelTicks 验证 Init 会按级联语义重算各层刻度。
func TestTimingWheel_DerivesLevelTicks(t *testing.T) {
	tw := &TimingWheel{}
	tw.Init(TimingWheelConfig{Levels: []TimingWheelLevelConfig{
		{TickIntervalMs: 10, SlotCount: 10},
		{TickIntervalMs: 1, SlotCount: 10}, // 故意写错：应为 100ms
		{SlotCount: 4},
	}})
	defer tw.Stop()

	tw.mu.Lock()
	defer tw.mu.Unlock()

	want := []uint32{10, 100, 1000}
	if len(tw.levels) != len(want) {
		t.Fatalf("levels=%d, want %d", len(tw.levels), len(want))
	}
	for i, w := range want {
		if got := tw.levels[i].tickIntervalMs; got != w {
			t.Fatalf("level %d tick=%d, want %d", i, got, w)
		}
	}
}

// TestTimingWheel_DefaultLevelTicksCascade 验证默认配置推导后的刻度。
func TestTimingWheel_DefaultLevelTicksCascade(t *testing.T) {
	tw := &TimingWheel{}
	tw.Init()
	defer tw.Stop()

	tw.mu.Lock()
	defer tw.mu.Unlock()

	want := []uint32{200, 10000, 600000, 3600000}
	for i, w := range want {
		if got := tw.levels[i].tickIntervalMs; got != w {
			t.Fatalf("default level %d tick=%d, want %d", i, got, w)
		}
	}
}

// TestTimingWheel_ShortTimerFiresWithinTick 验证"一格以内"的短定时器不会被
// 放到刚被清空的槽位而多等一整圈。
func TestTimingWheel_ShortTimerFiresWithinTick(t *testing.T) {
	tw := &TimingWheel{}
	tw.Init(TimingWheelConfig{Levels: []TimingWheelLevelConfig{
		{TickIntervalMs: 20, SlotCount: 50},
		{SlotCount: 10},
	}})
	defer tw.Stop()

	fired := make(chan struct{}, 1)
	tw.AddTaskAt(time.Now().Add(5*time.Millisecond), func() { fired <- struct{}{} })

	select {
	case <-fired:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("5ms timer did not fire within 300ms")
	}
}

// TestTimingWheel_LongTimerUsesDerivedLevel 验证 2s 的定时器落在第 1 层
// （默认配置第 0 层只覆盖 10s，这里用更小的配置把边界压低）。
func TestTimingWheel_LongTimerUsesDerivedLevel(t *testing.T) {
	tw := &TimingWheel{}
	tw.Init(TimingWheelConfig{Levels: []TimingWheelLevelConfig{
		{TickIntervalMs: 20, SlotCount: 5}, // 第0层覆盖 100ms
		{SlotCount: 10},                    // 第1层 tick=100ms
	}})
	defer tw.Stop()

	tw.mu.Lock()
	level := tw.selectLevel(200) // 200ms 超出第0层的 100ms
	tw.mu.Unlock()
	if level != 1 {
		t.Fatalf("selectLevel(200ms)=%d, want 1 (level0 covers 100ms)", level)
	}

	fired := make(chan struct{}, 1)
	tw.AddTaskAt(time.Now().Add(200*time.Millisecond), func() { fired <- struct{}{} })
	select {
	case <-fired:
	case <-time.After(2 * time.Second):
		t.Fatal("200ms timer did not fire within 2s")
	}
}
