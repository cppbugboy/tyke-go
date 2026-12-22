// Package common 提供共享类型定义。
//
// 本文件提供运行时版本信息。
package common

import "fmt"

// 版本号来自构建时的 -ldflags 注入（见 build.py / 发布脚本）：
//
//	go build -ldflags "-X github.com/cppbugboy/tyke-go/common.VersionMajor=1 \
//	                   -X github.com/cppbugboy/tyke-go/common.VersionMinor=0 \
//	                   -X github.com/cppbugboy/tyke-go/common.VersionPatch=0"
//
// 未注入时回落到 `dev`：让"没打版本号"显性可见，而不是谎报 0.0.0。
// **不要在源码里写死版本号**——两处各写一份必然漂移，而生产排障时要回答的
// 第一个问题就是"这个进程跑的是哪个版本"。
var (
	// VersionMajor 主版本号。
	VersionMajor = "dev"
	// VersionMinor 次版本号。
	VersionMinor = ""
	// VersionPatch 修订号。
	VersionPatch = ""
)

// Version 返回完整版本字符串。
//
// 未注入版本号时返回 "dev"，不拼出 "dev.0.0" 这种看着像版本号的假值。
func Version() string {
	if VersionMinor == "" && VersionPatch == "" {
		return VersionMajor
	}
	if VersionPatch == "" {
		return fmt.Sprintf("%s.%s", VersionMajor, VersionMinor)
	}
	return fmt.Sprintf("%s.%s.%s", VersionMajor, VersionMinor, VersionPatch)
}
