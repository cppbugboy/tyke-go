// Package core 的路由器测试。
package core

import (
	"fmt"
	"sync"
	"testing"
)

// reqFilter 是测试用的请求过滤器：记录执行顺序。
type reqFilter struct {
	name  string
	order *[]string
}

func (f *reqFilter) Before(*Request, *Response) bool { return true }

func (f *reqFilter) After(*Request, *Response) bool { return true }

func TestRouterGroup_NestedPrefixAndFilterChain(t *testing.T) {
	router := NewRouterBase[RequestFilter, RequestHandlerFunc]()
	root := router.GetRoot()
	root.AddFilter(&reqFilter{name: "root"})

	api := root.AddSubGroup("/api")
	api.AddFilter(&reqFilter{name: "api"})

	user := api.AddSubGroup("/user")
	user.AddRouteHandler("/get", func(*Request, *Response) {})

	entry := router.GetRouteEntry("/api/user/get")
	if entry == nil {
		t.Fatal("route /api/user/get not found")
	}
	if len(entry.FilterChain) != 2 {
		t.Fatalf("filter chain length = %d, want 2 (root + api)", len(entry.FilterChain))
	}
	if entry.FilterChain[0].(*reqFilter).name != "root" || entry.FilterChain[1].(*reqFilter).name != "api" {
		t.Fatalf("filter order wrong: %v, %v",
			entry.FilterChain[0].(*reqFilter).name, entry.FilterChain[1].(*reqFilter).name)
	}
}

// TestRouterGroup_AddSubGroupReusesSameNode 验证同名子分组只创建一次。
func TestRouterGroup_AddSubGroupReusesSameNode(t *testing.T) {
	router := NewRouterBase[RequestFilter, RequestHandlerFunc]()
	root := router.GetRoot()

	a := root.AddSubGroup("/svc")
	b := root.AddSubGroup("/svc")
	if a != b {
		t.Fatal("AddSubGroup with the same prefix returned two different groups")
	}

	a.AddFilter(&reqFilter{name: "svc"})
	b.AddRouteHandler("/ping", func(*Request, *Response) {})

	entry := router.GetRouteEntry("/svc/ping")
	if entry == nil {
		t.Fatal("route registered through the second handle is missing")
	}
	if len(entry.FilterChain) != 1 {
		t.Fatalf("filter chain length = %d, want 1 (filters must be shared)", len(entry.FilterChain))
	}
}

// TestRouter_ConcurrentRegisterAndLookup 验证运行期注册与并发查找安全。
func TestRouter_ConcurrentRegisterAndLookup(t *testing.T) {
	router := NewRouterBase[RequestFilter, RequestHandlerFunc]()
	root := router.GetRoot()

	const writers = 4
	const perWriter = 100
	var wg sync.WaitGroup

	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			group := root.AddSubGroup(fmt.Sprintf("/w%d", w))
			for i := 0; i < perWriter; i++ {
				group.AddRouteHandler(fmt.Sprintf("/r%d", i), func(*Request, *Response) {})
			}
		}(w)
	}
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				_ = router.GetRouteEntry(fmt.Sprintf("/w%d/r%d", i%writers, i))
			}
		}()
	}
	wg.Wait()

	for w := 0; w < writers; w++ {
		for i := 0; i < perWriter; i++ {
			if got := router.GetRouteEntry(fmt.Sprintf("/w%d/r%d", w, i)); got == nil {
				t.Fatalf("route /w%d/r%d missing after concurrent registration", w, i)
			}
		}
	}
}
