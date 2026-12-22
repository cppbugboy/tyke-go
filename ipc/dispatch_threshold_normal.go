//go:build !race

package ipc

import "time"

// sendCallSlowThreshold 是"SendToClient 单次调用"被判定为"阻塞了"的阈值。
//
// 这个用例守的是 `SendToClient` **只入队、不阻塞在 conn.Write 上**。
// 正常情况下单次调用是微秒级，200ms 已足够宽松。
const sendCallSlowThreshold = 200 * time.Millisecond
