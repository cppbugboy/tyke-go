package common

import "testing"

// TestProtocolLimitsMatchDoc 锁定 PROTOCOL.md §8 承诺的四个长度上限与
// 分片/批量常量。core 与 ipc 两层都引用这些常量，任何改动都必须同时
// 更新协议文档与 C++ 侧的 protocol_limits.h。
func TestProtocolLimitsMatchDoc(t *testing.T) {
	cases := []struct {
		name string
		got  int
		want int
	}{
		{"MaxMetadataLen", MaxMetadataLen, 262144},
		{"MaxContentLen", MaxContentLen, 1048576},
		{"MaxFramePayloadLen", MaxFramePayloadLen, 1048576},
		{"MaxMessageLen", MaxMessageLen, 1048576},
		{"FragmentChunkSize", FragmentChunkSize, 65536},
		{"MaxBatchCount", MaxBatchCount, 1024},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
}

// TestProtocolLimitsOrdering 验证四个上限之间的既有关系不会被误改：
// 元数据上限小于内容上限；整条消息上限不小于 28B 头 + 内容上限的关系
// 由编码侧另行校验，这里只断言单调性。
func TestProtocolLimitsOrdering(t *testing.T) {
	if MaxMetadataLen >= MaxContentLen {
		t.Fatalf("MaxMetadataLen(%d) should be smaller than MaxContentLen(%d)", MaxMetadataLen, MaxContentLen)
	}
	if MaxMessageLen < MaxContentLen {
		t.Fatalf("MaxMessageLen(%d) must not be smaller than MaxContentLen(%d)", MaxMessageLen, MaxContentLen)
	}
}
