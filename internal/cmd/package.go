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

	// Expand a copy of the inputs only to detect target/input aliases before
	// packaging. The packager receives the original contents so it can apply
	// its own format-specific preparation exactly once.
	preflightPackager := packager
	if packager == "srpm" {
		preflightPackager = "rpm"
	}
	expanded, err := files.PrepareForPackager(
		info.Contents,
		info.Umask,
		preflightPackager,
		info.DisableGlobbing,
		info.MTime,
	)
	if err != nil {
		return err
	}
	if err := ensureTargetNotInput(target, expanded); err != nil {
		return err
	}

	// Write to a temporary file outside the input set so globs performed by
	// the packager cannot include the output being produced.
	f, err := os.CreateTemp("", "nfpm-package-*")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmpName)
	}
	if err := pkg.Package(info, f); err != nil {
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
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

// resolveWriteTarget follows symlinks so writing an existing symlink target
// replaces its referent and keeps the link intact, matching os.Create.
func resolveWriteTarget(target string) string {
	resolved := target
	for range 40 {
		info, err := os.Lstat(resolved)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			return resolved
		}
		link, err := os.Readlink(resolved)
		if err != nil {
			return resolved
		}
		if !filepath.IsAbs(link) {
			link = filepath.Join(filepath.Dir(resolved), link)
		}
		resolved = filepath.Clean(link)
	}
	return resolved
}

// commitOutput moves the finished temporary package onto the target. It first
// tries a same-filesystem rename and falls back to staging a temporary file in
// the target directory when the temporary output lives on another filesystem.
func commitOutput(tmpName, target string) error {
	writeTarget := resolveWriteTarget(target)
	if err := os.Rename(tmpName, writeTarget); err == nil {
		return nil
	}
	stagedF, stagedName, err := createTempTarget(writeTarget)
	if err != nil {
		return err
	}
	removeStaged := func() {
		_ = stagedF.Close()
		_ = os.Remove(stagedName)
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

func createTempTarget(target string) (*os.File, string, error) {
	dir := filepath.Dir(target)
	base := filepath.Base(target)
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
	return nil, "", fmt.Errorf("could not create a temporary output file for %q", target)
}
