//go:build windows

package main

import (
	"errors"
	"strings"
	"testing"
)

func TestExpandConfigPathRecursive(t *testing.T) {
	t.Setenv("NFPM_TEST_A", `%NFPM_TEST_B%`)
	t.Setenv("NFPM_TEST_B", `C:\cfg`)
	got, err := expandConfigPath(`%NFPM_TEST_A%\app`)
	if err != nil {
		t.Fatalf("expandConfigPath: %v", err)
	}
	if got != `C:\cfg\app` {
		t.Fatalf("got %q, want %q", got, `C:\cfg\app`)
	}
}

func TestExpandConfigPathCycleAndMissing(t *testing.T) {
	t.Setenv("NFPM_TEST_CYCLE_A", `%NFPM_TEST_CYCLE_B%`)
	t.Setenv("NFPM_TEST_CYCLE_B", `%NFPM_TEST_CYCLE_A%`)
	if _, err := expandConfigPath(`%NFPM_TEST_CYCLE_A%\app`); err == nil {
		t.Fatal("expected cyclic environment reference to fail")
	}
	if _, err := expandConfigPath(`%NFPM_TEST_MISSING_VAR%\app`); err == nil {
		t.Fatal("expected missing environment variable to fail")
	}
}

func TestRollbackErrorCancellationWithRollbackFailure(t *testing.T) {
	if err := rollbackError(errCancelled, nil); !errors.Is(err, errCancelled) {
		t.Fatalf("expected errCancelled, got %v", err)
	}
	rollbackErr := errors.New("file locked")
	err := rollbackError(errCancelled, rollbackErr)
	if errors.Is(err, errCancelled) {
		t.Fatalf("rollback failure must not report plain cancellation: %v", err)
	}
	if !errors.Is(err, rollbackErr) || !strings.Contains(err.Error(), "rollback failed") {
		t.Fatalf("unexpected error: %v", err)
	}
	other := errors.New("install failed")
	err = rollbackError(other, rollbackErr)
	if !errors.Is(err, other) {
		t.Fatalf("other cause should remain wrapped: %v", err)
	}
}
