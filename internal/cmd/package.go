package cmd

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/goreleaser/nfpm/v2"
	"github.com/goreleaser/nfpm/v2/files"
	"github.com/spf13/cobra"
)

type packageCmd struct {
	cmd      *cobra.Command
	config   string
	target   string
	packager string
}

func newPackageCmd() *packageCmd {
	root := &packageCmd{}
	cmd := &cobra.Command{
		Use:               "package",
		Aliases:           []string{"pkg", "p"},
		Short:             "Creates a package based on the given config file and flags",
		SilenceUsage:      true,
		SilenceErrors:     true,
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(*cobra.Command, []string) error {
			return doPackage(root.config, root.target, root.packager)
		},
	}

	cmd.Flags().StringVarP(&root.config, "config", "f", "nfpm.yaml", "config file to be used")
	_ = cmd.MarkFlagFilename("config", "yaml", "yml")
	cmd.Flags().StringVarP(&root.target, "target", "t", "", "where to save the generated package (filename, folder or empty for current folder)")
	_ = cmd.MarkFlagFilename("target")

	pkgs := nfpm.Enumerate()

	cmd.Flags().StringVarP(&root.packager, "packager", "p", "",
		fmt.Sprintf("which packager implementation to use [%s]", strings.Join(pkgs, "|")))
	_ = cmd.RegisterFlagCompletionFunc("packager", cobra.FixedCompletions(
		pkgs,
		cobra.ShellCompDirectiveNoFileComp,
	))

	root.cmd = cmd
	return root
}

var errInsufficientParams = errors.New("a packager must be specified if target is a directory or blank")

// nolint: gochecknoglobals
var closeStagingFile = func(f *os.File) error { return f.Close() }

// nolint:funlen
func doPackage(configPath, target, packager string) error {
	targetIsADirectory := false
	stat, err := os.Stat(target)
	if err == nil && stat.IsDir() {
		targetIsADirectory = true
	}

	if packager == "" {
		ext := filepath.Ext(target)
		if targetIsADirectory || ext == "" {
			return errInsufficientParams
		}

		packager = ext[1:]
		fmt.Println("guessing packager from target file extension...")
	}

	config, err := nfpm.ParseFile(configPath)
	if err != nil {
		return err
	}

	info, err := config.Get(packager)
	if err != nil {
		return err
	}

	info = nfpm.WithDefaults(info)

	fmt.Printf("using %s packager...\n", packager)
	pkg, err := nfpm.Get(packager)
	if err != nil {
		return err
	}

	if target == "" {
		// if no target was specified create a package in
		// current directory with a conventional file name
		target = pkg.ConventionalFileName(info)
	} else if targetIsADirectory {
		// if a directory was specified as target, create
		// a package with conventional file name there
		target = path.Join(target, pkg.ConventionalFileName(info))
	}

	info.Target = target

	if packager == "exe" {
		// The alias preflight and staging behavior is specific to EXE. Other
		// packagers keep main's in-place overwrite semantics and their own
		// rules for which content sources they read.
		expanded, err := files.PrepareForPackager(
			info.Contents,
			info.Umask,
			packager,
			info.DisableGlobbing,
			info.MTime,
		)
		if err != nil {
			return err
		}
		if err := ensureTargetNotInput(target, expanded); err != nil {
			return err
		}
		if err := ensureTargetNotFiles(target, extraInputPaths(info, packager)); err != nil {
			return err
		}

		// Write EXE output to a temporary file outside the input set so globs
		// and tree walks performed by the packager cannot include the output
		// being produced.
		f, tmpName, err := createStagingFile(info, target)
		if err != nil {
			return err
		}
		cleanup := func() {
			_ = f.Close()
			_ = os.Remove(tmpName)
		}
		if err := pkg.Package(info, f); err != nil {
			cleanup()
			return err
		}
		if err := closeStagingFile(f); err != nil {
			_ = os.Remove(tmpName)
			return err
		}
		if err := commitOutput(tmpName, target); err != nil {
			_ = os.Remove(tmpName)
			return err
		}
		fmt.Printf("created package: %s\n", target)
		return nil
	}

	// Other packagers keep writing the target in place so existing hard links
	// and symlink referents stay attached to the output. O_WRONLY also allows
	// overwriting a write-only destination while preserving its mode.
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := pkg.Package(info, f); err != nil {
		os.Remove(target)
		return err
	}
	fmt.Printf("created package: %s\n", target)
	return closeStagingFile(f)
}

