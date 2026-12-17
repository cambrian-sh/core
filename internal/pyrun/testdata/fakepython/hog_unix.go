//go:build unix

package main

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// dataLimit is the process's soft data-segment limit (ulimit -d) in bytes;
// 0 when there is none.
func dataLimit() uint64 {
	var r syscall.Rlimit
	// RLIM_INFINITY differs by platform (all ones on Linux, 1<<63-1 on macOS).
	if err := syscall.Getrlimit(syscall.RLIMIT_DATA, &r); err != nil || uint64(r.Cur) >= 1<<62 {
		return 0
	}
	return uint64(r.Cur)
}

// dataUsed is what the data-segment limit counts so far: VmData on Linux
// (every private writable mapping, more than the Go heap), else the memory
// the Go runtime holds from the OS.
func dataUsed() uint64 {
	if b, err := os.ReadFile("/proc/self/status"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(line, "VmData:"); ok {
				kb, err := strconv.ParseUint(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(v), "kB")), 10, 64)
				if err == nil {
					return kb << 10
				}
			}
		}
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.Sys
}
