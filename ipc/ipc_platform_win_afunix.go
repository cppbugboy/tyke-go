//go:build windows

// Package ipc 的 Windows 平台绑定。
//
// Windows 从 10 (1803) 起支持 AF_UNIX（Windows 10 版本 17063+ 的实验支持，
// 1803 起进入正式支持），但**只支持文件系统路径**，不支持 Linux 的抽象命名
// 空间。因此：
//
//   - socket 路径落在 %TEMP%/tyke_<name>.sock（绝对路径）；
//   - 文件不会随进程退出自动删除，Start/Stop 各自负责清理残留；
//   - 路径用正斜杠：反斜杠在 AF_UNIX 的 sun_path 里会让 bind 返回 WSAEINVAL。
//
// 连接失败时（旧系统没有 AF_UNIX，或 Winsock 版本不足），
// createServerImpl/createClientConnectionImpl 会自动回退到命名管道实现
// （见 ipc_platform_win.go）。运行期是否可用由 afUnixProbe() 探测并缓存。
package ipc

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/cppbugboy/tyke-go/common"
)

// unixSocketName 返回 Windows AF_UNIX 的套接字文件路径。
//
// 必须用正斜杠：`C:\dir\a.sock` 在 bind 时返回 WSAEINVAL，`C:/dir/a.sock` 正常。
func unixSocketName(serverName string) string {
	dir := os.TempDir()
	path := filepath.Join(dir, "tyke_"+serverName+".sock")
	return strings.ReplaceAll(path, "\\", "/")
}

// unixNeedsSocketFile 表示服务端要自行创建/清理套接字文件。
// Windows 不会自动删除，恒为 true。
const unixNeedsSocketFile = true

// unixPeerCredentials 通过 SIO_AF_UNIX_GETPEERPID 取对端进程号。
//
// Windows 没有 uid/gid 概念，只填 Pid。取不到时返回 Valid=false，
// 上层据此决定是否拒绝——与命名管道实现（GetNamedPipeClientProcessId）
// 的失败语义一致。
func unixPeerCredentials(conn net.Conn) PeerCredentials {
	type syscallConn interface {
		SyscallConn() (syscall.RawConn, error)
	}
	sc, ok := conn.(syscallConn)
	if !ok {
		common.LogWarn("AF_UNIX conn does not expose SyscallConn(), peer pid unavailable")
		return PeerCredentials{}
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		common.LogWarn("SyscallConn failed", "error", err)
		return PeerCredentials{}
	}

	var pid uint32
	var ioctlErr error
	if ctrlErr := raw.Control(func(fd uintptr) {
		var got uint32
		ioctlErr = ws2ioctlGetPeerPid(uintptr(fd), &pid, &got)
	}); ctrlErr != nil {
		common.LogWarn("raw.Control failed", "error", ctrlErr)
		return PeerCredentials{}
	}
	if ioctlErr != nil {
		common.LogWarn("SIO_AF_UNIX_GETPEERPID failed", "error", ioctlErr)
		return PeerCredentials{}
	}
	return PeerCredentials{Valid: true, Pid: pid}
}

// SIO_AF_UNIX_GETPEERPID：取 AF_UNIX 对端进程号（Windows 10 1803+）。
//
// 值来自 ws2def.h；x/sys 当前版本没有导出它，硬编码并加注释说明来源。
const sioAfUnixGetPeerPid = 0x58000100

// ws2ioctlGetPeerPid 调用 WSAIoctl(SIO_AF_UNIX_GETPEERPID)。
func ws2ioctlGetPeerPid(fd uintptr, pid *uint32, got *uint32) error {
	const (
		solSocket = 0xFFFF
	)
	errno, _, _ := procWSAIoctl.Call(
		fd,
		uintptr(sioAfUnixGetPeerPid),
		0, 0, // 无输入缓冲
		uintptr(unsafe.Pointer(pid)),
		unsafe.Sizeof(*pid),
		uintptr(unsafe.Pointer(got)),
		0, 0,
	)
	if errno != 0 {
		return syscall.Errno(errno)
	}
	return nil
}

var (
	ws2lib       = syscall.NewLazyDLL("ws2_32.dll")
	procWSAIoctl = ws2lib.NewProc("WSAIoctl")

	// afUnixSupported 缓存探测结果：AF_UNIX 的可用性是进程级常量，
	// 每次 Start/Connect 都探测会白白多一次 socket 调用。
	afUnixSupported     bool
	afUnixProbed        bool
	afUnixProbeMu       sync.Mutex
	afUnixProbeDisabled bool
)

// SetAFUnixEnabled 显式关闭 AF_UNIX（强制走命名管道）。
//
// 用于：宿主在含 AF_UNIX 的 Windows 上仍希望与旧版对端保持一致的传输形态，
// 或在 AF_UNIX 实现有问题的系统上规避。
func SetAFUnixEnabled(enabled bool) {
	afUnixProbeMu.Lock()
	defer afUnixProbeMu.Unlock()
	afUnixProbed = true
	afUnixProbeDisabled = !enabled
	afUnixSupported = enabled
}

// AFUnixAvailable 报告当前进程能否使用 AF_UNIX 传输。
//
// 探测方式：创建 AF_UNIX socket 并在临时目录 bind 一个探测文件。
// 成功即说明系统支持（Windows 10 1803+ 且 Winsock 正常）；失败则永久回退
// 命名管道。探测结果在进程内缓存。
func AFUnixAvailable() bool {
	afUnixProbeMu.Lock()
	defer afUnixProbeMu.Unlock()
	if afUnixProbed {
		return afUnixSupported && !afUnixProbeDisabled
	}
	afUnixProbed = true
	afUnixSupported = probeAFUnix()
	if afUnixSupported {
		common.LogInfo("AF_UNIX transport available, using unix domain sockets")
	} else {
		common.LogInfo("AF_UNIX unavailable on this system, falling back to named pipes")
	}
	return afUnixSupported
}

// probeAFUnix 实际创建一次 AF_UNIX 监听，确认系统支持。
//
// 用 net.ListenUnix 而不是直接 syscall：Go 的 syscall 包在 Windows 上没有
// SYS_SOCKET/SYS_BIND，而 net 包已封装好 AF_UNIX 的 bind 路径。
func probeAFUnix() bool {
	path := unixSocketName("probe_" + strconv.Itoa(os.Getpid()))
	_ = os.Remove(path)
	addr := &net.UnixAddr{Name: path, Net: "unix"}
	ln, err := net.ListenUnix("unix", addr)
	_ = os.Remove(path)
	if err != nil {
		return false
	}
	_ = ln.Close()
	_ = os.Remove(path)
	return true
}

// createClientConnectionImpl 在 AF_UNIX 可用时用它，否则回退命名管道。
func createClientConnectionImpl() ClientConnection {
	if AFUnixAvailable() {
		return &clientConnectionImplUnix{}
	}
	return newClientConnectionImplWin()
}

// createServerImpl 在 AF_UNIX 可用时用它，否则回退命名管道。
func createServerImpl() Server {
	if AFUnixAvailable() {
		return newServerImplUnix()
	}
	return newServerImplWin()
}
