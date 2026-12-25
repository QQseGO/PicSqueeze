package main

import (
	"sync"
	"syscall"
	"unsafe"
)

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

var (
	memoryOnce  sync.Once
	memoryBytes uint64
	memStatusEx = syscall.NewLazyDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")
)

// totalPhysicalMemory returns 0 when the Windows API call fails.
func totalPhysicalMemory() uint64 {
	memoryOnce.Do(func() {
		var status memoryStatusEx
		status.Length = uint32(unsafe.Sizeof(status))
		r, _, _ := memStatusEx.Call(uintptr(unsafe.Pointer(&status)))
		if r != 0 {
			memoryBytes = status.TotalPhys
		}
	})
	return memoryBytes
}

// memoryBudget keeps at least half of RAM free for Windows, WebView2, and the
// rest of a user's desktop. It is a scheduling limit, not a hard allocation cap.
func memoryBudget(total uint64) int64 {
	const (
		fallback = 4 << 30
		min      = 768 << 20
		max      = 32 << 30
	)
	if total == 0 {
		return fallback
	}
	budget := int64(total / 2)
	if budget < min {
		budget = min
	}
	if budget > max {
		budget = max
	}
	return budget
}
