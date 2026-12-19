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

func expandConfigPath(raw string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(raw); {
		if raw[i] != '%' {
			b.WriteByte(raw[i])
			i++
			continue
		}
		j := strings.IndexByte(raw[i+1:], '%')
		if j < 0 {
			return "", fmt.Errorf("configuration path %q has an invalid environment reference", raw)
		}
		name := raw[i+1 : i+1+j]
		val, ok := os.LookupEnv(name)
		if !ok || val == "" {
			return "", fmt.Errorf("configuration path %q: environment variable %s is not set", raw, name)
		}
		b.WriteString(val)
		i += j + 2
	}
	return b.String(), nil
}

func resolveConfigPath(raw, root string) (string, error) {
	expanded, err := expandConfigPath(raw)
	if err != nil {
		return "", err
	}
	cleaned, err := exeformat.ValidateConfigPath(expanded)
	if err != nil {
		return "", fmt.Errorf("configuration path: %w", err)
	}
	sep := string(filepath.Separator)
	if samePath(cleaned, root) || strings.HasPrefix(strings.ToLower(root), strings.ToLower(cleaned)+sep) {
		return "", fmt.Errorf("configuration path %q must not be the install folder or contain it", cleaned)
	}
	return cleaned, nil
}

func uninstall(m *exeformat.Manifest, p *preparedPayload, prog *progressUI, removeConfig bool) error {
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
	if stateExists && !strings.EqualFold(state.Name, m.Name) {
		return fmt.Errorf("install folder %q is owned by package %q, not %q", root, state.Name, m.Name)
	}
	var configPath string
	if removeConfig && p.configPath != "" {
		configPath, err = resolveConfigPath(p.configPath, root)
		if err != nil {
			return err
		}
	}
	extraSteps := 0
	if m.PreRemove != nil {
		extraSteps++
	}
	if m.PostRemove != nil {
		extraSteps++
	}
	if configPath != "" {
		extraSteps++
	}
	selfOwned := samePath(exePath, filepath.Join(root, exeformat.UninstallerName))
	var plans []shortcutPlan
	if stateExists {
		totalSteps := len(state.Files) + len(state.Shortcuts) + 4 + extraSteps
		doneSteps := 0
		step := func(label string) {
			doneSteps++
			prog.set(label, doneSteps, totalSteps)
		}
		prog.set("Preparing uninstall", 0, totalSteps)
		if m.PreRemove != nil {
			step("Running pre-remove script")
			if err := runScript(p.preRemove, m.PreRemove.Ext, root, prog); err != nil {
				return fmt.Errorf("preremove script: %w", err)
			}
		}
		for _, rel := range state.Files {
			abs := filepath.Join(root, filepath.FromSlash(rel))
			step("Removing " + rel)
			if samePath(abs, exePath) {
				selfOwned = true
				continue
			}
			if err := removeOwnedFile(abs); err != nil {
				return err
			}
		}
		for _, shortcut := range state.Shortcuts {
			step("Removing shortcut " + filepath.Base(shortcut))
			if err := removeOwnedFile(shortcut); err != nil {
				return err
			}
		}
		step("Cleaning up folders")
		dirs := map[string]bool{}
		for _, dir := range state.Dirs {
			dirs[dir] = true
		}
		removeEmptyDirs(root, dirs)
		if configPath != "" {
			step("Removing configuration data")
			if err := os.RemoveAll(configPath); err != nil {
				return fmt.Errorf("removing configuration data: %w", err)
			}
		}
		if m.PostRemove != nil {
			step("Running post-remove script")
			if err := runScript(p.postRemove, m.PostRemove.Ext, root, prog); err != nil {
				return fmt.Errorf("postremove script: %w", err)
			}
		}
		// Keep the uninstall entry and state until every removal step has
		// succeeded so Apps & Features can retry a partially failed uninstall.
		// Remove the state first: if it is locked, the registry entry must stay
		// so the retry command remains available.
		step("Removing install state")
		statePath := filepath.Join(root, exeformat.StateName)
		if err := os.Remove(statePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		step("Removing uninstall entry")
		if err := deleteUninstallEntry(m); err != nil {
			return err
		}
		if selfOwned {
			step("Finishing uninstall")
			scheduleSelfDelete(exePath, root)
			return nil
		}
		step("Removing install folder")
		if err := os.Remove(root); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}

	totalSteps := 2 + extraSteps
	if resolved, _, err := resolveShortcutPlans(m, p, root); err == nil {
		plans = resolved
		totalSteps = len(plans) + 2 + extraSteps
	}
	doneSteps := 0
	step := func(label string) {
		doneSteps++
		prog.set(label, doneSteps, totalSteps)
	}
	prog.set("Preparing uninstall", 0, totalSteps)
	if m.PreRemove != nil {
		step("Running pre-remove script")
		if err := runScript(p.preRemove, m.PreRemove.Ext, root, prog); err != nil {
			return fmt.Errorf("preremove script: %w", err)
		}
	}
	for _, plan := range plans {
		step("Removing shortcut " + plan.spec.Name)
		if err := removeOwnedFile(plan.abs); err != nil {
			return err
		}
	}
	if configPath != "" {
		step("Removing configuration data")
		if err := os.RemoveAll(configPath); err != nil {
			return fmt.Errorf("removing configuration data: %w", err)
		}
	}
	if m.PostRemove != nil {
		step("Running post-remove script")
		if err := runScript(p.postRemove, m.PostRemove.Ext, root, prog); err != nil {
			return fmt.Errorf("postremove script: %w", err)
		}
	}
	// Keep the uninstall entry until every removal step has succeeded so
	// Apps & Features can retry a partially failed uninstall.
	step("Removing uninstall entry")
	if err := deleteUninstallEntry(m); err != nil {
		return err
	}
	if selfOwned {
		step("Finishing uninstall")
		scheduleSelfDelete(exePath, root)
		return nil
	}
	step("Removing install folder")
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
