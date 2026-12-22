// Package common 提供共享类型定义。
//
// 本文件定义线协议的长度上限，是 core 与 ipc 两层共同引用的唯一来源。
package common

const (
	// MaxMetadataLen 是元数据 JSON 段的字节上限（256 KiB）。
	MaxMetadataLen = 256 * 1024

	// MaxContentLen 是内容二进制段的字节上限（1 MiB）。
	MaxContentLen = 1 * 1024 * 1024

	// MaxFramePayloadLen 是单帧载荷的字节上限（1 MiB），超出即触发分片。
	MaxFramePayloadLen = 1 * 1024 * 1024

	// MaxMessageLen 是分片重组后的整条逻辑消息上限（1 MiB）。
	//
	// 注意它与 MaxContentLen 是两个不同的上限：整条逻辑消息 =
	// 28B 头 + 元数据 + 内容，因此内容实际可用上限约为
	// 1 MiB - 28B - 元数据长度。
	MaxMessageLen = 1 * 1024 * 1024

	// FragmentChunkSize 是分片块大小（64 KiB）。
	FragmentChunkSize = 64 * 1024

	// MaxBatchCount 是批量帧中的子消息数量上限（防 DoS 放大）。
	MaxBatchCount = 1024
)
