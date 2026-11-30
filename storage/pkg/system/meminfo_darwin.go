package system

import (
	"encoding/binary"
	"fmt"

	"golang.org/x/sys/unix"
)

// ReadMemInfo retrieves memory statistics of the host system and returns a
// MemInfo type.
func ReadMemInfo() (*MemInfo, error) {
	total, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return nil, fmt.Errorf("reading hw.memsize: %w", err)
	}
	pageSize, err := unix.SysctlUint32("hw.pagesize")
	if err != nil {
		return nil, fmt.Errorf("reading hw.pagesize: %w", err)
	}
	freePages, err := unix.SysctlUint32("vm.page_free_count")
	if err != nil {
		return nil, fmt.Errorf("reading vm.page_free_count: %w", err)
	}

	// vm.swapusage is a struct xsw_usage: total, available and used bytes
	// as uint64, followed by the page size and the encryption flag.
	swap, err := unix.SysctlRaw("vm.swapusage")
	if err != nil {
		return nil, fmt.Errorf("reading vm.swapusage: %w", err)
	}
	if len(swap) < 24 {
		return nil, fmt.Errorf("unexpected vm.swapusage size %d", len(swap))
	}

	return &MemInfo{
		MemTotal:     int64(total),
		MemFree:      int64(freePages) * int64(pageSize),
		MemAvailable: -1,
		SwapTotal:    int64(binary.LittleEndian.Uint64(swap[0:8])),
		SwapFree:     int64(binary.LittleEndian.Uint64(swap[8:16])),
	}, nil
}
