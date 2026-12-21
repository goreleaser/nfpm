//go:build windows

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"github.com/goreleaser/nfpm/v2/internal/exeformat"
)

var errInstallLockBusy = errors.New("another installation or uninstall is in progress")

type installLock struct {
	handle       uintptr
	threadLocked bool
}

func installLockName(root string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(root))))
	return `Global\nfpm-exe-lock-` + hex.EncodeToString(sum[:16])
}

func registrationLockName(manifest *exeformat.Manifest) string {
	// The uninstall key is shared across install roots for the same package
	// name, and across registry scopes. Lock the normalized registration
	// identity so concurrent first installs cannot overwrite each other's
	// registration record.
	key := strings.ToLower(uninstallSubkey(manifest.Name))
	sum := sha256.Sum256([]byte(key))
	return `Global\nfpm-exe-reg-` + hex.EncodeToString(sum[:16])
}

func acquireInstallLock(root string) (*installLock, error) {
	return acquireNamedLock(installLockName(root), root)
}

func acquireRegistrationLock(manifest *exeformat.Manifest) (*installLock, error) {
	return acquireNamedLock(registrationLockName(manifest), manifest.Name)
}

func acquireNamedLock(name, subject string) (*installLock, error) {
	// Mutex ownership is per OS thread. Pin the goroutine so ReleaseMutex is
	// called by the same thread that waited on the mutex, even if the caller
	// blocks on hooks or other work while holding the lock.
	runtime.LockOSThread()
	unlockThread := func() {
		runtime.UnlockOSThread()
	}
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		unlockThread()
		return nil, err
	}
	attrs, cleanupAttrs, err := mutexSecurityAttributes()
	if err != nil {
		unlockThread()
		return nil, fmt.Errorf("preparing install lock for %q: %w", subject, err)
	}
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	createMutex := kernel32.NewProc("CreateMutexW")
	handle, _, callErr := createMutex.Call(
		uintptr(unsafe.Pointer(attrs)),
		0,
		uintptr(unsafe.Pointer(namePtr)),
	)
	if cleanupAttrs != nil {
		cleanupAttrs()
	}
	if handle == 0 {
		unlockThread()
		return nil, fmt.Errorf("creating install lock for %q: %v", subject, callErr)
	}
	closeHandle := kernel32.NewProc("CloseHandle")
	waitForSingleObject := kernel32.NewProc("WaitForSingleObject")
	result, _, callErr := waitForSingleObject.Call(handle, 0)
	switch uint32(result) {
	case 0, 0x80: // WAIT_OBJECT_0 or WAIT_ABANDONED
		return &installLock{handle: handle, threadLocked: true}, nil
	case 0x102: // WAIT_TIMEOUT
		_, _, _ = closeHandle.Call(handle)
		unlockThread()
		return nil, fmt.Errorf("%w for %q", errInstallLockBusy, subject)
	default:
		_, _, _ = closeHandle.Call(handle)
		unlockThread()
		return nil, fmt.Errorf("waiting for install lock for %q: %v (result %#x)", subject, callErr, result)
	}
}

func (l *installLock) release() {
	if l == nil {
		return
	}
	if l.handle != 0 {
		kernel32 := syscall.NewLazyDLL("kernel32.dll")
		releaseMutex := kernel32.NewProc("ReleaseMutex")
		closeHandle := kernel32.NewProc("CloseHandle")
		_, _, _ = releaseMutex.Call(l.handle)
		_, _, _ = closeHandle.Call(l.handle)
		l.handle = 0
	}
	if l.threadLocked {
		runtime.UnlockOSThread()
		l.threadLocked = false
	}
}

