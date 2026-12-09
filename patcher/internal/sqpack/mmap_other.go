//go:build !windows

package sqpack

import (
	"os"
	"syscall"
)

func mmapDatReadOnly(f *os.File, size int64) []byte {
	if size <= 0 || size > int64(int(^uint(0)>>1)) {
		return nil
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, int(size), syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return nil
	}
	return data
}

func unmapDat(data []byte) {
	if len(data) == 0 {
		return
	}
	_ = syscall.Munmap(data)
}
