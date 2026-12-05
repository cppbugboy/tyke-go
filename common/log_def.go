// Package common 提供共享日志工具函数。
//
// 本文件定义了 Go slog 包的便捷包装器：LogDebug、
// LogInfo、LogWarn 和 LogError。每个函数都会捕获调用者的源码
// 位置并将其传递给**当前有效的** slog 处理器。
//
// 依赖方向：common 不能 import core（core 依赖 common），因此由 core 包在
// 初始化/停止日志时调用 `SetActiveHandlerProvider` 注册一个取值函数。
package common

import (
	"log/slog"
	"runtime"
	"sync/atomic"
	"time"
)

// handlerProvider 返回"当前有效的" slog handler；返回 nil 表示回退到默认。
type handlerProvider func() slog.Handler

var activeHandlerProvider atomic.Pointer[handlerProvider]

// SetActiveHandlerProvider 注册 tyke 自己的日志 handler 提供者
//
// 传 nil 取消注册（回退到 slog.Default()）。由 core.LogConfig 在
// Init/Stop 时调用；其它使用者一般不需要直接调它。
func SetActiveHandlerProvider(provider handlerProvider) {
	if provider == nil {
		activeHandlerProvider.Store(nil)
		return
	}
	activeHandlerProvider.Store(&provider)
}

// activeHandler 返回当前应当写入的 handler。
func activeHandler() slog.Handler {
	if p := activeHandlerProvider.Load(); p != nil && *p != nil {
		if h := (*p)(); h != nil {
			return h
		}
	}
	return slog.Default().Handler()
}

// logWithSource 创建一条包含调用者源码位置的 slog 记录。
func logWithSource(level slog.Level, msg string, args ...any) {
	var pcs [1]uintptr
	runtime.Callers(3, pcs[:])
	r := slog.NewRecord(time.Now(), level, msg, pcs[0])
	r.Add(args...)
	_ = activeHandler().Handle(nil, r)
}

// LogDebug 以 debug 级别记录日志消息。如果 debug 未启用则为空操作。
func LogDebug(msg string, args ...any) {
	if !activeHandler().Enabled(nil, slog.LevelDebug) {
		return
	}
	logWithSource(slog.LevelDebug, msg, args...)
}

// LogInfo 以 info 级别记录日志消息。如果 info 未启用则为空操作。
func LogInfo(msg string, args ...any) {
	if !activeHandler().Enabled(nil, slog.LevelInfo) {
		return
	}
	logWithSource(slog.LevelInfo, msg, args...)
}

// LogWarn 以 warn 级别记录日志消息。如果 warn 未启用则为空操作。
func LogWarn(msg string, args ...any) {
	if !activeHandler().Enabled(nil, slog.LevelWarn) {
		return
	}
	logWithSource(slog.LevelWarn, msg, args...)
}

// LogError 以 error 级别记录日志消息。无论级别设置如何始终会记录。
func LogError(msg string, args ...any) {
	logWithSource(slog.LevelError, msg, args...)
}
