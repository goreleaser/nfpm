//go:build windows

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/goreleaser/nfpm/v2/internal/exeformat"
)

const (
	cleanupAfterExitFlag = "--nfpm-cleanup-after-exit"

	cleanupEnvParentPID   = "NFPM_CLEANUP_PARENT_PID"
	cleanupEnvExe         = "NFPM_CLEANUP_EXE"
	cleanupEnvRoot        = "NFPM_CLEANUP_ROOT"
	cleanupEnvState       = "NFPM_CLEANUP_STATE"
	cleanupEnvStateBackup = "NFPM_CLEANUP_STATE_BACKUP"

	// cleanupEnvTestHold is a test hook: when set, the cleanup helper
	// announces the pause at <value>.ready and then waits for <value> to
	// appear before acquiring locks, so a test can interleave a reinstall
	// into the uninstall handoff.
	cleanupEnvTestHold = "NFPM_TEST_CLEANUP_HOLD"
)

// errCleanupPending signals that the installed uninstaller handed the
// remaining cleanup to a detached helper; the removal has not completed yet.
var errCleanupPending = errors.New("uninstall cleanup pending in detached helper")

// errStaleCleanupHandoff signals that the live install state or uninstall
// registration no longer belongs to this cleanup handoff.
var errStaleCleanupHandoff = errors.New("cleanup handoff is stale")

func mergeEnv(overrides map[string]string) []string {
	env := make([]string, 0, len(os.Environ())+len(overrides))
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if _, ok := overrides[strings.ToUpper(key)]; ok {
			continue
		}
		env = append(env, entry)
	}
	for key, value := range overrides {
		env = append(env, key+"="+value)
	}
	return env
}

func prepareSelfCleanup(exePath, root, statePath string) error {
	dir, err := os.MkdirTemp("", "nfpm-cleanup-*")
	if err != nil {
		return err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(dir)
		}
	}()
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	helper := filepath.Join(dir, exeformat.UninstallerName)
	if err := copyFileContents(exePath, helper, 0o700); err != nil {
		return fmt.Errorf("copying cleanup helper: %w", err)
	}
	stateBackup := filepath.Join(dir, "state.json")
	if err := copyFileContents(statePath, stateBackup, 0o600); err != nil {
		return fmt.Errorf("backing up uninstall state for cleanup: %w", err)
	}
	cmd := exec.Command(helper, cleanupAfterExitFlag)
	cmd.Dir = dir
	cmd.Env = mergeEnv(map[string]string{
		cleanupEnvParentPID:   strconv.Itoa(os.Getpid()),
		cleanupEnvExe:         exePath,
		cleanupEnvRoot:        root,
		cleanupEnvState:       statePath,
		cleanupEnvStateBackup: stateBackup,
	})
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow,
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting cleanup helper: %w", err)
	}
	keep = true
	_ = cmd.Process.Release()
	return nil
}

func waitForParentExit(pid int) error {
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	openProcess := kernel32.NewProc("OpenProcess")
	const processSynchronize = 0x00100000
	handle, _, callErr := openProcess.Call(processSynchronize, 0, uintptr(pid))
	if handle == 0 {
		// The parent may already have exited before the helper started.
		if errno, ok := callErr.(syscall.Errno); ok && errno == 87 {
			return nil
		}
		if errno, ok := callErr.(syscall.Errno); ok && errno == 0 {
			return nil
		}
		return fmt.Errorf("opening parent process %d: %v", pid, callErr)
	}
	closeHandle := kernel32.NewProc("CloseHandle")
	defer func() { _, _, _ = closeHandle.Call(handle) }()
	waitForSingleObject := kernel32.NewProc("WaitForSingleObject")
	result, _, callErr := waitForSingleObject.Call(handle, 0xFFFFFFFF)
	if uint32(result) != 0 {
		return fmt.Errorf("waiting for parent process %d: %v (result %#x)", pid, callErr, result)
	}
	return nil
}

