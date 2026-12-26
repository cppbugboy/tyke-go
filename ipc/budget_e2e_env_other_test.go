//go:build !windows

package ipc

import "testing"

// forceBudgetBackendFromEnv 在非 Windows 平台无后端切换需求（仅域套接字）。
func forceBudgetBackendFromEnv(t *testing.T) {
	t.Helper()
}

// budgetBackendIsAFUnix 报告当前后端是否为域套接字（非 Windows 恒为 true）。
func budgetBackendIsAFUnix() bool {
	return true
}
