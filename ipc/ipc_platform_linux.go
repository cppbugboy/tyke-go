//go:build linux

// Package ipc 的 Linux 平台绑定：抽象命名空间套接字 + SO_PEERCRED。
//
// 除下面三个小符号外，Unix 套接字的客户端/服务端实现与 Windows 的
// AF_UNIX 版本完全共用（见 ipc_platform_unix.go）。
package ipc

import (
	"net"
	"syscall"

	"github.com/cppbugboy/tyke-go/common"
)

// unixSocketName 返回 Linux 抽象命名空间地址。
//
// 以 NUL 开头表示抽象命名空间：不落盘、进程退出自动消失，因此不需要清理。
func unixSocketName(serverName string) string {
	return "\x00" + "tyke_" + serverName
}

// unixNeedsSocketFile 表示服务端是否要自行创建/清理套接字文件。
// Linux 抽象命名空间不落盘，恒为 false。
const unixNeedsSocketFile = false

// unixPeerCredentials 通过 SO_PEERCRED 取对端身份（内核保证，不可伪造）。
func unixPeerCredentials(conn net.Conn) PeerCredentials {
	type syscallConn interface {
		SyscallConn() (syscall.RawConn, error)
	}
	sc, ok := conn.(syscallConn)
	if !ok {
		common.LogWarn("Unix conn does not expose SyscallConn(), peer creds unavailable")
		return PeerCredentials{}
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		common.LogWarn("SyscallConn failed", "error", err)
		return PeerCredentials{}
	}
	var creds PeerCredentials
	var sockErr error
	if ctrlErr := raw.Control(func(fd uintptr) {
		ucred, credErr := syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
		if credErr != nil {
			sockErr = credErr
			return
		}
		creds = PeerCredentials{
			Valid: true,
			Pid:   uint32(ucred.Pid),
			Uid:   ucred.Uid,
			Gid:   ucred.Gid,
		}
	}); ctrlErr != nil {
		common.LogWarn("raw.Control failed", "error", ctrlErr)
		return PeerCredentials{}
	}
	if sockErr != nil {
		common.LogWarn("SO_PEERCRED failed", "error", sockErr)
		return PeerCredentials{}
	}
	return creds
}

func createClientConnectionImpl() ClientConnection {
	return &clientConnectionImplUnix{}
}

func createServerImpl() Server {
	return newServerImplUnix()
}
