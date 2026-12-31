//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"unsafe"
)

func isElevated() bool {
	shell32 := syscall.NewLazyDLL("shell32.dll")
	proc := shell32.NewProc("IsUserAnAdmin")
	r, _, _ := proc.Call()
	return r != 0
}

type shellExecuteInfo struct {
	cbSize       uint32
	fMask        uint32
	hwnd         uintptr
	lpVerb       *uint16
	lpFile       *uint16
	lpParameters *uint16
	lpDirectory  *uint16
	nShow        int32
	hInstApp     uintptr
	lpIDList     uintptr
	lpClass      *uint16
	hkeyClass    uintptr
	dwHotKey     uint32
	hIcon        uintptr
	hProcess     uintptr
}

const (
	seeMaskNoCloseProcess = 0x00000040
	seeMaskNoAsync        = 0x00000100
	swShowNormal          = 1
	infinite              = 0xFFFFFFFF
	errorCancelled        = 1223
)

// relaunchElevated re-runs this installer through the UAC prompt and waits
// for it to finish, propagating its exit code. This keeps per-user installs
// non-elevating while per-machine installs request elevation explicitly.
func relaunchElevated(extraArgs ...string) (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return 1, err
	}
	args := make([]string, 0, len(os.Args)+len(extraArgs)+1)
	args = append(args, os.Args[1:]...)
	args = append(args, extraArgs...)
	args = append(args, elevatedFlag)
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = quoteWindowsArg(arg)
	}
	verb, _ := syscall.UTF16PtrFromString("runas")
	file, _ := syscall.UTF16PtrFromString(exe)
	params, _ := syscall.UTF16PtrFromString(strings.Join(quoted, " "))
	info := shellExecuteInfo{
		fMask:        seeMaskNoCloseProcess | seeMaskNoAsync,
		lpVerb:       verb,
		lpFile:       file,
		lpParameters: params,
		nShow:        swShowNormal,
	}
	info.cbSize = uint32(unsafe.Sizeof(info))
	shell32 := syscall.NewLazyDLL("shell32.dll")
	proc := shell32.NewProc("ShellExecuteExW")
	r, _, callErr := proc.Call(uintptr(unsafe.Pointer(&info)))
	if r == 0 {
		if errno, ok := callErr.(syscall.Errno); ok && errno == errorCancelled {
			return 1, errors.New("elevation was canceled")
		}
		return 1, fmt.Errorf("requesting elevation: %w", callErr)
	}
	if info.hProcess == 0 {
		return 1, errors.New("requesting elevation: no process handle")
	}
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	closeHandle := kernel32.NewProc("CloseHandle")
	defer closeHandle.Call(info.hProcess)
	wait := kernel32.NewProc("WaitForSingleObject")
	wait.Call(info.hProcess, infinite)
	getExitCode := kernel32.NewProc("GetExitCodeProcess")
	var code uint32
	r, _, callErr = getExitCode.Call(info.hProcess, uintptr(unsafe.Pointer(&code)))
	if r == 0 {
		return 1, fmt.Errorf("reading elevated installer exit code: %w", callErr)
	}
	return int(code), nil
}

func quoteWindowsArg(arg string) string {
	if arg == "" {
		return `""`
	}
	if !strings.ContainsAny(arg, " \t\n\v\"") {
		return arg
	}
	var b strings.Builder
	b.WriteByte('"')
	backslashes := 0
	for _, r := range arg {
		switch r {
		case '\\':
			backslashes++
			continue
		case '"':
			b.WriteString(strings.Repeat(`\`, backslashes*2+1))
			b.WriteByte('"')
		default:
			b.WriteString(strings.Repeat(`\`, backslashes))
			b.WriteRune(r)
		}
		backslashes = 0
	}
	b.WriteString(strings.Repeat(`\`, backslashes*2))
	b.WriteByte('"')
	return b.String()
}
