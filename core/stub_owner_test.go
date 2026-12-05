package core

import (
	"testing"
	"time"

	"tyke-go/common"
)

func TestStubDeleteByOwner_ReclaimsBothTables_N8(t *testing.T) {
	const owner StubOwner = 4242
	const otherOwner StubOwner = 5252

	futureCh := make(chan *Response, 1)
	otherCh := make(chan *Response, 1)
	funcCalled := false

	RequestStubAddFutureWithOwner("uuid-owner-future", futureCh, 30000, owner)
	RequestStubAddFuncWithOwner("uuid-owner-func", func(*Response) { funcCalled = true }, 30000, owner)
	// 另一个归属者的条目不该被误删。
	RequestStubAddFutureWithOwner("uuid-other-future", otherCh, 30000, otherOwner)

	if got := RequestStubPendingCountByOwner(owner); got != 2 {
		t.Fatalf("PendingCountByOwner(owner) = %d, want 2", got)
	}

	deleted := RequestStubDeleteByOwner(owner)
	if deleted != 2 {
		t.Fatalf("DeleteByOwner returned %d, want 2", deleted)
	}
	if got := RequestStubPendingCountByOwner(owner); got != 0 {
		t.Fatalf("owner entries remain after cleanup: %d", got)
	}
	// 别人的条目必须还在。
	if got := RequestStubPendingCountByOwner(otherOwner); got != 1 {
		t.Fatalf("unrelated owner's entry was reclaimed: count=%d", got)
	}

	// 关键断言：Future 的等待方必须被唤醒，且拿到的是"对端已断开"。
	select {
	case resp := <-futureCh:
		if resp.GetMsgUUID() != "uuid-owner-future" {
			t.Fatalf("woke with wrong uuid: %q", resp.GetMsgUUID())
		}
		status, reason := resp.GetResult()
		if status != int(common.StatusPeerDisconnected) {
			t.Fatalf("status = %d, want %d (peer_disconnected)", status, int(common.StatusPeerDisconnected))
		}
		if reason == "" {
			t.Fatal("peer-disconnected response must carry a readable reason")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("future waiter was not woken up by DeleteByOwner")
	}

	// 回调条目是"直接删除、不执行"：通知一个回调说对端断了会让上层
	// 误以为收到业务响应。
	if funcCalled {
		t.Fatal("func entry must be dropped, not invoked, on owner cleanup")
	}

	RequestStubDeleteFuture("uuid-other-future")
}

func TestStubDeleteByOwner_IgnoresNoOwnerEntries_N8(t *testing.T) {
	globalCh := make(chan *Response, 1)
	RequestStubAddFuture("uuid-global", globalCh, 30000)

	// NoOwner 的条目不属于任何连接，按连接回收必须跳过它们。
	if deleted := RequestStubDeleteByOwner(NoOwner); deleted != 0 {
		t.Fatalf("DeleteByOwner(NoOwner) deleted %d entries, want 0", deleted)
	}
	if got := RequestStubPendingCountByOwner(NoOwner); got < 1 {
		t.Fatal("global entry was wrongly reclaimed")
	}

	RequestStubDeleteFuture("uuid-global")
}

func TestStubPendingCount_CountsBothTables_N8(t *testing.T) {
	const owner StubOwner = 777

	before := RequestStubPendingCount()
	RequestStubAddFutureWithOwner("uuid-c1", make(chan *Response, 1), 30000, owner)
	RequestStubAddFuncWithOwner("uuid-c2", func(*Response) {}, 30000, owner)

	if got := RequestStubPendingCount(); got != before+2 {
		t.Fatalf("PendingCount = %d, want %d", got, before+2)
	}
	RequestStubDeleteByOwner(owner)
	if got := RequestStubPendingCount(); got != before {
		t.Fatalf("PendingCount after cleanup = %d, want %d", got, before)
	}
}