func acquireLockWait(acquire func() (*installLock, error), timeout time.Duration) (*installLock, error) {
	deadline := time.Now().Add(timeout)
	for {
		lock, err := acquire()
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, errInstallLockBusy) || time.Now().After(deadline) {
			return nil, err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func acquireInstallLockWait(root string, timeout time.Duration) (*installLock, error) {
	return acquireLockWait(func() (*installLock, error) {
		return acquireInstallLock(root)
	}, timeout)
}

func acquireRegistrationLockWait(manifest *exeformat.Manifest, timeout time.Duration) (*installLock, error) {
	return acquireLockWait(func() (*installLock, error) {
		return acquireRegistrationLock(manifest)
	}, timeout)
}

func waitForFileExists(path string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %s", path)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// validateCleanupHandoff verifies under both locks that the live finalization
// record and uninstall registration still belong to this handoff before the
// helper deletes anything. A same-root reinstall that won the locks after the
// uninstaller exited writes a fresh non-finalizing state, a new registration,
// and a new uninstaller; deleting those would strip the new install of its
// uninstall records.
func validateCleanupHandoff(manifest *exeformat.Manifest, root, statePath, stateBackup string) error {
	backupData, err := os.ReadFile(stateBackup)
	if err != nil {
		return fmt.Errorf("reading cleanup state backup: %w", err)
	}
	var backup installState
	if err := json.Unmarshal(backupData, &backup); err != nil {
		return fmt.Errorf("parsing cleanup state backup: %w", err)
	}
	liveData, err := os.ReadFile(statePath)
	if err != nil {
		return fmt.Errorf("reading live install state: %w", err)
	}
	var live installState
	if err := json.Unmarshal(liveData, &live); err != nil {
		return fmt.Errorf("parsing live install state: %w", err)
	}
	if !backup.Finalizing || !live.Finalizing ||
		!strings.EqualFold(live.Name, manifest.Name) ||
		backup.ManifestHash == "" || live.ManifestHash != backup.ManifestHash {
		return errStaleCleanupHandoff
	}
	// A missing registration is consistent with an earlier attempt of this
	// same cleanup having removed it already; a present one must still point
	// at this install root and uninstaller.
	snap, err := snapshotUninstall(manifest)
	if err != nil {
		return fmt.Errorf("snapshotting uninstall entry: %w", err)
	}
	if snap.keyExisted {
		location, ok := registryStringValue(snap.values["InstallLocation"])
		if !ok || !samePath(location, root) {
			return errStaleCleanupHandoff
		}
		uninstallerPath := filepath.Join(root, exeformat.UninstallerName)
		uninstallString, ok := registryStringValue(snap.values["UninstallString"])
		if !ok || !strings.Contains(strings.ToLower(uninstallString), strings.ToLower(uninstallerPath)) {
			return errStaleCleanupHandoff
		}
	}
	return nil
}

func finishHelper(self, stateBackup string) {
	if stateBackup != "" {
		_ = os.Remove(stateBackup)
	}
	scheduleSelfDelete(self, filepath.Dir(self))
}

func runCleanupAfterExit() int {
	self, err := os.Executable()
	if err != nil {
		return 1
	}
	self = filepath.Clean(self)
	pid, err := strconv.Atoi(os.Getenv(cleanupEnvParentPID))
	if err != nil {
		return 1
	}
	root := os.Getenv(cleanupEnvRoot)
	exePath := os.Getenv(cleanupEnvExe)
	statePath := os.Getenv(cleanupEnvState)
	stateBackup := os.Getenv(cleanupEnvStateBackup)
	if root == "" || exePath == "" || statePath == "" || stateBackup == "" {
		return 1
	}
	// Until the helper is able to commit cleanup, the parent leaves the
	// finalization state and uninstall entry in place. Failures here therefore
	// preserve a working retry path through the installed uninstaller.
	if err := waitForParentExit(pid); err != nil {
		finishHelper(self, stateBackup)
		return 1
	}
	if hold := os.Getenv(cleanupEnvTestHold); hold != "" {
		// Test hook: pause before lock acquisition so a test can complete a
		// reinstall in between and verify the stale handoff is preserved.
		if err := os.WriteFile(hold+".ready", []byte("holding"), 0o600); err == nil {
			defer os.Remove(hold + ".ready")
		}
		if err := waitForFileExists(hold, 30*time.Second); err != nil {
			finishHelper(self, stateBackup)
			return 1
		}
	}
	lock, err := acquireInstallLockWait(root, 10*time.Second)
	if err != nil {
		finishHelper(self, stateBackup)
		return 1
	}
	defer lock.release()
	manifest, _, payloadFile, err := loadPayload()
	if err != nil {
		finishHelper(self, stateBackup)
		return 1
	}
	defer payloadFile.Close()
	regLock, err := acquireRegistrationLockWait(manifest, 10*time.Second)
	if err != nil {
		finishHelper(self, stateBackup)
		return 1
	}
	defer regLock.release()
	// Validate and commit the handoff under the same package-wide lock used
	// by install and uninstall. This prevents an opposite-scope registration
	// from appearing between the handoff check and registry deletion.
	crossLock, err := acquireCrossScopeLock(manifest)
	if err != nil {
		finishHelper(self, stateBackup)
		return 1
	}
	defer crossLock.release()
	if err := validateCleanupHandoff(manifest, root, statePath, stateBackup); err != nil {
		// A reinstall or a later cleanup attempt owns the live records now;
		// leave state, registration, and uninstaller untouched.
		finishHelper(self, stateBackup)
		return 1
	}
	if err := checkCrossScopeRegistration(manifest, root, true); err != nil {
		finishHelper(self, stateBackup)
		return 1
	}
	snap, err := snapshotUninstall(manifest)
	if err != nil {
		finishHelper(self, stateBackup)
		return 1
	}
	if err := deleteUninstallEntry(manifest); err != nil {
		_ = restoreUninstallSnapshot(manifest, snap)
		finishHelper(self, stateBackup)
		return 1
	}
	if err := os.Remove(statePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		_ = restoreUninstallSnapshot(manifest, snap)
		finishHelper(self, stateBackup)
		return 1
	}
	if err := os.Remove(exePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		// Restore the retry entry when the installed uninstaller is still
		// locked or otherwise cannot be deleted yet.
		restored := true
		if err := copyFileContents(stateBackup, statePath, 0o600); err != nil {
			restored = false
		}
		if err := restoreUninstallSnapshot(manifest, snap); err != nil {
			restored = false
		}
		if restored {
			finishHelper(self, stateBackup)
			return 1
		}
		scheduleSelfDelete(self, filepath.Dir(self))
		return 1
	}
	if err := os.Remove(root); err != nil && !errors.Is(err, os.ErrNotExist) {
		entries, readErr := os.ReadDir(root)
		if readErr != nil || len(entries) == 0 {
			finishHelper(self, stateBackup)
			return 1
		}
	}
	finishHelper(self, stateBackup)
	return 0
}
