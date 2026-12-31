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
	"unsafe"

	"github.com/goreleaser/nfpm/v2/internal/exeformat"
)

const createNoWindow = 0x08000000

func expandConfigPath(raw string) (string, error) {
	current := raw
	seen := map[string]bool{}
	for i := 0; i < 20; i++ {
		if !strings.Contains(current, "%") {
			return current, nil
		}
		if seen[current] {
			return "", fmt.Errorf("configuration path %q contains a cyclic environment reference", raw)
		}
		seen[current] = true
		var b strings.Builder
		for i := 0; i < len(current); {
			if current[i] != '%' {
				b.WriteByte(current[i])
				i++
				continue
			}
			j := strings.IndexByte(current[i+1:], '%')
			if j < 0 {
				return "", fmt.Errorf("configuration path %q has an invalid environment reference", raw)
			}
			name := current[i+1 : i+1+j]
			val, ok := os.LookupEnv(name)
			if !ok || val == "" {
				return "", fmt.Errorf("configuration path %q: environment variable %s is not set", raw, name)
			}
			b.WriteString(val)
			i += j + 2
		}
		current = b.String()
	}
	return "", fmt.Errorf("configuration path %q environment expansion is too deep", raw)
}

func longPathName(path string) string {
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	proc := kernel32.NewProc("GetLongPathNameW")
	src, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return path
	}
	n, _, _ := proc.Call(uintptr(unsafe.Pointer(src)), 0, 0)
	if n == 0 {
		return path
	}
	buf := make([]uint16, n+1)
	r, _, _ := proc.Call(
		uintptr(unsafe.Pointer(src)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
	)
	if r == 0 || int(r) >= len(buf) {
		return path
	}
	return syscall.UTF16ToString(buf[:r])
}

