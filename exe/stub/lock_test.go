//go:build windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goreleaser/nfpm/v2/internal/exeformat"
)

func TestInstallLockNamesAreGlobalAndRegistrationScoped(t *testing.T) {
	rootName := installLockName(`C:\Program Files\App`)
	if !strings.HasPrefix(rootName, `Global\`) {
		t.Fatalf("install lock must use the cross-session Global namespace, got %q", rootName)
	}
	first := &exeformat.Manifest{Name: "TestApp", PerUser: true}
	second := &exeformat.Manifest{Name: "TestApp", PerUser: false}
	if registrationLockName(first) != registrationLockName(second) {
		t.Fatal("registration lock must serialize both registry scopes for the same package name")
	}
	other := &exeformat.Manifest{Name: "OtherApp"}
	if registrationLockName(first) == registrationLockName(other) {
		t.Fatal("different package names must use different registration locks")
	}
	if !strings.HasPrefix(registrationLockName(first), `Global\`) {
		t.Fatal("registration lock must use the cross-session Global namespace")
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
	acquired := os.Getenv("NFPM_LOCK_ACQUIRED")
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
		// Stay alive after releasing so the parent can prove a second holder
		// acquires the mutex while this process is still running.
		waitForFile(t, exitFile)
	case "acquire":
		if err != nil {
			t.Fatalf("acquiring lock: %v", err)
		}
		if err := os.WriteFile(acquired, []byte("acquired"), 0o600); err != nil {
			t.Fatal(err)
		}
		lock.release()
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
	acquired := filepath.Join(dir, "acquired")
	exitFile := filepath.Join(dir, "exit")
	helperEnv := []string{
		"NFPM_LOCK_HELPER=hold",
		"NFPM_LOCK_ROOT=" + root,
		"NFPM_LOCK_READY=" + ready,
		"NFPM_LOCK_RELEASE=" + release,
		"NFPM_LOCK_RELEASED=" + released,
		"NFPM_LOCK_EXIT=" + exitFile,
	}
	holder := exec.Command(os.Args[0], "-test.run=^TestInstallLockProcessHelper$")
	holder.Env = append(os.Environ(), helperEnv...)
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

	// The first process remains alive after releasing. The mutex must be
	// acquirable by another process now, which also verifies it was released
	// instead of being pinned to a thread that no longer owns it.
	acquirer := exec.Command(os.Args[0], "-test.run=^TestInstallLockProcessHelper$")
	acquirer.Env = append(os.Environ(),
		"NFPM_LOCK_HELPER=acquire",
		"NFPM_LOCK_ROOT="+root,
		"NFPM_LOCK_ACQUIRED="+acquired,
	)
	if out, err := acquirer.CombinedOutput(); err != nil {
		t.Fatalf("second process could not acquire released lock: %v\n%s", err, out)
	}
	waitForFile(t, acquired)

	// Confirm the first process is still running at the time of acquisition.
	select {
	case err := <-done:
		stopped = true
		t.Fatalf("holder process exited before second holder ran: %v", err)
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
