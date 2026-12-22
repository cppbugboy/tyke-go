// Package exampleutil 提供各示例共用的小工具。
//
// 这里只放与 tyke 无关的"程序杂务"（等待 Ctrl+C），让示例正文专注于
// 框架本身的用法：
//
//	// 服务端起好后阻塞，Ctrl+C 时优雅关闭。
//	exampleutil.WaitForStopSignal()
//	_ = framework.Shutdown()
package exampleutil

import (
	"os"
	"os/signal"
	"syscall"
)

// WaitForStopSignal 阻塞直到收到 Ctrl+C（SIGINT）或 SIGTERM。
//
// 示例服务端没有业务循环要跑，它存在只是为了被客户端连接；收到信号后
// 退出阻塞、按正常顺序 Shutdown，能顺带演示"优雅关闭"的写法。
func WaitForStopSignal() {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
}