func canonicalPathForCheck(path string) (string, error) {
	path = filepath.Clean(path)
	var suffix []string
	current := path
	for {
		if _, err := os.Lstat(current); err == nil {
			resolved, err := filepath.EvalSymlinks(current)
			if err != nil {
				return "", err
			}
			resolved = longPathName(resolved)
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return filepath.Clean(resolved), nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		next := filepath.Dir(current)
		if next == current {
			return path, nil
		}
		suffix = append(suffix, filepath.Base(current))
		current = next
	}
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
	rootCanon, err := canonicalPathForCheck(root)
	if err != nil {
		return "", fmt.Errorf("resolving install folder for configuration check: %w", err)
	}
	cfgCanon, err := canonicalPathForCheck(cleaned)
	if err != nil {
		return "", fmt.Errorf("resolving configuration path: %w", err)
	}
	sep := string(filepath.Separator)
	if strings.EqualFold(cfgCanon, rootCanon) ||
		strings.HasPrefix(strings.ToLower(rootCanon), strings.ToLower(cfgCanon)+sep) {
		return "", fmt.Errorf("configuration path %q must not be the install folder or contain it", cleaned)
	}
	return cleaned, nil
}

func uninstall(m *exeformat.Manifest, p *preparedPayload, prog *progressUI, removeConfig bool) error {
	root, err := resolveRoot(m, p.installDir)
	if err != nil {
		return err
	}
	lock, err := acquireInstallLock(root)
	if err != nil {
		return err
	}
	defer lock.release()
	regLock, err := acquireRegistrationLock(m)
	if err != nil {
		return err
	}
	defer regLock.release()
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
	if stateExists {
		fingerprint, err := uninstallFingerprint(m, p)
		if err != nil {
			return err
		}
		if state.ManifestHash != fingerprint {
			return fmt.Errorf("package %q is installed from a different release; run %q to uninstall it", m.Name, filepath.Join(root, exeformat.UninstallerName))
		}
	}
	selfOwned := samePath(exePath, filepath.Join(root, exeformat.UninstallerName))
	statePath := filepath.Join(root, exeformat.StateName)
	existing, err := registeredInstallLocations(m)
	if err != nil {
		return err
	}
	registeredAtRoot := false
	for _, inst := range existing {
		if inst.perUser != m.PerUser {
			return crossScopeRegistrationError(m, inst, root, true)
		}
		if inst.location != "" && !samePath(inst.location, root) {
			return fmt.Errorf("package %q is installed in %q, not %q; uninstall it from that location", m.Name, inst.location, root)
		}
		if inst.location != "" && samePath(inst.location, root) {
			registeredAtRoot = true
		}
	}
	if !(stateExists && state.Finalizing) &&
		!(stateExists && selfOwned) &&
		!(registeredAtRoot && (stateExists || selfOwned)) {
		return fmt.Errorf("package %q has no matching uninstall registration or ownership record in %q", m.Name, root)
	}
	totalSteps := 3
	doneSteps := 0
	step := func(label string) {
		doneSteps++
		prog.set(label, doneSteps, totalSteps)
	}
	finish := func() error {
		// Record finalization before touching the registry so a retry after a
		// failed registry deletion resumes here without re-running hooks.
		fingerprint, err := uninstallFingerprint(m, p)
		if err != nil {
			return err
		}
		if !(stateExists && state.Finalizing) && (stateExists || rootExists) {
			finalizing := state
			finalizing.Name = m.Name
			finalizing.ManifestHash = fingerprint
			finalizing.Finalizing = true
			if err := writeState(statePath, finalizing); err != nil {
				return fmt.Errorf("writing uninstall finalization state: %w", err)
			}
			state.Finalizing = true
			state.ManifestHash = fingerprint
		}
		if selfOwned {
			// The installed uninstaller cannot delete itself. Hand cleanup to
			// the detached helper and leave the finalization state and
			// uninstall entry in place until that helper commits the removal.
			// Report a distinct pending result so unattended callers do not
			// record the removal as complete before the helper finishes.
			step("Finishing uninstall")
			if err := prepareSelfCleanup(exePath, root, statePath); err != nil {
				return fmt.Errorf("starting uninstall cleanup: %w", err)
			}
			return errCleanupPending
		}
		// The early registry check happened before remove hooks and file
		// deletion. Serialize the final opposite-scope recheck and every
		// registry deletion/restoration with installs and detached cleanup.
		crossLock, err := acquireCrossScopeLock(m)
		if err != nil {
			return err
		}
		defer crossLock.release()
		if err := checkCrossScopeRegistration(m, root, true); err != nil {
			return err
		}
		snap, err := snapshotUninstall(m)
		if err != nil {
			return fmt.Errorf("snapshotting uninstall entry: %w", err)
		}
		step("Removing uninstall entry")
		if err := deleteUninstallEntry(m); err != nil {
			return err
		}
		step("Removing install state")
		if err := os.Remove(statePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			// Restore the actual entry so Apps & Features keeps a retry command.
			if restoreErr := restoreUninstallSnapshot(m, snap); restoreErr != nil {
				return fmt.Errorf("%w (restoring uninstall entry: %v)", err, restoreErr)
			}
			return err
		}
		step("Removing install folder")
		if err := removeOwnedFile(filepath.Join(root, exeformat.UninstallerName)); err != nil {
			// Restore the finalization state and actual uninstall entry so
			// Apps & Features keeps a retry command and completed hooks do not
			// run again.
			var restoreErrs []error
			finalizing := state
			finalizing.Name = m.Name
			finalizing.ManifestHash = fingerprint
			finalizing.Finalizing = true
			if stateExists || rootExists {
				if writeErr := writeState(statePath, finalizing); writeErr != nil {
					restoreErrs = append(restoreErrs, fmt.Errorf("restoring uninstall state: %w", writeErr))
				}
			}
			if restoreErr := restoreUninstallSnapshot(m, snap); restoreErr != nil {
				restoreErrs = append(restoreErrs, fmt.Errorf("restoring uninstall entry: %w", restoreErr))
			}
			if len(restoreErrs) > 0 {
				return fmt.Errorf("%w (%v)", err, errors.Join(restoreErrs...))
			}
			return err
		}
		if err := os.Remove(root); err != nil && !errors.Is(err, os.ErrNotExist) {
			entries, readErr := os.ReadDir(root)
			if readErr != nil || len(entries) == 0 {
				return err
			}
			// User-created files remain; leaving the non-empty folder is expected.
		}
		return nil
	}
	if stateExists && state.Finalizing {
		prog.set("Finishing uninstall", 0, totalSteps)
		return finish()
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
	var plans []shortcutPlan
	if stateExists {
		totalSteps = len(state.Files) + len(state.Shortcuts) + 4 + extraSteps
		prog.set("Preparing uninstall", 0, totalSteps)
		// Write the state before running hooks or deleting files so a read-only
		// or locked state file fails before any side effects occur.
		if err := writeState(statePath, state); err != nil {
			return fmt.Errorf("updating uninstall state: %w", err)
		}
		if m.PreRemove != nil {
			step("Running pre-remove script")
			if !state.PreRemoveDone {
				if err := runScript(p.preRemove, m.PreRemove.Ext, root, prog); err != nil {
					return fmt.Errorf("preremove script: %w", err)
				}
				state.PreRemoveDone = true
				if err := writeState(statePath, state); err != nil {
					return fmt.Errorf("writing uninstall state: %w", err)
				}
			}
		}
		for _, rel := range state.Files {
			abs := filepath.Join(root, filepath.FromSlash(rel))
			step("Removing " + rel)
			if samePath(abs, exePath) {
				selfOwned = true
				continue
			}
			if strings.EqualFold(rel, exeformat.UninstallerName) {
				// Keep the installed uninstaller until the registry and state
				// are removed so a failed step can still retry through it.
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
			if !state.ConfigRemoved {
				if err := os.RemoveAll(configPath); err != nil {
					return fmt.Errorf("removing configuration data: %w", err)
				}
				state.ConfigRemoved = true
				if err := writeState(statePath, state); err != nil {
					return fmt.Errorf("writing uninstall state: %w", err)
				}
			}
		}
		if m.PostRemove != nil {
			step("Running post-remove script")
			if !state.PostRemoveDone {
				if err := runScript(p.postRemove, m.PostRemove.Ext, root, prog); err != nil {
					return fmt.Errorf("postremove script: %w", err)
				}
				state.PostRemoveDone = true
				if err := writeState(statePath, state); err != nil {
					return fmt.Errorf("writing uninstall state: %w", err)
				}
			}
		}
		return finish()
	}

	totalSteps = 3 + extraSteps
	if resolved, _, err := resolveShortcutPlans(m, p, root); err == nil {
		plans = resolved
		totalSteps = len(plans) + 3 + extraSteps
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
	return finish()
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
	cmdPath, err := system32Tool("cmd.exe")
	if err != nil {
		return
	}
	pingPath, err := system32Tool("ping.exe")
	if err != nil {
		return
	}
	cmd := exec.Command(cmdPath)
	// The helper runs with its working directory set to the temporary helper
	// folder. Start the deleter from its parent so rmdir can remove that
	// folder after the helper exits.
	cmd.Dir = filepath.Dir(root)
	cmd.Env = append(os.Environ(),
		"NFPM_SELF_DELETE_EXE="+exePath,
		"NFPM_SELF_DELETE_ROOT="+root,
	)
	cmdLine := fmt.Sprintf(
		`"%s" /d /S /C ""%s" -n 2 127.0.0.1 >NUL & del /F /Q "%%NFPM_SELF_DELETE_EXE%%" & rmdir "%%NFPM_SELF_DELETE_ROOT%%""`,
		cmdPath, pingPath,
	)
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
