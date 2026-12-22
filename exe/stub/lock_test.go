//go:build windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/goreleaser/nfpm/v2/internal/exeformat"
)

func TestInstallLockNamesAreGlobalAndRegistrationScoped(t *testing.T) {
	rootName := installLockName(`C:\Program Files\App`)
	if !strings.HasPrefix(rootName, `Global\`) {
		t.Fatalf("install lock must use the cross-session Global namespace, got %q", rootName)
	}
	perUser := &exeformat.Manifest{Name: "TestApp", PerUser: true}
	perMachine := &exeformat.Manifest{Name: "TestApp", PerUser: false}
	other := &exeformat.Manifest{Name: "OtherApp", PerUser: true}

	userA := registrationLockNameForSID(perUser, "S-1-5-21-1111")
	userB := registrationLockNameForSID(perUser, "S-1-5-21-2222")
	if userA == userB {
		t.Fatal("per-user registration locks must be scoped to the account SID so different users never share one mutex")
	}
	if userA != registrationLockNameForSID(perUser, "S-1-5-21-1111") {
		t.Fatal("the same account must get a stable per-user lock name across sessions")
	}
	machineA := registrationLockNameForSID(perMachine, "S-1-5-21-1111")
	machineB := registrationLockNameForSID(perMachine, "S-1-5-21-2222")
	if machineA != machineB {
		t.Fatal("per-machine registration lock must stay machine-wide across accounts and sessions")
	}
	if userA == machineA {
		t.Fatal("per-user and per-machine registry identities are independent and must not share a lock")
	}
	if userA == registrationLockNameForSID(other, "S-1-5-21-1111") {
		t.Fatal("different package names must use different registration locks")
	}
	crossUser := crossScopeRegistrationLockName(perUser)
	crossMachine := crossScopeRegistrationLockName(perMachine)
	if crossUser != crossMachine {
		t.Fatal("opposite registry scopes must share the package-wide commit lock")
	}
	if crossUser == userA || crossUser == machineA {
		t.Fatal("the cross-scope commit lock must be distinct from the scope-specific registration locks")
	}
	if crossUser == crossScopeRegistrationLockName(other) {
		t.Fatal("different package names must use different cross-scope commit locks")
	}
	for _, name := range []string{userA, userB, machineA, crossUser} {
		if !strings.HasPrefix(name, `Global\`) {
			t.Fatalf("registration lock must use the cross-session Global namespace, got %q", name)
		}
	}

	// The error-returning wrapper resolves the real account SID for per-user
	// manifests and needs none for per-machine manifests.
	realSID, err := currentUserSIDString()
	if err != nil {
		t.Fatalf("current user SID: %v", err)
	}
	got, err := registrationLockName(perUser)
	if err != nil {
		t.Fatalf("per-user registration lock name: %v", err)
	}
	if want := registrationLockNameForSID(perUser, realSID); got != want {
		t.Fatalf("per-user registration lock name = %q, want %q for the current account", got, want)
	}
	got, err = registrationLockName(perMachine)
	if err != nil {
		t.Fatalf("per-machine registration lock name: %v", err)
	}
	if want := registrationLockNameForSID(perMachine, ""); got != want {
		t.Fatalf("per-machine registration lock name = %q, want %q", got, want)
	}
}

func TestCrossScopeMutexSecurityDescriptorLimitsAuthenticatedUsers(t *testing.T) {
	const sid = "S-1-5-21-1111"
	want := "D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;" + sid + ")(A;;0x00100001;;;AU)"
	if got := crossScopeMutexSDDL(sid); got != want {
		t.Fatalf("cross-scope mutex SDDL = %q, want %q", got, want)
	}
}

func TestCrossScopeRegistrationLockSerializesCommit(t *testing.T) {
	perUser := &exeformat.Manifest{Name: "TestAppCrossScopeCommit", PerUser: true}
	perMachine := &exeformat.Manifest{Name: "TestAppCrossScopeCommit", PerUser: false}
	first, err := acquireNamedLockWithOptions(crossScopeRegistrationLockName(perUser), perUser.Name, time.Second, true)
	if err != nil {
		t.Fatalf("first cross-scope lock: %v", err)
	}
	defer first.release()

	// The opposite scope uses the same package-wide object. A short timeout
	// keeps this regression test fast while proving that the second commit
	// cannot enter until the first one releases the mutex.
	result := make(chan error, 1)
	go func() {
		lock, err := acquireNamedLockWithOptions(crossScopeRegistrationLockName(perMachine), perMachine.Name, 100*time.Millisecond, true)
		if err == nil {
			lock.release()
		}
		result <- err
	}()
	select {
	case err := <-result:
		if !errors.Is(err, errInstallLockBusy) {
			t.Fatalf("opposite-scope commit while first lock is held = %v, want busy", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("opposite-scope lock acquisition did not finish")
	}

	first.release()
	second, err := acquireNamedLockWithOptions(crossScopeRegistrationLockName(perMachine), perMachine.Name, time.Second, true)
	if err != nil {
		t.Fatalf("cross-scope lock after release: %v", err)
	}
	second.release()
}

func TestRegistrationLockAllowsSimultaneousPerUserAccounts(t *testing.T) {
	manifest := &exeformat.Manifest{Name: "TestAppSIDLock", PerUser: true}
	original := currentUserSID
	t.Cleanup(func() { currentUserSID = original })

	// The first account holds its per-user registration lock. The main
	// goroutine stays pinned to its OS thread while holding the lock.
	currentUserSID = func() (string, error) { return "S-1-5-21-1111", nil }
	first, err := acquireRegistrationLock(manifest)
	if err != nil {
		t.Fatalf("first account lock: %v", err)
	}
	defer first.release()

	acquire := func() error {
		errCh := make(chan error, 1)
		go func() {
			// A different goroutine runs on a different OS thread while the
			// main goroutine holds its thread lock.
			lock, err := acquireRegistrationLock(manifest)
			if err == nil {
				lock.release()
			}
			errCh <- err
		}()
		return <-errCh
	}

	// A second account has an independent HKCU identity: it must acquire its
	// own lock while the first account still holds theirs. Before the locks
	// were scoped to the SID both accounts reached the same mutex and the
	// second CreateMutexW failed with access denied or busy.
	currentUserSID = func() (string, error) { return "S-1-5-21-2222", nil }
	if err := acquire(); err != nil {
		t.Fatalf("second account could not acquire its own registration lock while the first held theirs: %v", err)
	}

	// The same account from another thread must still serialize on the
	// shared per-user lock.
	currentUserSID = func() (string, error) { return "S-1-5-21-1111", nil }
	if err := acquire(); !errors.Is(err, errInstallLockBusy) {
		t.Fatalf("same account must still serialize across threads, got %v", err)
	}
}

func TestCurrentUserSIDStringMatchesAccount(t *testing.T) {
	got, err := currentUserSIDString()
	if err != nil {
		t.Fatalf("currentUserSIDString: %v", err)
	}
	// Compare against the account SID reported by an independent process.
	out, err := exec.Command("whoami", "/user", "/fo", "csv", "/nh").CombinedOutput()
	if err != nil {
		t.Fatalf("whoami /user: %v\n%s", err, out)
	}
	line := strings.TrimSpace(string(out))
	parts := strings.Split(line, `","`)
	if len(parts) != 2 {
		t.Fatalf("unexpected whoami output %q", line)
	}
	want := strings.TrimSuffix(parts[1], `"`)
	if got != want {
		t.Fatalf("currentUserSIDString() = %q, want current account SID %q", got, want)
	}
}

func TestInstallLockProcessHelper(t *testing.T) {
	mode := os.Getenv("NFPM_LOCK_HELPER")
	if mode == "" {
		t.Skip("helper process")
	}
	root := os.Getenv("NFPM_LOCK_ROOT")
	ready := os.Getenv("NFPM_LOCK_READY")
	release := os.Getenv("NFPM_LOCK_RELEASE")
	released := os.Getenv("NFPM_LOCK_RELEASED")
	exitFile := os.Getenv("NFPM_LOCK_EXIT")
	lock, err := acquireInstallLock(root)
	switch mode {
	case "hold":
		if err != nil {
			t.Fatalf("holding lock: %v", err)
		}
		if err := os.WriteFile(ready, []byte("ready"), 0o600); err != nil {
			t.Fatal(err)
		}
		waitForFile(t, release)
		lock.release()
		if err := os.WriteFile(released, []byte("released"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Stay alive after releasing so the parent can prove the mutex was
		// released while this process is still running.
		waitForFile(t, exitFile)
	default:
		t.Fatalf("unknown helper mode %q", mode)
	}
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}

func TestInstallLockReleaseFromSameThreadWhileProcessAlive(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	ready := filepath.Join(dir, "ready")
	release := filepath.Join(dir, "release")
	released := filepath.Join(dir, "released")
	exitFile := filepath.Join(dir, "exit")
	holder := exec.Command(os.Args[0], "-test.run=^TestInstallLockProcessHelper$")
	holder.Env = append(os.Environ(),
		"NFPM_LOCK_HELPER=hold",
		"NFPM_LOCK_ROOT="+root,
		"NFPM_LOCK_READY="+ready,
		"NFPM_LOCK_RELEASE="+release,
		"NFPM_LOCK_RELEASED="+released,
		"NFPM_LOCK_EXIT="+exitFile,
	)
	if err := holder.Start(); err != nil {
		t.Fatalf("starting lock holder: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- holder.Wait() }()
	stopped := false
	t.Cleanup(func() {
		_ = os.WriteFile(exitFile, []byte("exit"), 0o600)
		if !stopped {
			_ = holder.Process.Kill()
			<-done
		}
	})
	waitForFile(t, ready)

	// Hold our own handle to the same mutex object across the holder's
	// release. If ReleaseMutex failed or ran on the wrong thread, the wait
	// below observes WAIT_TIMEOUT or WAIT_ABANDONED on this very object
	// instead of a silently recreated mutex.
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	openMutex := kernel32.NewProc("OpenMutexW")
	waitForSingleObject := kernel32.NewProc("WaitForSingleObject")
	releaseMutex := kernel32.NewProc("ReleaseMutex")
	closeHandle := kernel32.NewProc("CloseHandle")
	namePtr, err := syscall.UTF16PtrFromString(installLockName(root))
	if err != nil {
		t.Fatal(err)
	}
	const (
		synchronize      = 0x00100000
		mutexModifyState = 0x0001
		waitObject0      = 0x0
		waitAbandoned    = 0x80
		waitTimeout      = 0x102
	)
	handle, _, callErr := openMutex.Call(synchronize|mutexModifyState, 0, uintptr(unsafe.Pointer(namePtr)))
	if handle == 0 {
		t.Fatalf("opening the holder's mutex: %v", callErr)
	}
	handleOpen := true
	defer func() {
		if handleOpen {
			_, _, _ = closeHandle.Call(handle)
		}
	}()

	// While the first process holds the lock, a second holder must be rejected.
	second, err := acquireInstallLock(root)
	if err == nil {
		second.release()
		t.Fatal("second holder acquired the lock while the first process held it")
	}
	if !errors.Is(err, errInstallLockBusy) {
		t.Fatalf("expected busy lock error, got %v", err)
	}

	if err := os.WriteFile(release, []byte("release"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitForFile(t, released)

	// The holder released the mutex it owned. Waiting on the handle held
	// across the release must return WAIT_OBJECT_0 on that same object:
	// WAIT_ABANDONED would mean the owning thread died without releasing,
	// and WAIT_TIMEOUT would mean ReleaseMutex never ran on the owning
	// thread. Wait and release from one pinned thread.
	runtime.LockOSThread()
	result, _, waitErr := waitForSingleObject.Call(handle, 5000)
	if uint32(result) != waitObject0 {
		runtime.UnlockOSThread()
		t.Fatalf("wait on the held mutex after release returned %#x (want WAIT_OBJECT_0=%#x, WAIT_ABANDONED=%#x, WAIT_TIMEOUT=%#x): %v",
			result, waitObject0, waitAbandoned, waitTimeout, waitErr)
	}
	_, _, _ = releaseMutex.Call(handle)
	_, _, _ = closeHandle.Call(handle)
	handleOpen = false
	runtime.UnlockOSThread()

	// Confirm the first process is still running, then let it exit.
	select {
	case err := <-done:
		stopped = true
		t.Fatalf("holder process exited before release completed: %v", err)
	default:
	}
	if err := os.WriteFile(exitFile, []byte("exit"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		stopped = true
		if err != nil {
			t.Fatalf("holder process failed: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("holder process did not exit")
	}
}
