//go:build windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goreleaser/nfpm/v2/internal/exeformat"
)

func TestUIFailureStopsBeforeInstallOrUninstallChanges(t *testing.T) {
	localAppData := t.TempDir()
	t.Setenv("LOCALAPPDATA", localAppData)
	manifest := &exeformat.Manifest{
		Name:    "TestApp",
		Version: "1.0.0",
		PerUser: true,
	}
	startErr := errors.New("ui init failed")
	failingUI := func(string, string, string, string, bool, bool) (*progressUI, error) {
		return nil, startErr
	}

	t.Run("install", func(t *testing.T) {
		root := filepath.Join(localAppData, "Programs", "TestAppInstall")
		prepared := &preparedPayload{installDir: "TestAppInstall"}
		code, err := runPrepared(false, false, false, false, "", manifest, prepared, failingUI)
		if code == 0 || !errors.Is(err, startErr) {
			t.Fatalf("expected UI startup error, got code=%d err=%v", code, err)
		}
		if !strings.Contains(err.Error(), "starting installer UI") {
			t.Fatalf("expected UI startup error context, got %v", err)
		}
		if _, statErr := os.Stat(root); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("install UI failure must not create %q: %v", root, statErr)
		}
	})

	t.Run("uninstall", func(t *testing.T) {
		root := filepath.Join(localAppData, "Programs", "TestAppUninstall")
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		appFile := filepath.Join(root, "app.txt")
		if err := os.WriteFile(appFile, []byte("app"), 0o600); err != nil {
			t.Fatal(err)
		}
		configDir := filepath.Join(localAppData, "TestAppUninstallCfg")
		if err := os.MkdirAll(configDir, 0o755); err != nil {
			t.Fatal(err)
		}
		configFile := filepath.Join(configDir, "settings.txt")
		if err := os.WriteFile(configFile, []byte("settings"), 0o600); err != nil {
			t.Fatal(err)
		}
		prepared := &preparedPayload{installDir: "TestAppUninstall", configPath: configDir}
		code, err := runPrepared(false, false, true, true, "", manifest, prepared, failingUI)
		if code == 0 || !errors.Is(err, startErr) {
			t.Fatalf("expected UI startup error, got code=%d err=%v", code, err)
		}
		if data, readErr := os.ReadFile(appFile); readErr != nil || string(data) != "app" {
			t.Fatalf("uninstall UI failure must not remove installed files: %v %q", readErr, data)
		}
		if data, readErr := os.ReadFile(configFile); readErr != nil || string(data) != "settings" {
			t.Fatalf("uninstall UI failure must not remove configuration: %v %q", readErr, data)
		}
	})
}
