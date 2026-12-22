// Package core implements the Tyke framework kernel.
//
// This file defines the generic RouterBase type, the core routing table that maps
// full paths to route entries with their handler and filter chain.
package core

import (
	"sync"

	"github.com/cppbugboy/tyke-go/common"
)

// RouterBase is a generic routing table that maps full route paths to RouteEntry
// pointers. It is parameterized by filter and handler function types and provides
// a root RouterGroup for building the route tree.
type RouterBase[FilterType any, HandlerFunc any] struct {
	routeTable map[string]*RouteEntry[FilterType, HandlerFunc]
	rootGroup  *RouterGroup[FilterType, HandlerFunc]
	mu         sync.RWMutex
}

// NewRouterBase creates a new RouterBase with an initialized route table and root group.
//
// mutex 同时交给 root group 及其所有子孙分组使用：路由表的写入（AddRouteHandler）
// 与读取（GetRouteEntry）因此共用一把 RWMutex，运行期注册不会与分发构成
// map 数据竞争。
func NewRouterBase[FilterType any, HandlerFunc any]() *RouterBase[FilterType, HandlerFunc] {
	rb := &RouterBase[FilterType, HandlerFunc]{
		routeTable: make(map[string]*RouteEntry[FilterType, HandlerFunc]),
	}
	rb.rootGroup = NewRouterGroup[FilterType, HandlerFunc]("", &rb.routeTable, nil, &rb.mu)
	common.LogDebug("RouterBase initialized")
	return rb
}

// GetRoot returns the root RouterGroup for building the route tree.
func (rb *RouterBase[FilterType, HandlerFunc]) GetRoot() *RouterGroup[FilterType, HandlerFunc] {
	return rb.rootGroup
}

// GetRouteEntry looks up a route entry by its full path. Returns nil if not found.
// 返回 map 内元素的真指针（读锁保护查找；返回的指针在后续注册/删除
// 操作中仍有效——与 C++ 端 shared_ptr<RouteEntry> 语义对齐）。
func (rb *RouterBase[FilterType, HandlerFunc]) GetRouteEntry(path string) *RouteEntry[FilterType, HandlerFunc] {
	rb.mu.RLock()
	defer rb.mu.RUnlock()
	if entry, ok := rb.routeTable[path]; ok {
		common.LogDebug("Route entry found", "path", path)
		return entry
	}
	common.LogWarn("Route entry not found", "path", path)
	return nil
}
