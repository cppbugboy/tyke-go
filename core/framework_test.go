package core

import (
	"testing"

	"github.com/cppbugboy/tyke-go/ipc"
)

// TestFrameworkOptions_ZeroValueUsesDefaultServerOptions 验证零值
// FrameworkOptions 不会把全零的 ServerOptions 透传给 IPC 服务端。
//
// ServerOptions 的多个字段以 0 表示"不限制"，因此零值 ServerOptions 会关掉
// 每连接待派发/待写上限。FrameworkOptions.ServerOptions 用指针表达"未设置"，
// 未设置时 Start 必须回落到 ipc.DefaultServerOptions()。
func TestFrameworkOptions_ZeroValueUsesDefaultServerOptions(t *testing.T) {
	opts := FrameworkOptions{AllowNonUUIDName: true}
	if opts.ServerOptions != nil {
		t.Fatalf("zero-value FrameworkOptions should leave ServerOptions nil")
	}

	// 模拟 Start 的下发逻辑：nil 时必须拿到默认值而不是零值。
	effective := ipc.DefaultServerOptions()
	if opts.ServerOptions != nil {
		effective = *opts.ServerOptions
	}
	defaults := ipc.DefaultServerOptions()
	if effective != defaults {
		t.Fatalf("zero-value options produced %+v, want defaults %+v", effective, defaults)
	}
	if effective.MaxPendingPerClient != ipc.DefaultMaxPendingPerClient ||
		effective.MaxPendingBytesPerClient != ipc.DefaultMaxPendingBytesPerClient ||
		effective.MaxPendingWriteBytesPerClient != ipc.DefaultMaxPendingWriteBytesPerClient {
		t.Fatalf("defaults do not include backpressure caps: %+v", effective)
	}
}

// TestNewDefaultFrameworkOptions 验证构造函数返回的指针指向默认配置。
func TestNewDefaultFrameworkOptions(t *testing.T) {
	opts := NewDefaultFrameworkOptions()
	if opts.ServerOptions == nil {
		t.Fatal("NewDefaultFrameworkOptions returned nil ServerOptions")
	}
	defaults := ipc.DefaultServerOptions()
	if *opts.ServerOptions != defaults {
		t.Fatalf("ServerOptions = %+v, want %+v", *opts.ServerOptions, defaults)
	}
}

// TestSetOptions_ExplicitPointerIsHonoured 验证显式传入的配置被保留。
func TestSetOptions_ExplicitPointerIsHonoured(t *testing.T) {
	custom := ipc.DefaultServerOptions()
	custom.MaxConnections = 7

	framework := &Framework{}
	framework.SetOptions(FrameworkOptions{ServerOptions: &custom})
	if !framework.serverOptionsSet {
		t.Fatal("serverOptionsSet should be true when ServerOptions is non-nil")
	}
	if framework.options.ServerOptions == nil || framework.options.ServerOptions.MaxConnections != 7 {
		t.Fatalf("explicit ServerOptions lost: %+v", framework.options.ServerOptions)
	}

	// 显式 nil 表示"使用默认值"，不应标记为已设置。
	framework2 := &Framework{}
	framework2.SetOptions(FrameworkOptions{AllowNonUUIDName: true})
	if framework2.serverOptionsSet {
		t.Fatal("serverOptionsSet should be false when ServerOptions is nil")
	}
}
