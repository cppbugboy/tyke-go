// Package core implements the Tyke framework kernel.
//
// This file defines the generic RouteEntry and RouterGroup types used to build
// the route table tree with prefix-based grouping and filter chains.
//
// 并发约定与 C++ 侧 RouterGroup 一致：路由通常在初始化期注册、运行期只读，
// 但允许运行期注册，因此写路径（AddFilter / AddRouteHandler / CollectFilters）
// 与读路径（GetRouteEntry）共用 RouterBase 的 RWMutex。
package core

import "sync"

// RouteEntry associates a handler function with its filter chain for a given route.
type RouteEntry[FilterType any, HandlerFunc any] struct {
	Handler     HandlerFunc
	FilterChain []FilterType
}

// RouterGroup represents a group of routes sharing a common path prefix and filter chain.
type RouterGroup[FilterType any, HandlerFunc any] struct {
	prefix         string
	filterChain    []FilterType
	parent         *RouterGroup[FilterType, HandlerFunc]
	globalRegistry *map[string]*RouteEntry[FilterType, HandlerFunc]
	// mu 与 RouterBase 共用同一个锁实例，保证"收集过滤器链 + 写路由表"是原子的。
	mu *sync.RWMutex
	// subGroups 缓存已创建的子分组（与 C++ 侧 AddSubGroup 的语义一致）。
	subGroups map[string]*RouterGroup[FilterType, HandlerFunc]
}

// NewRouterGroup creates a new RouterGroup with the given prefix and global registry reference.
func NewRouterGroup[FilterType any, HandlerFunc any](
	prefix string,
	globalRegistry *map[string]*RouteEntry[FilterType, HandlerFunc],
	parent *RouterGroup[FilterType, HandlerFunc],
	mu *sync.RWMutex,
) *RouterGroup[FilterType, HandlerFunc] {
	if mu == nil {
		mu = &sync.RWMutex{}
	}
	return &RouterGroup[FilterType, HandlerFunc]{
		prefix:         prefix,
		globalRegistry: globalRegistry,
		parent:         parent,
		mu:             mu,
		subGroups:      make(map[string]*RouterGroup[FilterType, HandlerFunc]),
	}
}

// AddFilter appends a filter to this group's filter chain. Returns the group for chaining.
func (g *RouterGroup[FilterType, HandlerFunc]) AddFilter(filter FilterType) *RouterGroup[FilterType, HandlerFunc] {
	g.mu.Lock()
	g.filterChain = append(g.filterChain, filter)
	g.mu.Unlock()
	return g
}

// AddSubGroup creates (or reuses) a child RouterGroup with the combined prefix
// (parent + subPrefix).
//
// 同名子分组会被缓存复用，因此对同一个子分组多次调用 AddSubGroup 得到的是
// 同一个对象，过滤器与路由都落在同一棵树里（与 C++ 侧语义一致）。
func (g *RouterGroup[FilterType, HandlerFunc]) AddSubGroup(subPrefix string) *RouterGroup[FilterType, HandlerFunc] {
	g.mu.Lock()
	defer g.mu.Unlock()
	if sub, ok := g.subGroups[subPrefix]; ok {
		return sub
	}
	sub := NewRouterGroup(g.prefix+subPrefix, g.globalRegistry, g, g.mu)
	g.subGroups[subPrefix] = sub
	return sub
}

// AddRouteHandler registers a handler for the given relative path. The full path is
// formed by concatenating the group prefix and path. The handler is stored with the
// accumulated filter chain from all ancestor groups.
//
// R7：注册存 *RouteEntry（与 RouterBase.routeTable 的指针类型一致）。
func (g *RouterGroup[FilterType, HandlerFunc]) AddRouteHandler(path string, handler HandlerFunc) {
	fullPath := g.prefix + path
	g.mu.Lock()
	defer g.mu.Unlock()
	var fullChain []FilterType
	g.collectFiltersLocked(&fullChain)
	if g.globalRegistry != nil {
		(*g.globalRegistry)[fullPath] = &RouteEntry[FilterType, HandlerFunc]{
			Handler:     handler,
			FilterChain: fullChain,
		}
	}
}

// CollectFilters walks up the ancestry tree and accumulates all filter chains into the provided slice.
func (g *RouterGroup[FilterType, HandlerFunc]) CollectFilters(chain *[]FilterType) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	g.collectFiltersLocked(chain)
}

// collectFiltersLocked 是 CollectFilters 的无锁版本，调用方必须已持有读锁或写锁。
func (g *RouterGroup[FilterType, HandlerFunc]) collectFiltersLocked(chain *[]FilterType) {
	if g.parent != nil {
		g.parent.collectFiltersLocked(chain)
	}
	*chain = append(*chain, g.filterChain...)
}
