//go:build windows

package main

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/goreleaser/nfpm/v2/internal/exeformat"
)

var errCancelled = errors.New("installation cancelled")

type cancelReader struct {
	r    io.Reader
	prog *progressUI
}

func (cr cancelReader) Read(p []byte) (int, error) {
	if cr.prog.isCancelled() {
		return 0, errCancelled
	}
	return cr.r.Read(p)
}

func checkCancel(prog *progressUI) error {
	if prog.isCancelled() {
		return errCancelled
	}
	return nil
}

type payloadFile struct {
	zf    *zip.File
	rel   string
	isDir bool
}

type preparedPayload struct {
	installDir            string
	dirs                  []string
	files                 []payloadFile
	pre, post             []byte
	preRemove, postRemove []byte
	configPath            string
	shortcuts             []exeformat.Shortcut
}

type installState struct {
	Name           string   `json:"name,omitempty"`
	ManifestHash   string   `json:"manifest_hash,omitempty"`
	Finalizing     bool     `json:"finalizing,omitempty"`
	PreRemoveDone  bool     `json:"preremove_done,omitempty"`
	ConfigRemoved  bool     `json:"config_removed,omitempty"`
	PostRemoveDone bool     `json:"postremove_done,omitempty"`
	Files          []string `json:"files,omitempty"`
	Dirs           []string `json:"dirs,omitempty"`
	Shortcuts      []string `json:"shortcuts,omitempty"`
}

