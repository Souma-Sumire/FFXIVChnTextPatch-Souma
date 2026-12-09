//go:build windows

package sqpack

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

func mmapDatReadOnly(f *os.File, size int64) []byte {
	if size <= 0 || size > int64(int(^uint(0)>>1)) {
		return nil
	}
	h, err := windows.CreateFileMapping(windows.Handle(f.Fd()), nil, windows.PAGE_READONLY, 0, 0, nil)
	if err != nil {
		return nil
	}
	addr, err := windows.MapViewOfFile(h, windows.FILE_MAP_READ, 0, 0, uintptr(size))
	// 视图建立后即可关闭 mapping 句柄，系统会保持引用直至 UnmapViewOfFile。
	_ = windows.CloseHandle(h)
	if err != nil {
		return nil
	}
	return unsafe.Slice((*byte)(unsafe.Pointer(addr)), int(size))
}

func unmapDat(data []byte) {
	if len(data) == 0 {
		return
	}
	_ = windows.UnmapViewOfFile(uintptr(unsafe.Pointer(&data[0])))
}
