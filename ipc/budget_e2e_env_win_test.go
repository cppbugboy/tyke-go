//go:build windows

package ipc

import (
	"os"
	"testing"
)

// forceBudgetBackendFromEnv 让同一套预算端到端用例在 Windows 上可分别覆盖
// 两个后端：设置 TYKE_DISABLE_AFUNIX=1（或任意非 "0" 值）时强制走命名管道，
// 否则走 AF_UNIX（系统支持时）。
func forceBudgetBackendFromEnv(t *testing.T) {
	t.Helper()
	if v := os.Getenv("TYKE_DISABLE_AFUNIX"); v != "" && v != "0" {
		SetAFUnixEnabled(false)
		t.Cleanup(func() { SetAFUnixEnabled(true) })
	}
}

// budgetBackendIsAFUnix 报告当前进程选用的服务端后端是否为 AF_UNIX。
// Linux 与 Windows AF_UNIX 上过载回包应先于关闭送达；命名管道关闭时没有
// 半关闭语义，不强制回包送达（与 C++/Rust 用例判据一致）。
func budgetBackendIsAFUnix() bool {
	return AFUnixAvailable()
}