func uninstallFingerprint(m *exeformat.Manifest, p *preparedPayload) (string, error) {
	identity := struct {
		Manifest   exeformat.Manifest `json:"manifest"`
		PreRemove  []byte             `json:"preremove,omitempty"`
		PostRemove []byte             `json:"postremove,omitempty"`
	}{
		Manifest:   *m,
		PreRemove:  p.preRemove,
		PostRemove: p.postRemove,
	}
	data, err := json.Marshal(identity)
	if err != nil {
		return "", fmt.Errorf("encoding installer identity: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func preparePayload(zr *zip.Reader, m *exeformat.Manifest) (*preparedPayload, error) {
	installDir, err := exeformat.CleanInstallDir(m.InstallDir)
	if err != nil {
		return nil, fmt.Errorf("installer manifest: %w", err)
	}
	p := &preparedPayload{installDir: installDir}
	if m.ConfigPath != "" {
		configPath, err := exeformat.ValidateConfigPath(m.ConfigPath)
		if err != nil {
			return nil, fmt.Errorf("installer manifest configuration path: %w", err)
		}
		p.configPath = configPath
	}
	scriptPaths := map[string]bool{}
	for _, script := range []*exeformat.Script{m.PreInstall, m.PostInstall, m.PreRemove, m.PostRemove} {
		if script != nil {
			scriptPaths[script.Path] = true
		}
	}
	p.pre, err = readScript(zr, m.PreInstall, "preinstall")
	if err != nil {
		return nil, err
	}
	p.post, err = readScript(zr, m.PostInstall, "postinstall")
	if err != nil {
		return nil, err
	}
	p.preRemove, err = readScript(zr, m.PreRemove, "preremove")
	if err != nil {
		return nil, err
	}
	p.postRemove, err = readScript(zr, m.PostRemove, "postremove")
	if err != nil {
		return nil, err
	}
	var treePaths []string
	fileSet := map[string]bool{}
	for _, zf := range zr.File {
		if zf.Name == exeformat.ManifestName || scriptPaths[zf.Name] {
			continue
		}
		isDir := strings.HasSuffix(zf.Name, "/") || zf.FileInfo().IsDir()
		rel := strings.TrimSuffix(zf.Name, "/")
		clean, err := exeformat.CleanRelativePath(rel)
		if err != nil {
			return nil, fmt.Errorf("invalid payload path %q: %w", zf.Name, err)
		}
		if exeformat.IsReservedPath(clean) {
			return nil, fmt.Errorf("payload path %q is reserved for installer metadata", zf.Name)
		}
		if isDir {
			treePaths = append(treePaths, clean+"/")
			p.dirs = append(p.dirs, clean)
			continue
		}
		treePaths = append(treePaths, clean)
		fileSet[strings.ToLower(clean)] = true
		p.files = append(p.files, payloadFile{zf: zf, rel: clean})
	}
	if err := exeformat.ValidateTree(treePaths); err != nil {
		return nil, err
	}
	shortcutSeen := map[string]bool{}
	for _, sc := range m.Shortcuts {
		name, err := exeformat.ShortcutFileName(sc.Name)
		if err != nil {
			return nil, fmt.Errorf("installer manifest shortcut %q: %w", sc.Name, err)
		}
		target, err := exeformat.CleanRelativePath(sc.Target)
		if err != nil {
			return nil, fmt.Errorf("installer manifest shortcut %q target: %w", sc.Name, err)
		}
		if !fileSet[strings.ToLower(target)] {
			return nil, fmt.Errorf("installer manifest shortcut %q target %q is not in the payload", sc.Name, sc.Target)
		}
		dir, err := exeformat.NormalizeShortcutDirectory(sc.Directory)
		if err != nil {
			return nil, fmt.Errorf("installer manifest shortcut %q: %w", sc.Name, err)
		}
		key := strings.ToLower(dir + "/" + name)
		if shortcutSeen[key] {
			return nil, fmt.Errorf("installer manifest shortcut %q is duplicated", sc.Name)
		}
		shortcutSeen[key] = true
		p.shortcuts = append(p.shortcuts, exeformat.Shortcut{
			Name:        name,
			Target:      target,
			Directory:   dir,
			Arguments:   sc.Arguments,
			Description: sc.Description,
		})
	}
	return p, nil
}

func readScript(zr *zip.Reader, script *exeformat.Script, field string) ([]byte, error) {
	if script == nil {
		return nil, nil
	}
	clean, err := exeformat.CleanRelativePath(script.Path)
	if err != nil {
		return nil, fmt.Errorf("%s script path %q: %w", field, script.Path, err)
	}
	prefix := strings.ToLower(exeformat.ScriptsDir) + "/"
	if !strings.HasPrefix(strings.ToLower(clean), prefix) {
		return nil, fmt.Errorf("%s script path %q is outside the scripts directory", field, script.Path)
	}
	ext := strings.ToLower(script.Ext)
	switch ext {
	case ".ps1", ".bat", ".cmd":
	default:
		return nil, fmt.Errorf("%s script extension %q is not supported", field, script.Ext)
	}
	if !strings.EqualFold(path.Ext(script.Path), ext) {
		return nil, fmt.Errorf("%s script path %q does not match its extension", field, script.Path)
	}
	for _, zf := range zr.File {
		if zf.Name != script.Path {
			continue
		}
		rc, err := zf.Open()
		if err != nil {
			return nil, err
		}
		data, readErr := io.ReadAll(rc)
		closeErr := rc.Close()
		if readErr != nil {
			return nil, readErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		return data, nil
	}
	return nil, fmt.Errorf("%s script %q is missing from the payload", field, script.Path)
}

func resolveRoot(m *exeformat.Manifest, installDir string) (string, error) {
	var base string
	if m.PerUser {
		local := os.Getenv("LOCALAPPDATA")
		if local == "" || !filepath.IsAbs(local) {
			return "", errors.New("cannot resolve LOCALAPPDATA for a per-user install")
		}
		base = filepath.Join(filepath.Clean(local), "Programs")
	} else {
		programFiles := os.Getenv("ProgramFiles")
		if programFiles == "" || !filepath.IsAbs(programFiles) {
			return "", errors.New("cannot resolve ProgramFiles for a per-machine install")
		}
		base = filepath.Clean(programFiles)
	}
	root := filepath.Join(base, filepath.FromSlash(installDir))
	rel, err := filepath.Rel(base, root)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("install directory %q escapes %q", installDir, base)
	}
	if !filepath.IsAbs(root) {
		return "", fmt.Errorf("install directory %q is not absolute", root)
	}
	return root, nil
}

func loadState(root string, rootExists bool) (installState, bool, error) {
	if !rootExists {
		return installState{}, false, nil
	}
	statePath := filepath.Join(root, exeformat.StateName)
	data, err := os.ReadFile(statePath)
	if errors.Is(err, os.ErrNotExist) {
		return installState{}, false, nil
	}
	if err != nil {
		return installState{}, false, fmt.Errorf("reading install state: %w", err)
	}
	var st installState
	if err := json.Unmarshal(data, &st); err != nil {
		return installState{}, false, fmt.Errorf("reading install state: %w", err)
	}
	for _, rel := range append(append([]string{}, st.Files...), st.Dirs...) {
		if _, err := exeformat.CleanRelativePath(rel); err != nil {
			return installState{}, false, fmt.Errorf("install state path %q: %w", rel, err)
		}
	}
	for _, shortcut := range st.Shortcuts {
		if shortcut == "" || !filepath.IsAbs(shortcut) {
			return installState{}, false, fmt.Errorf("install state shortcut %q is not absolute", shortcut)
		}
	}
	return st, true, nil
}

func checkOwnership(root string, rootExists bool, oldState installState, p *preparedPayload, shortcutPlans []shortcutPlan) error {
	ownedFiles := make(map[string]bool, len(oldState.Files))
	for _, rel := range oldState.Files {
		ownedFiles[strings.ToLower(rel)] = true
	}
	ownedShortcuts := make(map[string]bool, len(oldState.Shortcuts))
	for _, abs := range oldState.Shortcuts {
		ownedShortcuts[strings.ToLower(abs)] = true
	}
	if rootExists {
		checkFile := func(rel string) error {
			abs := filepath.Join(root, filepath.FromSlash(rel))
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
			if ownedFiles[strings.ToLower(rel)] {
				return nil
			}
			return fmt.Errorf("install destination %q already exists and is not owned by this package", rel)
		}
		for _, f := range p.files {
			if err := checkFile(f.rel); err != nil {
				return err
			}
		}
		if err := checkFile(exeformat.UninstallerName); err != nil {
			return err
		}
	}
	for _, plan := range shortcutPlans {
		info, err := os.Lstat(plan.abs)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.IsDir() {
			return fmt.Errorf("shortcut destination %q is a directory", plan.abs)
		}
		if !ownedShortcuts[strings.ToLower(plan.abs)] {
			return fmt.Errorf("shortcut destination %q already exists and is not owned by this package", plan.abs)
		}
	}
	return nil
}

func checkDestinations(root string, rootExists bool, p *preparedPayload, oldState installState) error {
	if !rootExists {
		return nil
	}
	ownedFiles := map[string]bool{}
	for _, rel := range oldState.Files {
		ownedFiles[strings.ToLower(rel)] = true
	}
	ownedDirs := map[string]bool{}
	for _, dir := range oldState.Dirs {
		ownedDirs[strings.ToLower(dir)] = true
	}
	check := func(rel string, wantDir bool) error {
		parts := strings.Split(rel, "/")
		for i := 0; i < len(parts); i++ {
			prefix := strings.Join(parts[:i+1], "/")
			info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(prefix)))
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			self := i == len(parts)-1
			if self && !wantDir {
				if info.IsDir() {
					if ownedDirs[strings.ToLower(prefix)] {
						return nil
					}
					return fmt.Errorf("install destination %q is a directory", rel)
				}
				return nil
			}
			if !info.IsDir() {
				if ownedFiles[strings.ToLower(prefix)] {
					return nil
				}
				return fmt.Errorf("install destination %q conflicts with existing file %q", rel, prefix)
			}
		}
		return nil
	}
	for _, f := range p.files {
		if err := check(f.rel, false); err != nil {
			return err
		}
	}
	if err := check(exeformat.UninstallerName, false); err != nil {
		return err
	}
	for _, dir := range p.dirs {
		if err := check(dir, true); err != nil {
			return err
		}
	}
	return nil
}

