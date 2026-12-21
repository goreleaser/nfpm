//go:build windows

package main

import (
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
)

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
