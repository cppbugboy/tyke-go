package core

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cppbugboy/tyke-go/common"
)

// tempLogPath 生成一个测试专用的临时日志路径。
func tempLogPath(t *testing.T, tag string) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "tyke_"+tag+".log")
}

func TestLog_DefaultOptionsDoNotHijackHostLogger(t *testing.T) {
	// 模拟宿主：自己装一个默认 logger 并记下它的指针。
	hostSink := &countingHandler{}
	hostLogger := slog.New(hostSink)
	before := slog.Default()
	slog.SetDefault(hostLogger)
	t.Cleanup(func() { slog.SetDefault(before) })

	config := &LogConfig{}
	options := DefaultLogInitOptions()
	if options.InstallAsDefault {
		t.Fatal("DefaultLogInitOptions must not install as default")
	}
	result := config.InitWithOptions(tempLogPath(t, "n10"), "info", 1, 1, options)
	if !result.HasValue() {
		t.Fatalf("InitWithOptions failed: %s", result.Err)
	}
	defer config.Stop()

	// 核心断言：宿主的默认 logger 一个字节都没被动过。
	if slog.Default() != hostLogger {
		t.Fatal("tyke hijacked the host default slog logger")
	}
	// tyke 仍然创建并暴露了自己的 logger，供上层观测。
	if config.GetLogger() == nil {
		t.Fatal("tyke logger must still be created")
	}
	if config.GetLogger() == hostLogger {
		t.Fatal("tyke logger must be its own instance, not the host's")
	}

	// 宿主写日志仍然走宿主自己的 handler。
	hostSink.reset()
	slog.Info("host message")
	if hostSink.count == 0 {
		t.Fatal("host logger stopped receiving records after tyke init")
	}
}

func TestLog_StopDoesNotDestroyHostLogger(t *testing.T) {
	hostLogger := slog.New(&countingHandler{})
	before := slog.Default()
	slog.SetDefault(hostLogger)
	t.Cleanup(func() { slog.SetDefault(before) })

	config := &LogConfig{}
	if r := config.InitWithOptions(tempLogPath(t, "n10_stop"), "info", 1, 1, DefaultLogInitOptions()); !r.HasValue() {
		t.Fatalf("init failed: %s", r.Err)
	}
	config.Stop()

	// Stop() 之后宿主的 logger 必须仍然可用。
	if slog.Default() != hostLogger {
		t.Fatal("tyke Stop() replaced the host default logger")
	}
	slog.Info("host still alive")
	if config.GetLogger() != nil {
		t.Fatal("tyke logger should be released after Stop")
	}
}

func TestLog_InitWithOptionsInstallsAsDefault(t *testing.T) {
	// 显式 InstallAsDefault=true 时才接管全局默认 logger（框架入口使用）。
	before := slog.Default()
	t.Cleanup(func() { slog.SetDefault(before) })
	// 先把默认 logger 换成一个可识别的，方便判断是否被接管。
	slog.SetDefault(slog.New(&countingHandler{}))

	config := &LogConfig{}
	options := LogInitOptions{InstallAsDefault: true, EnableConsole: true, EnableFile: true}
	if r := config.InitWithOptions(tempLogPath(t, "n10_default"), "info", 1, 1, options); !r.HasValue() {
		t.Fatalf("InitWithOptions failed: %s", r.Err)
	}
	defer config.Stop()

	if slog.Default() != config.GetLogger() {
		t.Fatal("InstallAsDefault=true must install tyke logger as default")
	}
}

func TestLog_RequiresAtLeastOneSink(t *testing.T) {
	config := &LogConfig{}
	options := DefaultLogInitOptions()
	options.EnableConsole = false
	options.EnableFile = false
	result := config.InitWithOptions(tempLogPath(t, "n10_none"), "info", 1, 1, options)
	if result.HasValue() {
		config.Stop()
		t.Fatal("init without any sink must fail")
	}
	if config.IsInitialized() {
		t.Fatal("failed init must not leave the logger initialized")
	}
}

func TestLog_FileSinkActuallyWrites(t *testing.T) {
	path := tempLogPath(t, "n10_write")
	config := &LogConfig{}
	options := LogInitOptions{InstallAsDefault: false, EnableConsole: false, EnableFile: true}
	if r := config.InitWithOptions(path, "info", 1, 1, options); !r.HasValue() {
		t.Fatalf("init failed: %s", r.Err)
	}
	config.GetLogger().Info("written-by-tyke")
	config.Stop()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read log file failed: %v", err)
	}
	if len(data) == 0 {
		t.Fatal("log file is empty — file sink did not work")
	}
}

// countingHandler 是最小的 slog.Handler 实现，用来观测"是否收到记录"。
type countingHandler struct {
	count int
}

func (h *countingHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }

func (h *countingHandler) Handle(_ context.Context, _ slog.Record) error {
	h.count++
	return nil
}

func (h *countingHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *countingHandler) WithGroup(_ string) slog.Handler      { return h }
func (h *countingHandler) reset()                               { h.count = 0 }

func TestLog_EmbeddedModeRoutesInternalLogs(t *testing.T) {
	hostLogger := slog.New(&countingHandler{})
	before := slog.Default()
	slog.SetDefault(hostLogger)
	t.Cleanup(func() {
		slog.SetDefault(before)
		common.SetActiveHandlerProvider(nil)
	})

	path := tempLogPath(t, "p2_6")
	config := &LogConfig{}
	options := LogInitOptions{InstallAsDefault: false, EnableConsole: false, EnableFile: true}
	if r := config.InitWithOptions(path, "debug", 1, 1, options); !r.HasValue() {
		t.Fatalf("init failed: %s", r.Err)
	}
	defer config.Stop()

	// 内部日志（库自己的诊断）必须落进 tyke 的文件
	common.LogInfo("p2-6-internal-marker")

	// 宿主默认 logger 不应被接管
	if slog.Default() != hostLogger {
		t.Fatal("embedded mode must not replace the host default logger")
	}

	config.Stop()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read tyke log failed: %v", err)
	}
	if !strings.Contains(string(data), "p2-6-internal-marker") {
		t.Fatalf("internal log did not reach tyke's own sink; file content=%q", string(data))
	}
}

func TestLog_ReInitReappliesOptions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "reinit.log")

	lc := &LogConfig{}
	if r := lc.InitWithOptions(path, "debug", 1, 1, LogInitOptions{
		InstallAsDefault: true,
		EnableConsole:    false,
		EnableFile:       true,
	}); !r.HasValue() {
		t.Fatalf("first init failed: %s", r.Err)
	}
	if !lc.installAsDefault {
		t.Fatal("first init should have installed as default")
	}

	// 重入时以本次调用的选项为准：不再接管默认 logger。
	if r := lc.InitWithOptions(path, "warn", 1, 1, LogInitOptions{
		InstallAsDefault: false,
		EnableConsole:    false,
		EnableFile:       true,
	}); !r.HasValue() {
		t.Fatalf("re-init failed: %s", r.Err)
	}
	if lc.installAsDefault {
		t.Fatal("re-init with InstallAsDefault=false must clear the flag")
	}
	lc.Stop()
}
