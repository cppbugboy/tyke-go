//go:build windows

package main

import (
	"fmt"

	"github.com/cppbugboy/tyke-go/ipc"
)

func selectTransport(choice string) error {
	switch choice {
	case "auto", "":
		return nil
	case "pipe":
		ipc.SetAFUnixEnabled(false)
		return nil
	case "afunix":
		if !ipc.AFUnixAvailable() {
			return fmt.Errorf("AF_UNIX unavailable, cannot use -transport afunix")
		}
		return nil
	default:
		return fmt.Errorf("未知 transport %q（期望 auto|afunix|pipe）", choice)
	}
}

func transportName() string {
	if ipc.AFUnixAvailable() {
		return "AF_UNIX (IOCP)"
	}
	return "named pipe (IOCP)"
}
