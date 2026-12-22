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
	"time"
	"unsafe"

	"github.com/goreleaser/nfpm/v2/internal/exeformat"
)

var errInstallLockBusy = errors.New("another installation or uninstall is in progress")

const (
	crossScopeLockTimeout = 10 * time.Second
	// Authenticated Users may wait for and release the short-lived cross-scope
	// mutex, but receive no full-control rights on it.
	crossScopeMutexAccess = 0x00100000 | 0x00000001 // SYNCHRONIZE | MUTEX_MODIFY_STATE
)

type installLock struct {
	handle       uintptr
	threadLocked bool
}

func installLockName(root string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(root))))
	return `Global\nfpm-exe-lock-` + hex.EncodeToString(sum[:16])
}

// currentUserSID is a variable so tests can simulate other accounts' lock
// identities; the mutex DACL always uses the real account SID.
// nolint: gochecknoglobals
var currentUserSID = currentUserSIDString

func registrationLockName(manifest *exeformat.Manifest) (string, error) {
	if !manifest.PerUser {
		return registrationLockNameForSID(manifest, ""), nil
	}
	sid, err := currentUserSID()
	if err != nil {
		return "", fmt.Errorf("resolving account SID for registration lock: %w", err)
	}
	return registrationLockNameForSID(manifest, sid), nil
}

func registrationLockNameForSID(manifest *exeformat.Manifest, sid string) string {
	// The uninstall key is shared across install roots for the same package
	// name. HKCU keys are per account, so scope those locks to the user SID:
	// two standard users installing the same package into separate profiles
	// must never contend on a single mutex whose DACL excludes the second
	// user. HKLM keys are machine-wide and only written elevated, so they
	// keep one cross-session lock per package. Cross-scope conflicts are
	// still rejected by the registry check in install and uninstall.
	key := strings.ToLower(uninstallSubkey(manifest.Name))
	if manifest.PerUser {
		key += "\x00user\x00" + strings.ToLower(sid)
	} else {
		key += "\x00machine"
	}
	sum := sha256.Sum256([]byte(key))
	return `Global\nfpm-exe-reg-` + hex.EncodeToString(sum[:16])
}

// crossScopeRegistrationLockName returns one package-wide lock for the brief
// registry check/mutation critical section. Unlike registrationLockNameForSID,
// this lock is deliberately shared by HKCU and HKLM and by all user SIDs:
// opposite-scope operations must not both pass their early registry checks and
// then commit independently. File staging and hooks remain outside this lock.
func crossScopeRegistrationLockName(manifest *exeformat.Manifest) string {
	key := strings.ToLower(uninstallSubkey(manifest.Name)) + "\x00cross-scope"
	sum := sha256.Sum256([]byte(key))
	return `Global\nfpm-exe-reg-cross-` + hex.EncodeToString(sum[:16])
}

func acquireInstallLock(root string) (*installLock, error) {
	return acquireNamedLock(installLockName(root), root)
}

func acquireRegistrationLock(manifest *exeformat.Manifest) (*installLock, error) {
	name, err := registrationLockName(manifest)
	if err != nil {
		return nil, err
	}
	return acquireNamedLock(name, manifest.Name)
}

func acquireCrossScopeLock(manifest *exeformat.Manifest) (*installLock, error) {
	return acquireNamedLockWithOptions(
		crossScopeRegistrationLockName(manifest), manifest.Name, crossScopeLockTimeout, true,
	)
}

func withCrossScopeLock(manifest *exeformat.Manifest, fn func() error) error {
	lock, err := acquireCrossScopeLock(manifest)
	if err != nil {
		return err
	}
	defer lock.release()
	return fn()
}

func acquireNamedLock(name, subject string) (*installLock, error) {
	return acquireNamedLockWithOptions(name, subject, 0, false)
}

