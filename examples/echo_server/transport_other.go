//go:build !windows

package main

import "fmt"

func selectTransport(choice string) error {
	switch choice {
	case "auto", "afunix", "":
		return nil
	case "pipe":
		return fmt.Errorf("Windows 命名管道仅在 Windows 可用")
	default:
		return fmt.Errorf("未知 transport %q（期望 auto|afunix|pipe）", choice)
	}
}

func transportName() string { return "unix domain socket (epoll)" }
