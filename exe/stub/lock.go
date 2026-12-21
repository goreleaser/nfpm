//go:build windows

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

var errInstallLockBusy = errors.New("another installation or uninstall is in progress")

type installLock struct {
	handle uintptr
}

func installLockName(root string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(root))))
	return `Local\nfpm-exe-lock-` + hex.EncodeToString(sum[:16])
}

func acquireInstallLock(root string) (*installLock, error) {
	name, err := syscall.UTF16PtrFromString(installLockName(root))
	if err != nil {
		return nil, err
	}
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	createMutex := kernel32.NewProc("CreateMutexW")
	handle, _, callErr := createMutex.Call(0, 0, uintptr(unsafe.Pointer(name)))
	if handle == 0 {
		return nil, fmt.Errorf("creating install lock for %q: %v", root, callErr)
	}
	waitForSingleObject := kernel32.NewProc("WaitForSingleObject")
	result, _, callErr := waitForSingleObject.Call(handle, 0)
	switch uint32(result) {
	case 0, 0x80: // WAIT_OBJECT_0 or WAIT_ABANDONED
		return &installLock{handle: handle}, nil
	case 0x102: // WAIT_TIMEOUT
		closeHandle := kernel32.NewProc("CloseHandle")
		_, _, _ = closeHandle.Call(handle)
		return nil, fmt.Errorf("%w for %q", errInstallLockBusy, root)
	default:
		closeHandle := kernel32.NewProc("CloseHandle")
		_, _, _ = closeHandle.Call(handle)
		return nil, fmt.Errorf("waiting for install lock for %q: %v (result %#x)", root, callErr, result)
	}
}

func (l *installLock) release() {
	if l == nil || l.handle == 0 {
		return
	}
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	releaseMutex := kernel32.NewProc("ReleaseMutex")
	closeHandle := kernel32.NewProc("CloseHandle")
	_, _, _ = releaseMutex.Call(l.handle)
	_, _, _ = closeHandle.Call(l.handle)
	l.handle = 0
}
