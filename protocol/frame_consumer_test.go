package protocol

import (
	"encoding/binary"
	"testing"

	"github.com/cppbugboy/tyke-go/common"
)

func TestBuildFrame_RejectsOverLimitPayload(t *testing.T) {
	if f := BuildFrame(MsgData, make([]byte, MaxFramePayloadLen+1)); f != nil {
		t.Fatalf("BuildFrame over limit returned %d bytes, want nil", len(f))
	}
	if _, err := BuildFrameChecked(MsgData, make([]byte, MaxFramePayloadLen+1)); err == nil {
		t.Fatal("BuildFrameChecked over limit: want error")
	}
	f, err := BuildFrameChecked(MsgData, make([]byte, MaxFramePayloadLen))
	if err != nil || len(f) != int(FrameHeaderSize)+int(MaxFramePayloadLen) {
		t.Fatalf("BuildFrameChecked at limit: len=%d err=%v", len(f), err)
	}
	if got := DecodeU32(f); got != MaxFramePayloadLen+1 {
		t.Fatalf("total_len = %d, want %d", got, MaxFramePayloadLen+1)
	}
}

func TestBuildBatchPayload_Boundaries(t *testing.T) {
	// 单条恰好 1MiB：加上 4B 长度前缀超帧上限 → 拒绝。
	if _, err := BuildBatchPayload([][]byte{make([]byte, MaxMessageSize)}); err == nil {
		t.Fatal("single 1MiB sub-message in batch must be rejected (4B prefix overflows frame limit)")
	}
	// 4 条各 (256KiB - 4)：总长 4*(4+262140) = 1MiB 恰好合法。
	sub := make([]byte, 262140)
	msgs := [][]byte{sub, sub, sub, sub}
	out, err := BuildBatchPayload(msgs)
	if err != nil {
		t.Fatalf("batch at exact frame limit: %v", err)
	}
	if uint32(len(out)) != MaxFramePayloadLen {
		t.Fatalf("batch payload len = %d, want %d", len(out), MaxFramePayloadLen)
	}
	// 再加一字节 → 拒绝，且不做截断构建。
	big := make([]byte, 262141)
	if _, err := BuildBatchPayload([][]byte{sub, sub, sub, big}); err == nil {
		t.Fatal("batch over frame limit must be rejected")
	}
	// 1024 条空帧载荷（8 字节分片载荷最小合法子消息）合法。
	many := make([][]byte, 0, MaxBatchCount)
	small := make([]byte, 4)
	for i := 0; i < MaxBatchCount; i++ {
		many = append(many, small)
	}
	if _, err := BuildBatchPayload(many); err != nil {
		t.Fatalf("1024 sub-messages: %v", err)
	}
	if _, err := BuildBatchPayload(append(many, small)); err == nil {
		t.Fatal("1025 sub-messages must be rejected")
	}
}

func TestApplyFragment_RejectsZeroTotal(t *testing.T) {
	var r FragmentReassembly
	r.Reset(0)
	if r.Buffer != nil {
		t.Fatal("Reset(0) must not allocate")
	}
	if _, err := ApplyFragment(&r, 0, 0, []byte("x")); err == nil {
		t.Fatal("ApplyFragment total=0 must be rejected")
	}
	if _, err := ApplyFragment(&r, MaxMessageSize+1, 0, []byte("x")); err == nil {
		t.Fatal("ApplyFragment total>max must be rejected")
	}
}

func fragmentFrame(total, offset uint32, chunk []byte) []byte {
	return BuildFrame(MsgDataFragment, BuildFragmentPayload(total, offset, chunk))
}

func TestClientFrameConsumer_BatchSplitsSubMessages(t *testing.T) {
	c := NewClientFrameConsumer()
	st := c.NewConnection()
	sub1 := []byte("first")
	sub2 := []byte("second")
	sub3 := []byte("third")
	bp, err := BuildBatchPayload([][]byte{sub1, sub2, sub3})
	if err != nil {
		t.Fatal(err)
	}
	raw := append(BuildFrame(MsgBatch, bp), BuildFrame(MsgData, []byte("tail"))...)
	var out []byte
	res := c.ConsumeClient(st, &raw, &out)
	if res.Error != nil {
		t.Fatalf("unexpected error: %v", res.Error)
	}
	if !res.GotMessage || len(res.Messages) != 4 {
		t.Fatalf("got=%v messages=%d, want 4", res.GotMessage, len(res.Messages))
	}
	want := []string{"first", "second", "third", "tail"}
	for i, w := range want {
		if string(res.Messages[i]) != w {
			t.Fatalf("message[%d] = %q, want %q", i, res.Messages[i], w)
		}
	}
	if string(out) != "firstsecondthirdtail" {
		t.Fatalf("legacy concatenated out = %q", out)
	}
	if len(raw) != 0 {
		t.Fatalf("raw not fully consumed: %d", len(raw))
	}
}

func TestClientFrameConsumer_HalfFrameWaitsAndIncompleteFragmentNoMessage(t *testing.T) {
	c := NewClientFrameConsumer()
	st := c.NewConnection()
	full := fragmentFrame(10, 0, []byte("abcde"))
	// 半帧：不消费、不出消息。
	raw := append([]byte(nil), full[:len(full)-2]...)
	var out []byte
	res := c.ConsumeClient(st, &raw, &out)
	if res.Error != nil || res.GotMessage || len(res.Messages) != 0 || len(raw) != len(full)-2 {
		t.Fatalf("half-frame: err=%v got=%v msgs=%d raw=%d", res.Error, res.GotMessage, len(res.Messages), len(raw))
	}
	// 补齐后只完成分片的第一半，仍不是完整逻辑消息。
	raw = append(raw, full[len(full)-2:]...)
	res = c.ConsumeClient(st, &raw, &out)
	if res.Error != nil || res.GotMessage || len(res.Messages) != 0 {
		t.Fatalf("partial fragment: err=%v got=%v msgs=%d", res.Error, res.GotMessage, len(res.Messages))
	}
	// 第二半完成 → 一条消息。
	raw = append(raw, fragmentFrame(10, 5, []byte("fghij"))...)
	res = c.ConsumeClient(st, &raw, &out)
	if res.Error != nil || !res.GotMessage || len(res.Messages) != 1 || string(res.Messages[0]) != "abcdefghij" {
		t.Fatalf("completed fragment: err=%v got=%v msgs=%v", res.Error, res.GotMessage, res.Messages)
	}
}

func TestClientFrameConsumer_ErrorAfterValidMessageStillReportsMessages(t *testing.T) {
	c := NewClientFrameConsumer()
	st := c.NewConnection()
	raw := append(BuildFrame(MsgData, []byte("ok")), BuildFrame(0x7f, []byte("bad"))...)
	var out []byte
	res := c.ConsumeClient(st, &raw, &out)
	if res.Error == nil {
		t.Fatal("unknown frame type must error")
	}
	if !res.GotMessage || len(res.Messages) != 1 || string(res.Messages[0]) != "ok" {
		t.Fatalf("messages before error: got=%v msgs=%v", res.GotMessage, res.Messages)
	}
}

func TestClientFrameConsumer_EmptyDataFrameIsMessage(t *testing.T) {
	c := NewClientFrameConsumer()
	st := c.NewConnection()
	raw := BuildFrame(MsgData, nil)
	var out []byte
	res := c.ConsumeClient(st, &raw, &out)
	if res.Error != nil || !res.GotMessage || len(res.Messages) != 1 || len(res.Messages[0]) != 0 {
		t.Fatalf("empty data frame: %+v", res)
	}
	_ = binary.LittleEndian
	_ = common.ProtocolVersion
}