// resolveWriteTarget follows symlinks so writing an existing symlink target
// replaces its referent and keeps the link intact, matching os.Create. Path
// components are resolved in filesystem order (so e.g. "alias/../file" via a
// symlinked alias is not collapsed lexically before resolution).
func resolveWriteTarget(target string) (string, error) {
	const maxSymlinks = 40
	current := target
	for range maxSymlinks {
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			dir, base := splitRawPath(current)
			resolvedDir, err := filepath.EvalSymlinks(dir)
			if err != nil {
				return "", err
			}
			return filepath.Join(resolvedDir, base), nil
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			resolved, err := filepath.EvalSymlinks(current)
			if err != nil {
				return "", err
			}
			return resolved, nil
		}
		link, err := os.Readlink(current)
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(link) {
			current = link
			continue
		}
		dir, _ := splitRawPath(current)
		current = dir + string(filepath.Separator) + link
	}
	return "", fmt.Errorf("too many levels of symbolic links resolving %q", target)
}

// splitRawPath splits a path at its last separator without cleaning or
// collapsing any components.
func splitRawPath(name string) (string, string) {
	i := len(name) - 1
	for i >= 0 && !os.IsPathSeparator(name[i]) {
		i--
	}
	if i < 0 {
		return ".", name
	}
	if i == 0 {
		return name[:1], name[1:]
	}
	return name[:i], name[i+1:]
}

// commitOutput moves the finished temporary package onto the target. It first
// tries a same-filesystem rename and falls back to staging a temporary file in
// the target directory when the temporary output lives on another filesystem.
func commitOutput(tmpName, target string) error {
	return commitOutputWithChmod(tmpName, target, os.Chmod)
}

func commitOutputWithChmod(tmpName, target string, chmod func(string, os.FileMode) error) error {
	writeTarget, err := resolveWriteTarget(target)
	if err != nil {
		return err
	}
	// Preserve the mode of an existing destination, matching os.Create which
	// truncates in place without changing permissions.
	var preserveMode os.FileMode
	hasExistingMode := false
	if info, err := os.Stat(writeTarget); err == nil {
		if info.IsDir() {
			return fmt.Errorf("target %q is a directory", target)
		}
		preserveMode = info.Mode().Perm()
		hasExistingMode = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Apply the final mode before any publishing rename. The staging writer
	// has already been closed, so any delayed write error was reported before
	// this point.
	if hasExistingMode {
		if err := chmod(tmpName, preserveMode); err != nil {
			return err
		}
	}
	if err := os.Rename(tmpName, writeTarget); err == nil {
		return nil
	}
	stagedF, stagedName, err := createTempInDir(filepath.Dir(writeTarget), filepath.Base(writeTarget))
	if err != nil {
		return err
	}
	removeStaged := func() {
		_ = stagedF.Close()
		_ = os.Remove(stagedName)
	}
	// The staging file can be write-only because of umask or a preserved
	// target mode. Add owner-read only to this temporary source for the
	// fallback copy; the published copy keeps the requested mode.
	if info, err := os.Stat(tmpName); err == nil && info.Mode().Perm()&0o400 == 0 {
		if err := chmod(tmpName, info.Mode().Perm()|0o400); err != nil {
			removeStaged()
			return err
		}
	}
	in, err := os.Open(tmpName)
	if err != nil {
		removeStaged()
		return err
	}
	_, copyErr := io.Copy(stagedF, in)
	closeInErr := in.Close()
	closeOutErr := stagedF.Close()
	if copyErr != nil {
		_ = os.Remove(stagedName)
		return copyErr
	}
	if closeInErr != nil {
		_ = os.Remove(stagedName)
		return closeInErr
	}
	if closeOutErr != nil {
		_ = os.Remove(stagedName)
		return closeOutErr
	}
	if hasExistingMode {
		if err := chmod(stagedName, preserveMode); err != nil {
			_ = os.Remove(stagedName)
			return err
		}
	}
	if err := os.Rename(stagedName, writeTarget); err != nil {
		_ = os.Remove(stagedName)
		return err
	}
	_ = os.Remove(tmpName)
	return nil
}

func ensureTargetNotInput(target string, contents files.Contents) error {
	targetInfo, err := os.Stat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, c := range contents {
		if c == nil || c.Source == "" {
			continue
		}
		switch c.Type {
		case files.TypeRPMGhost, files.TypeSymlink, files.TypeDir, files.TypeImplicitDir:
			// These entries encode metadata or link text, not file bytes read
			// by the selected packager.
			continue
		}
		srcInfo, err := os.Stat(c.Source)
		if err != nil || srcInfo.IsDir() {
			continue
		}
		if os.SameFile(targetInfo, srcInfo) {
			return fmt.Errorf("target %q is also a package input (%s)", target, c.Source)
		}
	}
	return nil
}

func extraInputPaths(info *nfpm.Info, packager string) []string {
	if packager != "exe" {
		return nil
	}
	var paths []string
	for _, script := range []string{
		info.Scripts.PreInstall, info.Scripts.PostInstall,
		info.Scripts.PreRemove, info.Scripts.PostRemove,
	} {
		if script != "" {
			paths = append(paths, script)
		}
	}
	if info.EXE.Icon != "" {
		paths = append(paths, info.EXE.Icon)
	}
	return paths
}

func ensureTargetNotFiles(target string, paths []string) error {
	targetInfo, err := os.Stat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, path := range paths {
		srcInfo, err := os.Stat(path)
		if err != nil || srcInfo.IsDir() {
			continue
		}
		if os.SameFile(targetInfo, srcInfo) {
			return fmt.Errorf("target %q is also a package input (%s)", target, path)
		}
	}
	return nil
}

func createTempInDir(dir, base string) (*os.File, string, error) {
	for range 100 {
		var suffix [8]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return nil, "", err
		}
		name := filepath.Join(dir, "."+base+"."+hex.EncodeToString(suffix[:])+".tmp")
		f, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o666)
		if err == nil {
			return f, name, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, "", err
		}
	}
	return nil, "", fmt.Errorf("could not create a temporary output file in %q", dir)
}

