//go:build race

package ipc

import "time"

// sendCallSlowThreshold 是"SendToClient 单次调用"被判定为"阻塞了"的阈值。
//
// `-race` 会给每次内存访问插桩，本用例又同时有 100 个 goroutine 各拷贝
// 64KB+ 的载荷：实测单次调用会稳定落到 200~360ms（不是阻塞在 conn.Write，
// 而是 goroutine 迟迟拿不到 CPU + GC 抖动）。
//
// 因此 race 构建下把阈值放宽到 1s：仍然能抓住"真的阻塞在写"（那会是
// 秒级、甚至等到超时才返回），同时不再产生假红。
const sendCallSlowThreshold = 1 * time.Second
