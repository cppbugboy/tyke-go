// Package common 的工具函数测试。
package common

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"
)

var uuidV4Shape = regexp.MustCompile(
	`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestGenerateUUID_ShapeAndUniqueness(t *testing.T) {
	seen := make(map[string]struct{}, 1000)
	for i := 0; i < 1000; i++ {
		id := GenerateUUID()
		if !uuidV4Shape.MatchString(id) {
			t.Fatalf("GenerateUUID() = %q, want RFC 4122 v4 shape", id)
		}
		if !IsValidUUID(id) {
			t.Fatalf("IsValidUUID(%q) = false, want true", id)
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("GenerateUUID() produced a duplicate: %q", id)
		}
		seen[id] = struct{}{}
	}
}

func TestIsValidUUID_RejectsMalformed(t *testing.T) {
	bad := []string{
		"",
		"not-a-uuid",
		"1879b1d8-8ab0-4542-8421",               // 太短
		"1879b1d8-8ab0-4542-8421-8d845eca65870", // 太长
		"1879b1d8-8ab0-4542-8421-8d845eca658g",  // 非十六进制
		"1879b1d88ab04542-8421-8d845eca6587-0000", // 连字符位置错
		" 1879b1d8-8ab0-4542-8421-8d845eca6587",   // 前导空格
	}
	for _, s := range bad {
		if IsValidUUID(s) {
			t.Errorf("IsValidUUID(%q) = true, want false", s)
		}
	}
}

func TestGenerateTimestamp_ISO8601(t *testing.T) {
	ts := GenerateTimestamp()
	// 与 C++ 侧格式一致：YYYY-MM-DDTHH:MM:SS.mmmZ（UTC）。
	layout := "2006-01-02T15:04:05.000Z"
	parsed, err := time.Parse(layout, ts)
	if err != nil {
		t.Fatalf("GenerateTimestamp() = %q, not in %q: %v", ts, layout, err)
	}
	if delta := time.Since(parsed); delta < -time.Minute || delta > 2*time.Minute {
		t.Fatalf("GenerateTimestamp() = %q, which is %v away from now", ts, delta)
	}
}

func TestGetTempDir_NonEmptyAbsolute(t *testing.T) {
	dir := GetTempDir()
	if dir == "" {
		t.Fatal("GetTempDir() = empty")
	}
	if !filepath.IsAbs(dir) {
		// Windows 上 os.TempDir 可能是相对路径；退而校验它可被 os.Stat 到。
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("GetTempDir() = %q is neither absolute nor existing: %v", dir, err)
		}
	}
}

func TestValidateServerName(t *testing.T) {
	good := []string{"spike-bus", "spike_bus_1", "a", "A0_-"}
	for _, s := range good {
		if errCode, detail := ValidateServerName(s); errCode != ServerNameOK {
			t.Errorf("ValidateServerName(%q) = %v (%s), want ServerNameOK", s, errCode, detail)
		}
	}

	// 点号是**非法**的：服务名只允许 [A-Za-z0-9_-]（与 C++ 侧一致）。
	bad := []string{"", "has space", "has/slash", "has\\backslash", "中文", "org.example.Calc"}
	for _, s := range bad {
		if errCode, detail := ValidateServerName(s); errCode == ServerNameOK {
			t.Errorf("ValidateServerName(%q) = OK, want an error", s)
		} else if detail == "" {
			t.Errorf("ValidateServerName(%q) returned empty detail", s)
		}
	}

	// 长度上限 64（与 C++ 侧 kMaxServerNameLen 一致）。
	tooLong := make([]byte, 65)
	for i := range tooLong {
		tooLong[i] = 'a'
	}
	if errCode, _ := ValidateServerName(string(tooLong)); errCode != ServerNameTooLong {
		t.Errorf("ValidateServerName(65 chars) = %v, want ServerNameTooLong", errCode)
	}
	if errCode, _ := ValidateServerName(string(tooLong[:64])); errCode != ServerNameOK {
		t.Errorf("ValidateServerName(64 chars) = %v, want ServerNameOK", errCode)
	}
}