// createStagingFile creates the temporary package output in a directory that
// is not inside any directory walked or globbed by the package contents.
func createStagingFile(info *nfpm.Info, target string) (*os.File, string, error) {
	roots := contentInputRoots(info)
	candidates := []string{os.TempDir(), filepath.Dir(target)}
	if cache, err := os.UserCacheDir(); err == nil {
		candidates = append(candidates, cache)
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, home)
	}
	seen := map[string]bool{}
	var lastErr error
	for _, candidate := range candidates {
		abs, err := canonicalExistingDir(candidate)
		if err != nil {
			lastErr = err
			continue
		}
		if seen[abs] {
			continue
		}
		seen[abs] = true
		unsafe := false
		for _, root := range roots {
			if pathWithin(abs, root) {
				unsafe = true
				break
			}
		}
		if unsafe {
			continue
		}
		f, name, err := createTempInDir(abs, "nfpm-package")
		if err != nil {
			lastErr = err
			continue
		}
		return f, name, nil
	}
	if lastErr != nil {
		return nil, "", fmt.Errorf("creating temporary output outside package inputs: %w", lastErr)
	}
	return nil, "", errors.New("could not find a temporary directory outside package inputs")
}

func contentInputRoots(info *nfpm.Info) []string {
	roots := make([]string, 0, len(info.Contents))
	addDir := func(dir string) {
		if dir == "" {
			return
		}
		abs, err := canonicalExistingDir(dir)
		if err == nil {
			roots = append(roots, abs)
		}
	}
	for _, c := range info.Contents {
		if c == nil || c.Source == "" {
			continue
		}
		switch c.Type {
		case files.TypeTree, files.TypeConfigTree, files.TypeConfigNoReplaceTree, files.TypeConfigMissingOKTree:
			addDir(c.Source)
		case files.TypeRPMGhost, files.TypeSymlink, files.TypeDir, files.TypeImplicitDir,
			files.TypeRPMDoc, files.TypeRPMLicence, files.TypeRPMLicense, files.TypeRPMReadme,
			files.TypeDebChangelog:
			continue
		}
		if !info.DisableGlobbing {
			globChars := "*?[{"
			if runtime.GOOS != "windows" {
				globChars += "\\"
			}
			if i := strings.IndexAny(c.Source, globChars); i >= 0 {
				prefix := c.Source[:i]
				dir := filepath.Dir(prefix)
				if dir == "" {
					dir = "."
				}
				addDir(dir)
				continue
			}
		}
		if st, err := os.Stat(c.Source); err == nil && st.IsDir() {
			addDir(c.Source)
		}
	}
	return roots
}

// canonicalExistingDir resolves an existing directory path through symlinks so
// containment checks compare physical filesystem locations.
func canonicalExistingDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%q is not a directory", dir)
	}
	return resolved, nil
}

func pathWithin(dir, root string) bool {
	dir = filepath.Clean(dir)
	root = filepath.Clean(root)
	if runtime.GOOS == "windows" {
		dir = strings.ToLower(dir)
		root = strings.ToLower(root)
	}
	rel, err := filepath.Rel(root, dir)
	if err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))) {
		return true
	}
	// On case-insensitive volumes the same directory can be spelled with
	// different casing, which survives symlink resolution. Compare filesystem
	// identity of each ancestor instead of relying on lexical containment.
	rootInfo, err := os.Stat(root)
	if err != nil {
		return false
	}
	for current := dir; ; {
		if info, err := os.Stat(current); err == nil && os.SameFile(rootInfo, info) {
			return true
		}
		next := filepath.Dir(current)
		if next == current {
			return false
		}
		current = next
	}
}
