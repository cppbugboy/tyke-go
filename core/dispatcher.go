// Package core implements the Tyke framework kernel.
//
// This file implements the request/response dispatcher: it looks up registered
// handlers by route and executes the filter chain (Before -> Handler -> After,
// onion model). Unmatched responses fall back to the request stub table
// (func callbacks / Futures).

package core

import (
	"time"

	"github.com/cppbugboy/tyke-go/common"
)

// DispatchRequest 在全局 RequestRouter 中查找请求的路由并执行
// 处理器链（过滤器 -> 处理器 -> 反向过滤器）。如果没有匹配的路由，
// 则将响应设置为 StatusRouteError。
func DispatchRequest(request *Request, response *Response) {
	start := time.Now()
	common.LogDebug("Dispatching request", "route", request.GetRoute(), "msg_uuid", request.GetMsgUUID())

	// 用户过滤器/处理器 panic 的收敛点。
	defer func() {
		ro := recover()
		if ro != nil {
			common.LogError("Request handler panicked", "route", request.GetRoute(),
				"msg_uuid", request.GetMsgUUID(), "panic", ro)
			response.SetResult(common.StatusInternalError, "handler panicked")
		}
	}()

	router := GetRequestRouter()
	routeEntry := router.GetRouteEntry(request.GetRoute())
	if routeEntry == nil {
		common.LogWarn("Request route not found", "route", request.GetRoute(), "msg_uuid", request.GetMsgUUID())
		response.SetResult(common.StatusRouteError, "route not found")
		return
	}

	for _, filter := range routeEntry.FilterChain {
		if !filter.Before(request, response) {
			common.LogDebug("Request filter interrupted chain", "msg_uuid", request.GetMsgUUID())
			return
		}
	}

	common.LogDebug("Executing request handler", "route", request.GetRoute(), "msg_uuid", request.GetMsgUUID())
	routeEntry.Handler(request, response)

	for i := len(routeEntry.FilterChain) - 1; i >= 0; i-- {
		if !routeEntry.FilterChain[i].After(request, response) {
			common.LogDebug("Request filter interrupted chain", "msg_uuid", request.GetMsgUUID())
			return
		}
	}

	elapsed := time.Since(start)
	common.LogInfo("Request dispatched", "route", request.GetRoute(), "msg_uuid", request.GetMsgUUID(), "elapsed", elapsed)
}

// DispatchResponse 在全局 ResponseRouter 中查找响应的路由并执行
// 处理器链。如果没有匹配的路由，则在丢弃响应之前
// 回退检查请求存根表（func 回调和 Future）。
func DispatchResponse(response *Response) {
	common.LogDebug("Dispatching response", "route", response.GetRoute(), "msg_uuid", response.GetMsgUUID())

	// 响应处理发生在读循环 goroutine 上；用户处理器 panic 不能让整条连接
	// 因为一帧坏回调而退出（IPC 层会把它当成协议错误）。就地记录并丢弃
	// 这一条响应。
	defer func() {
		if ro := recover(); ro != nil {
			common.LogError("Response handler panicked", "route", response.GetRoute(),
				"msg_uuid", response.GetMsgUUID(), "panic", ro)
		}
	}()

	router := GetResponseRouter()
	routeEntry := router.GetRouteEntry(response.GetRoute())
	if routeEntry == nil {
		common.LogWarn("Response route not found, trying stub handlers", "route", response.GetRoute(), "msg_uuid", response.GetMsgUUID())
		if RequestStubExecFuncOrSetFuture(response) {
			return
		}
		common.LogWarn("Response dropped: no route and no stub handler found", "route", response.GetRoute(), "msg_uuid", response.GetMsgUUID())
		return
	}

	for _, filter := range routeEntry.FilterChain {
		if !filter.Before(response) {
			common.LogDebug("Response filter interrupted chain", "msg_uuid", response.GetMsgUUID())
			return
		}
	}

	common.LogDebug("Executing response handler", "route", response.GetRoute(), "msg_uuid", response.GetMsgUUID())
	routeEntry.Handler(response)

	for i := len(routeEntry.FilterChain) - 1; i >= 0; i-- {
		if !routeEntry.FilterChain[i].After(response) {
			common.LogDebug("Response filter interrupted chain", "msg_uuid", response.GetMsgUUID())
			return
		}
	}

	common.LogDebug("Response dispatched successfully", "route", response.GetRoute(), "msg_uuid", response.GetMsgUUID())
}