func acquireNamedLockWithOptions(name, subject string, waitTimeout time.Duration, crossScope bool) (*installLock, error) {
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
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	closeHandle := kernel32.NewProc("CloseHandle")
	var handle uintptr
	var callErr error
	if crossScope {
		// CreateMutexW requests MUTEX_ALL_ACCESS when the object already
		// exists. Open first with only the rights needed to wait and release,
		// so another authenticated user can coordinate without receiving
		// full control of the mutex.
		handle, callErr = openMutexWithAccess(kernel32, namePtr, crossScopeMutexAccess)
		if handle == 0 && !errors.Is(callErr, syscall.ERROR_FILE_NOT_FOUND) {
			unlockThread()
			return nil, fmt.Errorf("opening cross-scope install lock for %q: %v", subject, callErr)
		}
	}
	if handle == 0 {
		var attrs *syscall.SecurityAttributes
		var cleanupAttrs func()
		if crossScope {
			attrs, cleanupAttrs, err = crossScopeMutexSecurityAttributes()
		} else {
			attrs, cleanupAttrs, err = mutexSecurityAttributes()
		}
		if err != nil {
			unlockThread()
			return nil, fmt.Errorf("preparing install lock for %q: %w", subject, err)
		}
		createMutex := kernel32.NewProc("CreateMutexW")
		handle, _, callErr = createMutex.Call(
			uintptr(unsafe.Pointer(attrs)),
			0,
			uintptr(unsafe.Pointer(namePtr)),
		)
		if cleanupAttrs != nil {
			cleanupAttrs()
		}
		createErr := callErr
		if crossScope && handle != 0 && errors.Is(callErr, syscall.ERROR_ALREADY_EXISTS) {
			// Another creator won the race. Reopen with the minimal access
			// mask rather than retaining the all-access creation handle.
			_, _, _ = closeHandle.Call(handle)
			handle = 0
		}
		if crossScope && handle == 0 && (errors.Is(callErr, syscall.ERROR_ALREADY_EXISTS) || errors.Is(callErr, syscall.ERROR_ACCESS_DENIED)) {
			handle, callErr = openMutexWithAccess(kernel32, namePtr, crossScopeMutexAccess)
			if handle == 0 {
				callErr = errors.Join(createErr, callErr)
			}
		}
	}
	if handle == 0 {
		unlockThread()
		return nil, fmt.Errorf("creating install lock for %q: %v", subject, callErr)
	}
	waitForSingleObject := kernel32.NewProc("WaitForSingleObject")
	result, _, callErr := waitForSingleObject.Call(handle, uintptr(waitTimeout.Milliseconds()))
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

func openMutexWithAccess(kernel32 *syscall.LazyDLL, namePtr *uint16, access int) (uintptr, error) {
	handle, _, callErr := kernel32.NewProc("OpenMutexW").Call(
		uintptr(access), 0, uintptr(unsafe.Pointer(namePtr)),
	)
	return handle, callErr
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
	return securityAttributesForSDDL(fmt.Sprintf("D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;%s)", sid))
}

// crossScopeMutexSecurityAttributes allows every authenticated user to wait
// for and release the brief commit mutex, while retaining full control for
// SYSTEM, Administrators, and the creator. The shared open path requests only
// crossScopeMutexAccess, so the AU ACE never grants full control.
func crossScopeMutexSecurityAttributes() (*syscall.SecurityAttributes, func(), error) {
	sid, err := currentUserSIDString()
	if err != nil {
		return nil, nil, err
	}
	return securityAttributesForSDDL(crossScopeMutexSDDL(sid))
}

func crossScopeMutexSDDL(sid string) string {
	return fmt.Sprintf("D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;%s)(A;;0x%08x;;;AU)", sid, crossScopeMutexAccess)
}

func securityAttributesForSDDL(sddl string) (*syscall.SecurityAttributes, func(), error) {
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
	// Use the typed token APIs: they keep the token buffer alive across the
	// SID conversion, unlike a raw uintptr into a Go byte slice that the GC
	// could reclaim while ConvertSidToStringSidW still reads it.
	token, err := syscall.OpenCurrentProcessToken()
	if err != nil {
		return "", fmt.Errorf("opening current process token: %w", err)
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("querying token user: %w", err)
	}
	sid, err := user.User.Sid.String()
	if err != nil {
		return "", fmt.Errorf("converting user SID to string: %w", err)
	}
	return sid, nil
}
