//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/goreleaser/nfpm/v2/internal/exeformat"
)

const createNoWindow = 0x08000000

func uninstall(m *exeformat.Manifest, p *preparedPayload) error {
	root, err := resolveRoot(m, p.installDir)
	if err != nil {
		return err
	}
	exePath, err := os.Executable()
	if err != nil {
		return err
	}
	exePath = filepath.Clean(exePath)
	rootInfo, err := os.Stat(root)
	rootExists := err == nil
	if err == nil && !rootInfo.IsDir() {
		return fmt.Errorf("install path %q is not a directory", root)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	state, stateExists, err := loadState(root, rootExists)
	if err != nil {
		return err
	}
	selfOwned := samePath(exePath, filepath.Join(root, exeformat.UninstallerName))
	if stateExists {
		for _, rel := range state.Files {
			abs := filepath.Join(root, filepath.FromSlash(rel))
			if samePath(abs, exePath) {
				selfOwned = true
				continue
			}
			if err := removeOwnedFile(abs); err != nil {
				return err
			}
		}
		for _, shortcut := range state.Shortcuts {
			if err := removeOwnedFile(shortcut); err != nil {
				return err
			}
		}
		if err := deleteUninstallEntry(m); err != nil {
			return err
		}
		statePath := filepath.Join(root, exeformat.StateName)
		if err := os.Remove(statePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		dirs := map[string]bool{}
		for _, dir := range state.Dirs {
			dirs[dir] = true
		}
		removeEmptyDirs(root, dirs)
	} else {
		plans, _, err := resolveShortcutPlans(m, p, root)
		if err == nil {
			for _, plan := range plans {
				if err := removeOwnedFile(plan.abs); err != nil {
					return err
				}
			}
		}
		if err := deleteUninstallEntry(m); err != nil {
			return err
		}
	}
	if selfOwned {
		scheduleSelfDelete(exePath, root)
		return nil
	}
	if err := os.Remove(root); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func samePath(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

func removeOwnedFile(abs string) error {
	info, err := os.Lstat(abs)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		return nil
	}
	if err := os.Remove(abs); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func scheduleSelfDelete(exePath, root string) {
	cmdLine := fmt.Sprintf(
		`cmd.exe /S /C "ping -n 2 127.0.0.1 >NUL & del /F /Q "%s" & rmdir "%s""`,
		exePath, root,
	)
	cmd := exec.Command("cmd.exe")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine:       cmdLine,
		HideWindow:    true,
		CreationFlags: createNoWindow,
	}
	if err := cmd.Start(); err != nil {
		return
	}
	_ = cmd.Process.Release()
}
