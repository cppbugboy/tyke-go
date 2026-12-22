// Package core implements the Tyke framework kernel.
//
// This file provides the Tyke logging system: a singleton LogConfig that wraps
// slog with file rotation via lumberjack. It supports console + file output,
// configurable log levels, and log file size/count management.
package core

import (
	"io"
	"log/slog"
	"os"
	"sync"

	"github.com/cppbugboy/tyke-go/common"
	"gopkg.in/natefinch/lumberjack.v2"
)

// LogInitOptions 控制日志初始化时的"侵入程度"
//
// 与 C++ 侧 `LogInitOptions` 的字段对照：
//
//	InstallAsDefault  ↔ install_as_default
//	EnableConsole     ↔ enable_console
//	EnableFile        ↔ enable_file
//	（无）            ↔ shutdown_spdlog_on_stop
//
// 最后一项**不需要**对应物：Go 的 Stop 只关自己持有的 lumberjack/文件句柄，
// Go 没有"销毁进程级全局 logger"这种动作，天然等价于
// shutdown_spdlog_on_stop = false。
type LogInitOptions struct {
	// InstallAsDefault 为 true 时才把自己注册为 slog 的默认 logger。
	InstallAsDefault bool

	// EnableConsole 是否输出到标准输出。
	EnableConsole bool

	// EnableFile 是否写入文件（false 时即使给了路径也不建文件）。
	EnableFile bool
}

// DefaultLogInitOptions 返回"作为三方库嵌入宿主"时的推荐选项：
// 只写自己的文件、不动宿主的默认 logger。
func DefaultLogInitOptions() LogInitOptions {
	return LogInitOptions{InstallAsDefault: false, EnableConsole: true, EnableFile: true}
}

// LogConfig manages the framework's logging configuration and lifecycle.
type LogConfig struct {
	logger           *slog.Logger
	file             *os.File
	multiWriter      io.Writer
	lumberjackWriter *lumberjack.Logger
	// installAsDefault 记录本实例是否接管了全局 slog 默认 logger
	installAsDefault bool
}

var (
	tykeLogInstance *LogConfig
	tykeLogOnce     sync.Once
)

// GetTykeLogInstance returns the singleton LogConfig instance.
func GetTykeLogInstance() *LogConfig {
	tykeLogOnce.Do(func() {
		tykeLogInstance = &LogConfig{}
	})
	return tykeLogInstance
}

// GetLogger 返回 tyke 自己的 logger
//
// 未初始化时返回 nil。上层若把 InstallAsDefault 设为 false，就需要用它
// 来观测 tyke 的日志。
func (t *LogConfig) GetLogger() *slog.Logger {
	return t.logger
}

// InitWithOptions 是带选项的初始化
//
// InstallAsDefault=false 时不调用 slog.SetDefault，宿主的全局 logger 完全
// 不受影响；Stop() 也只关自己的 sink。
func (t *LogConfig) InitWithOptions(logPath string, logLevel string, fileSizeMb uint32, fileCount uint32,
	options LogInitOptions) common.BoolResult {
	if t.logger != nil {
		t.SetLogLevel(logLevel)
		// 与 C++ 侧重入分支一致——本次调用的选项必须生效。
		t.installAsDefault = options.InstallAsDefault
		if t.installAsDefault {
			slog.SetDefault(t.logger)
		}
		// SetLogLevel 会重建 logger 对象，provider 必须继续返回**当前**实例。
		common.SetActiveHandlerProvider(func() slog.Handler {
			if t.logger == nil {
				return nil
			}
			return t.logger.Handler()
		})
		return common.OkBool(true)
	}

	var writers []io.Writer
	if options.EnableConsole {
		writers = append(writers, os.Stdout)
	}

	if options.EnableFile && logPath != "" {
		if fileSizeMb > 0 {
			t.lumberjackWriter = &lumberjack.Logger{
				Filename:   logPath,
				MaxSize:    int(fileSizeMb),
				MaxBackups: int(fileCount),
				Compress:   true,
			}
			writers = append(writers, t.lumberjackWriter)
		} else {
			f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
			if err != nil {
				return common.ErrBool("Failed to initialize log system: " + err.Error())
			}
			t.file = f
			writers = append(writers, f)
		}
	}

	if len(writers) == 0 {
		return common.ErrBool("log init requires at least one sink (console or file)")
	}

	multiWriter := io.MultiWriter(writers...)
	t.multiWriter = multiWriter
	handler := slog.NewTextHandler(multiWriter, &slog.HandlerOptions{Level: slog.LevelDebug})
	t.logger = slog.New(handler)
	// 只有明确要求时才接管全局默认 logger。
	t.installAsDefault = options.InstallAsDefault
	if t.installAsDefault {
		slog.SetDefault(t.logger)
	}

	t.SetLogLevel(logLevel)

	common.SetActiveHandlerProvider(func() slog.Handler {
		if t.logger == nil {
			return nil
		}
		return t.logger.Handler()
	})

	common.LogInfo("Tyke log system initialized", "path", logPath, "level", logLevel,
		"install_as_default", options.InstallAsDefault)
	return common.OkBool(true)
}

// IsInitialized returns true if the logger has been successfully initialized.
func (t *LogConfig) IsInitialized() bool {
	return t.logger != nil
}

// SetLogLevel changes the log level of the running logger. Accepted values are
// "debug", "info", "warn", and "error". Unknown values default to "info".
func (t *LogConfig) SetLogLevel(logLevel string) {
	if t.logger == nil {
		return
	}
	var level slog.Level
	switch logLevel {
	case "debug":
		level = slog.LevelDebug
	case "info":
		level = slog.LevelInfo
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	w := t.multiWriter
	if w == nil {
		w = os.Stdout
	}
	handler := slog.NewTextHandler(w, &slog.HandlerOptions{Level: level})
	t.logger = slog.New(handler)
	// 只在接管了默认 logger 的前提下保持同步，否则调用方改级别
	// 也不该顺带改写宿主的全局默认 logger。
	if t.installAsDefault {
		slog.SetDefault(t.logger)
	}
}

// Stop gracefully shuts down the logging system, closing file handles and the
// lumberjack rotator if active.
func (t *LogConfig) Stop() {
	if t.logger != nil {
		common.LogInfo("Tyke log system shutting down")
		// 先注销 provider，再关 sink —— 否则并发中的 common.Log*
		// 可能写进一个已关闭的文件句柄。
		common.SetActiveHandlerProvider(nil)
		if t.lumberjackWriter != nil {
			t.lumberjackWriter.Close()
			t.lumberjackWriter = nil
		}
		if t.file != nil {
			err := t.file.Close()
			if err != nil {
				common.LogError("Failed to close log file", "error", err)
			}
			t.file = nil
		}
		t.logger = nil
	}
}