func stageFiles(stageDir string, p *preparedPayload, onFile func(rel string), prog *progressUI) error {
	for _, f := range p.files {
		if err := checkCancel(prog); err != nil {
			return err
		}
		if onFile != nil {
			onFile(f.rel)
		}
		dst := filepath.Join(stageDir, filepath.FromSlash(f.rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		rc, err := f.zf.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			_ = rc.Close()
			return err
		}
		_, copyErr := io.Copy(out, cancelReader{r: rc, prog: prog})
		closeErr := out.Close()
		_ = rc.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	if err := checkCancel(prog); err != nil {
		return err
	}
	exePath, err := os.Executable()
	if err != nil {
		return err
	}
	if onFile != nil {
		onFile(exeformat.UninstallerName)
	}
	return copyFileContents(exePath, filepath.Join(stageDir, exeformat.UninstallerName), 0o700)
}

type shortcutPlan struct {
	spec         exeformat.Shortcut
	abs          string
	targetAbs    string
	workingDir   string
	iconLocation string
}

func resolveShortcutPlans(m *exeformat.Manifest, p *preparedPayload, root string) ([]shortcutPlan, map[string]shortcutPlan, error) {
	plans := make([]shortcutPlan, 0, len(p.shortcuts))
	byKey := make(map[string]shortcutPlan, len(p.shortcuts))
	for _, sc := range p.shortcuts {
		dir, err := resolveShortcutDirectory(m.PerUser, sc.Directory)
		if err != nil {
			return nil, nil, err
		}
		abs := filepath.Join(dir, sc.Name)
		key := strings.ToLower(abs)
		if _, dup := byKey[key]; dup {
			return nil, nil, fmt.Errorf("shortcut %q is duplicated", abs)
		}
		targetAbs := filepath.Join(root, filepath.FromSlash(sc.Target))
		iconLocation := ""
		if m.Icon {
			iconLocation = filepath.Join(root, exeformat.UninstallerName)
		}
		plan := shortcutPlan{
			spec:         sc,
			abs:          abs,
			targetAbs:    targetAbs,
			workingDir:   filepath.Dir(targetAbs),
			iconLocation: iconLocation,
		}
		plans = append(plans, plan)
		byKey[key] = plan
	}
	return plans, byKey, nil
}

type backupRecord struct {
	abs        string
	existed    bool
	backupPath string
	mode       os.FileMode
}

func install(m *exeformat.Manifest, p *preparedPayload, prog *progressUI) error {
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
	rootInfo, err := os.Stat(root)
	rootExists := err == nil
	if err == nil && !rootInfo.IsDir() {
		return fmt.Errorf("install path %q is not a directory", root)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	existing, err := registeredInstallLocations(m)
	if err != nil {
		return err
	}
	for _, inst := range existing {
		if inst.perUser != m.PerUser {
			return crossScopeRegistrationError(m, inst, root, false)
		}
		if inst.location != "" && !samePath(inst.location, root) {
			return fmt.Errorf("package %q is already installed in %q; uninstall it before installing to %q", m.Name, inst.location, root)
		}
	}
	oldState, oldStateExists, err := loadState(root, rootExists)
	if err != nil {
		return err
	}
	if oldStateExists && !strings.EqualFold(oldState.Name, m.Name) {
		return fmt.Errorf("install folder %q is owned by package %q, not %q", root, oldState.Name, m.Name)
	}
	if err := checkDestinations(root, rootExists, p, oldState); err != nil {
		return err
	}
	shortcutPlans, newShortcuts, err := resolveShortcutPlans(m, p, root)
	if err != nil {
		return err
	}
	if err := checkOwnership(root, rootExists, oldState, p, shortcutPlans); err != nil {
		return err
	}

	totalSteps := len(p.files)*2 + len(shortcutPlans) + 5
	if m.PreInstall != nil {
		totalSteps++
	}
	if m.PostInstall != nil {
		totalSteps++
	}
	doneSteps := 0
	step := func(label string) {
		doneSteps++
		prog.set(label, doneSteps, totalSteps)
	}
	prog.set("Preparing installation", 0, totalSteps)
	if err := checkCancel(prog); err != nil {
		return err
	}

	stageDir, err := os.MkdirTemp("", "nfpm-stage-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stageDir)
	if err := stageFiles(stageDir, p, func(rel string) {
		step("Extracting " + rel)
	}, prog); err != nil {
		if errors.Is(err, errCancelled) {
			return err
		}
		return fmt.Errorf("staging payload: %w", err)
	}
	if err := checkCancel(prog); err != nil {
		return err
	}

	if !rootExists {
		if err := os.MkdirAll(root, 0o755); err != nil {
			return err
		}
	}

	backupDir, err := os.MkdirTemp("", "nfpm-backup-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(backupDir)

	statePath := filepath.Join(root, exeformat.StateName)
	oldStateBackup := filepath.Join(backupDir, "state-backup.json")
	if oldStateExists {
		if err := copyFileContents(statePath, oldStateBackup, 0o600); err != nil {
			return fmt.Errorf("backing up install state: %w", err)
		}
	}

	newFiles := map[string]string{}
	newDirs := map[string]bool{}
	for _, f := range p.files {
		newFiles[strings.ToLower(f.rel)] = f.rel
		addParentDirs(newDirs, f.rel)
	}
	newFiles[strings.ToLower(exeformat.UninstallerName)] = exeformat.UninstallerName
	for _, dir := range p.dirs {
		newDirs[dir] = true
		addParentDirs(newDirs, dir)
	}
	ownedDirs := map[string]bool{}
	for _, dir := range oldState.Dirs {
		ownedDirs[strings.ToLower(dir)] = true
	}

	backups := map[string]backupRecord{}
	backupAbs := func(abs string) error {
		key := strings.ToLower(filepath.Clean(abs))
		if _, ok := backups[key]; ok {
			return nil
		}
		info, err := os.Lstat(abs)
		if errors.Is(err, os.ErrNotExist) {
			backups[key] = backupRecord{abs: abs, existed: false}
			return nil
		}
		if err != nil {
			return err
		}
		if info.IsDir() {
			return fmt.Errorf("install destination %q is a directory", abs)
		}
		dst := filepath.Join(backupDir, fmt.Sprintf("file-%d", len(backups)))
		if err := copyFileContents(abs, dst, info.Mode()); err != nil {
			return err
		}
		backups[key] = backupRecord{abs: abs, existed: true, backupPath: dst, mode: info.Mode()}
		return nil
	}
	// Snapshot package-owned files before hooks run so failures/cancellation
	// can restore anything a script modifies or deletes.
	for _, rel := range oldState.Files {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if info, err := os.Lstat(abs); err == nil && !info.IsDir() {
			if err := backupAbs(abs); err != nil {
				return err
			}
		}
	}
	for _, shortcut := range oldState.Shortcuts {
		if info, err := os.Lstat(shortcut); err == nil && !info.IsDir() {
			if err := backupAbs(shortcut); err != nil {
				return err
			}
		}
	}

	var regSnap registrySnapshot
	regTouched := false
	var removedDirs []string
	createdDirs := map[string]bool{}

	rollback := func(cause error) error {
		prog.set("Rolling back changes...", doneSteps, totalSteps)
		var rollbackErrs []error
		records := make([]backupRecord, 0, len(backups))
		for _, rec := range backups {
			records = append(records, rec)
		}
		sort.Slice(records, func(i, j int) bool {
			return strings.ToLower(records[i].abs) < strings.ToLower(records[j].abs)
		})
		// Remove installer-created files and empty directories before
		// restoring backups so a failed file/directory transition does not
		// block restoring the previous layout.
		for _, rec := range records {
			if rec.existed {
				continue
			}
			if err := os.Remove(rec.abs); err != nil && !errors.Is(err, os.ErrNotExist) {
				rollbackErrs = append(rollbackErrs, err)
			}
		}
		removeEmptyDirs(root, createdDirs)
		for _, rec := range records {
			if !rec.existed {
				continue
			}
			if info, err := os.Lstat(rec.abs); err == nil && info.IsDir() {
				if err := os.Remove(rec.abs); err != nil {
					rollbackErrs = append(rollbackErrs, err)
					continue
				}
			}
			if err := copyFileContents(rec.backupPath, rec.abs, rec.mode); err != nil {
				rollbackErrs = append(rollbackErrs, err)
			}
		}
		if regTouched {
			if err := restoreUninstallSnapshot(m, regSnap); err != nil {
				rollbackErrs = append(rollbackErrs, err)
			}
		}
		if oldStateExists {
			if err := copyFileContents(oldStateBackup, statePath, 0o600); err != nil {
				rollbackErrs = append(rollbackErrs, err)
			}
		} else if err := os.Remove(statePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			rollbackErrs = append(rollbackErrs, err)
		}
		restoreDirSet := map[string]bool{}
		for _, dir := range oldState.Dirs {
			restoreDirSet[filepath.Join(root, filepath.FromSlash(dir))] = true
		}
		for _, dir := range removedDirs {
			restoreDirSet[dir] = true
		}
		for dir := range restoreDirSet {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				rollbackErrs = append(rollbackErrs, err)
			}
		}
		if !rootExists {
			if err := os.Remove(root); err != nil && !errors.Is(err, os.ErrNotExist) {
				entries, readErr := os.ReadDir(root)
				if readErr != nil || len(entries) == 0 {
					rollbackErrs = append(rollbackErrs, err)
				}
			}
		}
		return rollbackError(cause, errors.Join(rollbackErrs...))
	}
	// Keep registry restoration in the same cross-scope critical section as
	// registry commits. Before regTouched is set there is no registry restore
	// to serialize, so early hook/cancellation failures can roll back directly.
	// If lock acquisition itself fails, still attempt the rollback and report
	// both errors rather than leaving installed files unrestored.
	rollbackLocked := func(cause error) error {
		if !regTouched {
			return rollback(cause)
		}
		lock, err := acquireCrossScopeLock(m)
		if err != nil {
			return errors.Join(fmt.Errorf("acquiring cross-scope registration lock for rollback: %w", err), rollback(cause))
		}
		defer lock.release()
		return rollback(cause)
	}

	if m.PreInstall != nil {
		step("Running pre-install script")
		if err := runScript(p.pre, m.PreInstall.Ext, root, prog); err != nil {
			if errors.Is(err, errCancelled) {
				return rollbackLocked(err)
			}
			return rollbackLocked(fmt.Errorf("preinstall script: %w", err))
		}
	}
	if err := checkCancel(prog); err != nil {
		return rollbackLocked(err)
	}

	applyChanges := func() error {
		for _, rel := range oldState.Files {
			if err := checkCancel(prog); err != nil {
				return err
			}
			if _, ok := newFiles[strings.ToLower(rel)]; ok {
				continue
			}
			abs := filepath.Join(root, filepath.FromSlash(rel))
			info, err := os.Lstat(abs)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if info.IsDir() {
				continue
			}
			if err := backupAbs(abs); err != nil {
				return err
			}
			if err := os.Remove(abs); err != nil {
				return err
			}
		}
		for _, shortcut := range oldState.Shortcuts {
			if err := checkCancel(prog); err != nil {
				return err
			}
			if _, ok := newShortcuts[strings.ToLower(shortcut)]; ok {
				continue
			}
			info, err := os.Lstat(shortcut)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if info.IsDir() {
				continue
			}
			if err := backupAbs(shortcut); err != nil {
				return err
			}
			if err := os.Remove(shortcut); err != nil {
				return err
			}
		}
		for _, f := range p.files {
			if err := checkCancel(prog); err != nil {
				return err
			}
			dst := filepath.Join(root, filepath.FromSlash(f.rel))
			if info, err := os.Lstat(dst); err == nil && info.IsDir() {
				if !ownedDirs[strings.ToLower(f.rel)] {
					return fmt.Errorf("install destination %q is a directory", f.rel)
				}
				if err := pruneOwnedDirs(root, f.rel, oldState.Dirs, &removedDirs); err != nil {
					return err
				}
				if err := os.Remove(dst); err != nil {
					return fmt.Errorf("replacing directory %q with file: %w", f.rel, err)
				}
				removedDirs = append(removedDirs, dst)
			} else if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		for _, f := range p.files {
			if err := checkCancel(prog); err != nil {
				return err
			}
			step("Installing " + f.rel)
			if dir := path.Dir(f.rel); dir != "." && dir != "/" && dir != "" {
				if err := ensureDir(root, dir, createdDirs); err != nil {
					return err
				}
			}
			dst := filepath.Join(root, filepath.FromSlash(f.rel))
			if err := backupAbs(dst); err != nil {
				return err
			}
			staged := filepath.Join(stageDir, filepath.FromSlash(f.rel))
			if err := installFile(staged, dst, prog); err != nil {
				return err
			}
		}
		if err := checkCancel(prog); err != nil {
			return err
		}
		step("Installing uninstaller")
		uninstallerDst := filepath.Join(root, exeformat.UninstallerName)
		if err := backupAbs(uninstallerDst); err != nil {
			return err
		}
		if err := installFile(filepath.Join(stageDir, exeformat.UninstallerName), uninstallerDst, prog); err != nil {
			return err
		}
		for _, dir := range p.dirs {
			if err := checkCancel(prog); err != nil {
				return err
			}
			if err := ensureDir(root, dir, createdDirs); err != nil {
				return err
			}
		}
		for _, plan := range shortcutPlans {
			if err := checkCancel(prog); err != nil {
				return err
			}
			step("Creating shortcut " + plan.spec.Name)
			if err := backupAbs(plan.abs); err != nil {
				return err
			}
			if err := createShortcut(plan.abs, plan.targetAbs, plan.workingDir, plan.spec.Arguments, plan.spec.Description, plan.iconLocation); err != nil {
				return err
			}
		}
		if err := checkCancel(prog); err != nil {
			return err
		}
		step("Registering uninstall entry")
		// The early check above happens before staging and hooks. Recheck the
		// opposite scope under the package-wide commit lock immediately before
		// writing, since HKCU and HKLM now have different registration locks.
		return withCrossScopeLock(m, func() error {
			if err := checkCrossScopeRegistration(m, root, false); err != nil {
				return err
			}
			snap, err := snapshotUninstall(m)
			if err != nil {
				return err
			}
			regSnap = snap
			regTouched = true
			return applyUninstallEntry(m, root, uninstallerDst)
		})
	}
	step("Updating installed files")
	if err := applyChanges(); err != nil {
		return rollbackLocked(err)
	}
	if m.PostInstall != nil {
		if err := checkCancel(prog); err != nil {
			return rollbackLocked(err)
		}
		step("Running post-install script")
		if err := runScript(p.post, m.PostInstall.Ext, root, prog); err != nil {
			if errors.Is(err, errCancelled) {
				return rollbackLocked(err)
			}
			return rollbackLocked(fmt.Errorf("postinstall script: %w", err))
		}
	}
	if err := checkCancel(prog); err != nil {
		return rollbackLocked(err)
	}
	step("Finalizing installation")

	stateFiles := make([]string, 0, len(p.files)+1)
	for _, f := range p.files {
		stateFiles = append(stateFiles, f.rel)
	}
	stateFiles = append(stateFiles, exeformat.UninstallerName)
	// Persist only directories this install created or that a previous
	// installation owned and still needs. Pre-existing unowned directories
	// must survive uninstall even after their package files are removed.
	stateDirSet := map[string]bool{}
	for dir := range createdDirs {
		stateDirSet[dir] = true
	}
	newDirsLower := make(map[string]bool, len(newDirs))
	for dir := range newDirs {
		newDirsLower[strings.ToLower(dir)] = true
	}
	for _, dir := range oldState.Dirs {
		if newDirsLower[strings.ToLower(dir)] {
			stateDirSet[dir] = true
		}
	}
	stateDirs := make([]string, 0, len(stateDirSet))
	for dir := range stateDirSet {
		stateDirs = append(stateDirs, dir)
	}
	stateShortcuts := make([]string, 0, len(shortcutPlans))
	for _, plan := range shortcutPlans {
		stateShortcuts = append(stateShortcuts, plan.abs)
	}
	sort.Strings(stateFiles)
	sort.Strings(stateDirs)
	sort.Strings(stateShortcuts)
	manifestHash, err := uninstallFingerprint(m, p)
	if err != nil {
		return rollbackLocked(err)
	}
	if err := writeState(statePath, installState{Name: m.Name, ManifestHash: manifestHash, Files: stateFiles, Dirs: stateDirs, Shortcuts: stateShortcuts}); err != nil {
		return rollbackLocked(fmt.Errorf("writing install state: %w", err))
	}

	obsoleteDirs := map[string]bool{}
	for _, dir := range oldState.Dirs {
		if !newDirsLower[strings.ToLower(dir)] {
			obsoleteDirs[dir] = true
		}
	}
	removeEmptyDirs(root, obsoleteDirs)
	return nil
}

func rollbackError(cause, rollbackErr error) error {
	if rollbackErr == nil {
		return cause
	}
	if errors.Is(cause, errCancelled) {
		return fmt.Errorf("installation cancelled, but rollback failed: %w", rollbackErr)
	}
	return fmt.Errorf("%w (rollback failed: %v)", cause, rollbackErr)
}

// ensureDir creates each missing component of rel under root and journals the
// directories it created so rollback removes only paths this install created.
func ensureDir(root, rel string, created map[string]bool) error {
	rel = strings.Trim(filepath.ToSlash(rel), "/")
	if rel == "" || rel == "." {
		return nil
	}
	current := ""
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." {
			continue
		}
		if current == "" {
			current = part
		} else {
			current += "/" + part
		}
		abs := filepath.Join(root, filepath.FromSlash(current))
		info, err := os.Lstat(abs)
		if err == nil {
			if !info.IsDir() {
				return fmt.Errorf("install destination %q is not a directory", current)
			}
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Mkdir(abs, 0o755); err != nil {
			return err
		}
		created[current] = true
	}
	return nil
}

func addParentDirs(dirs map[string]bool, rel string) {
	for parent := path.Dir(rel); parent != "." && parent != "/" && parent != ""; parent = path.Dir(parent) {
		dirs[parent] = true
	}
}

// pruneOwnedDirs removes obsolete owned subdirectories of targetRel,
// deepest-first, before a directory is replaced by a file. Removed paths are
// journaled so rollback can recreate the previous directory tree.
func pruneOwnedDirs(root, targetRel string, oldDirs []string, removedDirs *[]string) error {
	prefix := strings.ToLower(targetRel) + "/"
	var pending []string
	for _, dir := range oldDirs {
		if strings.HasPrefix(strings.ToLower(dir), prefix) {
			pending = append(pending, dir)
		}
	}
	sort.Slice(pending, func(i, j int) bool {
		di := strings.Count(pending[i], "/")
		dj := strings.Count(pending[j], "/")
		if di != dj {
			return di > dj
		}
		return pending[i] > pending[j]
	})
	for _, dir := range pending {
		abs := filepath.Join(root, filepath.FromSlash(dir))
		info, err := os.Lstat(abs)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			continue
		}
		if err := os.Remove(abs); err != nil {
			return fmt.Errorf("replacing directory %q with file: removing nested directory %q: %w", targetRel, dir, err)
		}
		*removedDirs = append(*removedDirs, abs)
	}
	return nil
}

func removeEmptyDirs(root string, dirs map[string]bool) {
	list := make([]string, 0, len(dirs))
	for dir := range dirs {
		list = append(list, dir)
	}
	sort.Slice(list, func(i, j int) bool {
		di := strings.Count(list[i], "/")
		dj := strings.Count(list[j], "/")
		if di != dj {
			return di > dj
		}
		return list[i] > list[j]
	})
	for _, dir := range list {
		abs := filepath.Join(root, filepath.FromSlash(dir))
		info, err := os.Lstat(abs)
		if err != nil || !info.IsDir() {
			continue
		}
		_ = os.Remove(abs)
	}
}

func writeTempAndReplace(dst, pattern string, write func(*os.File) error) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), pattern)
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := write(tmp); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		if removeErr := os.Remove(dst); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return err
		}
		if err := os.Rename(tmpName, dst); err != nil {
			return err
		}
	}
	return nil
}

