// Package common 提供共享工具函数。
//
// 本文件定义了通用辅助函数：UUID 生成、
// 时间戳格式化、UUID 验证和临时目录获取。
package common

import (
	"crypto/rand"
	"fmt"
	"os"
	"regexp"
	"time"
)

// uuidRegex 匹配标准 UUID v4 格式（可带花括号）。
var uuidRegex = regexp.MustCompile(`^{?[0-9a-fA-F]{8}-([0-9a-fA-F]{4}-){3}[0-9a-fA-F]{12}}?$`)

// GenerateUUID 生成一个随机的 UUID v4 字符串。
// 如果 crypto/rand 失败，则回退到基于时间戳的字符串。
func GenerateUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		LogError("crypto/rand.Read failed", "error", err)
		return fmt.Sprintf("fallback-%d", time.Now().UnixNano())
	}
	// 设置 UUID v4 的版本和变体位。
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	uuid := fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
	return uuid
}

// GenerateTimestamp 返回当前 UTC 时间的 ISO 8601 字符串，精确到毫秒。
func GenerateTimestamp() string {
	now := time.Now().UTC()
	ms := now.UnixMilli() % 1000
	return fmt.Sprintf("%s.%03dZ", now.Format("2006-01-02T15:04:05"), ms)
}

// IsValidUUID 检查字符串是否为合法的 UUID 格式。
func IsValidUUID(uuid string) bool {
	return uuidRegex.MatchString(uuid)
}

// GetTempDir 返回操作系统临时目录路径。
func GetTempDir() string {
	temp := os.TempDir()
	if temp == "" {
		LogWarn("Failed to get temp dir")
		return ""
	}
	LogDebug("temp dir", "dir", temp)
	return temp
}

// MaxServerNameLen 是 IPC 服务名的长度上限
//
// Windows 命名管道路径形如 `\\.\pipe\<name>`，整条路径受 256 字符限制；
// Linux 抽象域套接字 `\0tyke_<name>` 受 sun_path(108) 限制。取两者交集
// 并留出前缀余量，统一为 64 —— 与 C++ 侧 tyke::utils::kMaxServerNameLen 一致。
const MaxServerNameLen = 64

// ServerNameError 是服务名校验的具体原因
type ServerNameError int

const (
	ServerNameOK ServerNameError = iota
	ServerNameEmpty
	ServerNameTooLong
	ServerNameInvalidChar
)

// String 便于日志与错误串直接使用。
func (e ServerNameError) String() string {
	switch e {
	case ServerNameOK:
		return "ok"
	case ServerNameEmpty:
		return "empty server name"
	case ServerNameTooLong:
		return "server name too long"
	case ServerNameInvalidChar:
		return "server name contains an illegal character"
	default:
		return "unknown server name error"
	}
}

// ValidateServerName 详细校验 IPC 服务名，返回具体原因与可读描述。
//
// 规则与 C++ 的 tyke::utils::ValidateServerName 逐条一致：
// 非空、长度 <= MaxServerNameLen、仅允许 [A-Za-z0-9_-]。
func ValidateServerName(name string) (ServerNameError, string) {
	if name == "" {
		return ServerNameEmpty, "server name is empty"
	}
	if len(name) > MaxServerNameLen {
		return ServerNameTooLong, fmt.Sprintf(
			"server name too long: %d > %d (Windows pipe path is limited to 256 chars, Linux sun_path to 108)",
			len(name), MaxServerNameLen)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlnum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlnum && c != '_' && c != '-' {
			return ServerNameInvalidChar, fmt.Sprintf(
				"illegal character %q at offset %d; allowed: [A-Za-z0-9_-]", c, i)
		}
	}
	return ServerNameOK, ""
}