// mutexSecurityAttributes builds a DACL limited to SYSTEM, Administrators,
// and the current user so processes from other Windows sessions with the
// same intended privilege can coordinate while unrelated users cannot.
func mutexSecurityAttributes() (*syscall.SecurityAttributes, func(), error) {
	sid, err := currentUserSIDString()
	if err != nil {
		return nil, nil, err
	}
	sddl := fmt.Sprintf("D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;%s)", sid)
	sddlPtr, err := syscall.UTF16PtrFromString(sddl)
	if err != nil {
		return nil, nil, err
	}
	advapi32 := syscall.NewLazyDLL("advapi32.dll")
	convert := advapi32.NewProc("ConvertStringSecurityDescriptorToSecurityDescriptorW")
	var descriptor uintptr
	const sddlRevision1 = 1
	result, _, callErr := convert.Call(
		uintptr(unsafe.Pointer(sddlPtr)),
		sddlRevision1,
		uintptr(unsafe.Pointer(&descriptor)),
		0,
	)
	if result == 0 {
		return nil, nil, fmt.Errorf("building mutex security descriptor: %v", callErr)
	}
	attrs := &syscall.SecurityAttributes{}
	attrs.Length = uint32(unsafe.Sizeof(*attrs))
	attrs.SecurityDescriptor = descriptor
	cleanup := func() {
		kernel32 := syscall.NewLazyDLL("kernel32.dll")
		localFree := kernel32.NewProc("LocalFree")
		_, _, _ = localFree.Call(descriptor)
	}
	return attrs, cleanup, nil
}

func currentUserSIDString() (string, error) {
	advapi32 := syscall.NewLazyDLL("advapi32.dll")
	openToken := advapi32.NewProc("OpenProcessToken")
	getTokenInfo := advapi32.NewProc("GetTokenInformation")
	convertSID := advapi32.NewProc("ConvertSidToStringSidW")
	const (
		tokenQuery = 0x0008
		tokenUser  = 1
	)
	processHandle, err := syscall.GetCurrentProcess()
	if err != nil {
		return "", fmt.Errorf("opening current process: %w", err)
	}
	var token uintptr
	result, _, callErr := openToken.Call(
		uintptr(processHandle),
		tokenQuery,
		uintptr(unsafe.Pointer(&token)),
	)
	if result == 0 {
		return "", fmt.Errorf("opening process token: %v", callErr)
	}
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	closeHandle := kernel32.NewProc("CloseHandle")
	defer func() { _, _, _ = closeHandle.Call(token) }()

	var size uint32
	result, _, callErr = getTokenInfo.Call(
		token,
		tokenUser,
		0,
		0,
		uintptr(unsafe.Pointer(&size)),
	)
	if result == 0 && size == 0 {
		return "", fmt.Errorf("querying token user: %v", callErr)
	}
	if size == 0 {
		return "", errors.New("querying token user: empty token information")
	}
	buf := make([]byte, size)
	result, _, callErr = getTokenInfo.Call(
		token,
		tokenUser,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(size),
		uintptr(unsafe.Pointer(&size)),
	)
	if result == 0 {
		return "", fmt.Errorf("reading token user: %v", callErr)
	}
	// TOKEN_USER begins with SID_AND_ATTRIBUTES, whose first field is the PSID.
	sid := *(*uintptr)(unsafe.Pointer(&buf[0]))
	var sidStringPtr *uint16
	result, _, callErr = convertSID.Call(sid, uintptr(unsafe.Pointer(&sidStringPtr)))
	if result == 0 {
		return "", fmt.Errorf("converting user SID to string: %v", callErr)
	}
	defer func() {
		localFree := kernel32.NewProc("LocalFree")
		_, _, _ = localFree.Call(uintptr(unsafe.Pointer(sidStringPtr)))
	}()
	var chars []uint16
	for i := 0; i < 256; i++ {
		c := *(*uint16)(unsafe.Add(unsafe.Pointer(sidStringPtr), uintptr(i)*2))
		if c == 0 {
			break
		}
		chars = append(chars, c)
	}
	return syscall.UTF16ToString(chars), nil
}