func installFile(src, dst string, prog *progressUI) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	return writeTempAndReplace(dst, ".nfpm-*", func(tmp *os.File) error {
		_, err := io.Copy(tmp, cancelReader{r: in, prog: prog})
		return err
	})
}

func writeState(statePath string, st installState) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeTempAndReplace(statePath, ".nfpm-state-*", func(tmp *os.File) error {
		_, err := tmp.Write(data)
		return err
	})
}

func copyFileContents(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if info, err := os.Stat(dst); err == nil {
		if info.Mode().Perm()&0o200 == 0 {
			if err := os.Chmod(dst, info.Mode().Perm()|0o200); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if mode.Perm() != 0 {
		if err := os.Chmod(dst, mode.Perm()); err != nil {
			return err
		}
	}
	return nil
}

func runScript(script []byte, ext, root string, prog *progressUI) error {
	tmp, err := os.CreateTemp("", "nfpm-install-*"+ext)
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(script); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	var cmd *exec.Cmd
	switch strings.ToLower(ext) {
	case ".ps1":
		ps, err := powershellTool()
		if err != nil {
			return err
		}
		cmd = exec.Command(ps, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", name)
	case ".bat", ".cmd":
		cmdPath, err := system32Tool("cmd.exe")
		if err != nil {
			return err
		}
		cmd = exec.Command(cmdPath, "/d", "/C", name)
	default:
		return fmt.Errorf("unsupported script extension %q", ext)
	}
	cmd.Dir = root
	if st, err := os.Stat(root); err != nil || !st.IsDir() {
		cmd.Dir = os.TempDir()
	}
	cmd.Env = append(os.Environ(), "NFPM_INSTALL_DIR="+root)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	prog.focus()
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()
	select {
	case err := <-done:
		return err
	case <-prog.cancelSignal():
		killCommand(cmd)
		<-done
		return errCancelled
	}
}

func killCommand(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	taskkill, err := system32Tool("taskkill.exe")
	if err != nil {
		_ = cmd.Process.Kill()
		return
	}
	killer := exec.Command(taskkill, "/PID", strconv.Itoa(cmd.Process.Pid), "/T", "/F")
	killer.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow,
	}
	if err := killer.Run(); err != nil {
		_ = cmd.Process.Kill()
	}
}
