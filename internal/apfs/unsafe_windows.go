//go:build windows

package apfs

import "unsafe"

func unsafePtr(p *int64) *byte { return (*byte)(unsafe.Pointer(p)) }
