// Package exe implements nfpm.Packager providing Windows self-extracting
// installers (.exe). The installer is a small prebuilt Go stub with a zip
// payload appended; it installs the declared contents under the configured
// folder in Program Files (or the user's local Programs folder).
package exe

import (
	"archive/zip"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/goreleaser/nfpm/v2"
	"github.com/goreleaser/nfpm/v2/files"
	"github.com/goreleaser/nfpm/v2/internal/exeformat"
	"github.com/goreleaser/nfpm/v2/internal/maintainer"
	"github.com/goreleaser/nfpm/v2/internal/modtime"
	"github.com/goreleaser/nfpm/v2/internal/powershell"
)

const (
	packagerName = "exe"
	extension    = ".exe"
)

// nolint: gochecknoinits
func init() {
	nfpm.RegisterPackager(packagerName, Default)
}

// Default exe packager.
// nolint: gochecknoglobals
var Default = &EXE{}

// EXE is a Windows self-extracting installer (.exe) packager implementation.
type EXE struct{}

// ConventionalFileName returns the conventional file name for an installer:
// name_version_arch.exe.
func (*EXE) ConventionalFileName(info *nfpm.Info) string {
	arch, err := resolveArch(info)
	if err != nil {
		arch = info.Arch
	}
	return fmt.Sprintf("%s_%s_%s.exe", info.Name, packageVersion(info), arch)
}

// ConventionalExtension returns the file extension for Windows installers.
func (*EXE) ConventionalExtension() string {
	return extension
}

// packageVersion builds the full release identity. Pre-release, metadata, and
// release use distinct markers so e.g. prerelease "1" and release "1" cannot
// produce the same manifest version or file name.
func packageVersion(info *nfpm.Info) string {
	version := info.Version
	if info.Prerelease != "" {
		version += "-" + info.Prerelease
	}
	if info.VersionMetadata != "" {
		version += "+m." + info.VersionMetadata
	}
	if info.Release != "" {
		version += "+r." + info.Release
	}
	return version
}

func resolveArch(info *nfpm.Info) (string, error) {
	arch := info.EXE.Arch
	if arch == "" {
		arch = info.Arch
	}
	switch strings.ToLower(arch) {
	case "amd64", "x86_64", "x64":
		return "amd64", nil
	case "arm64", "aarch64":
		return "arm64", nil
	default:
		return "", fmt.Errorf("package arch %q: exe supports amd64 and arm64", arch)
	}
}

func validateInstallDir(dir string) (string, error) {
	clean, err := exeformat.CleanInstallDir(dir)
	if err != nil {
		return "", fmt.Errorf("package exe.install_dir %q: %w", dir, err)
	}
	return clean, nil
}

func warnUnsupported(info *nfpm.Info) {
	if len(info.Depends) > 0 || len(info.Recommends) > 0 || len(info.Suggests) > 0 ||
		len(info.Conflicts) > 0 || len(info.Replaces) > 0 || len(info.Provides) > 0 {
		log.Printf("warning: exe installers do not record package relationships; depends, recommends, suggests, conflicts, replaces, and provides are ignored")
	}
}

type entry struct {
	rel     string
	content *files.Content
}

type scriptPayload struct {
	script *exeformat.Script
	data   []byte
}

func loadScript(field, srcPath string) (*scriptPayload, error) {
	if srcPath == "" {
		return nil, nil
	}
	ext := strings.ToLower(filepath.Ext(srcPath))
	switch ext {
	case ".ps1", ".bat", ".cmd":
	default:
		return nil, fmt.Errorf("package scripts.%s %q: exe scripts must be .ps1, .bat, or .cmd", field, srcPath)
	}
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return nil, fmt.Errorf("package scripts.%s: %w", field, err)
	}
	if ext == ".ps1" {
		data, err = powershell.NormalizeScript(data)
		if err != nil {
			return nil, fmt.Errorf("package scripts.%s %q: %w", field, srcPath, err)
		}
	}
	return &scriptPayload{
		script: &exeformat.Script{
			Path: exeformat.ScriptsDir + "/" + field + ext,
			Ext:  ext,
		},
		data: data,
	}, nil
}

// collectEntries validates contents and builds the zip entry list.
func collectEntries(info *nfpm.Info) ([]entry, error) {
	entries := make([]entry, 0, len(info.Contents))
	var treePaths []string
	warnedConfig := false
	for _, content := range info.Contents {
		switch content.Type {
		case files.TypeImplicitDir:
			continue
		case files.TypeSymlink:
			return nil, fmt.Errorf("package contents %q: exe does not support symlinks", content.Destination)
		case files.TypeConfig, files.TypeConfigNoReplace, files.TypeConfigMissingOK:
			if !warnedConfig {
				log.Printf("warning: exe has no configuration file handling; config files are installed as regular files and replaced on reinstall")
				warnedConfig = true
			}
		}
		dest := strings.TrimPrefix(content.Destination, "/")
		isDir := content.Type == files.TypeDir || strings.HasSuffix(content.Destination, "/")
		dest = strings.TrimSuffix(dest, "/")
		if isDir {
			if dest == "" || dest == "." {
				continue
			}
		}
		if dest == "" {
			return nil, fmt.Errorf("package contents destination %q must be a relative path inside the install folder", content.Destination)
		}
		clean, err := exeformat.CleanRelativePath(dest)
		if err != nil {
			return nil, fmt.Errorf("package contents destination %q must be a relative path inside the install folder: %w", content.Destination, err)
		}
		lower := strings.ToLower(clean)
		scriptsPrefix := strings.ToLower(exeformat.ScriptsDir)
		if lower == strings.ToLower(exeformat.ManifestName) ||
			lower == strings.ToLower(exeformat.StateName) ||
			lower == strings.ToLower(exeformat.UninstallerName) ||
			lower == scriptsPrefix || strings.HasPrefix(lower, scriptsPrefix+"/") {
			return nil, fmt.Errorf("package contents destination %q uses a path reserved for installer metadata", content.Destination)
		}
		if !isDir && content.Source == "" {
			continue
		}
		if isDir {
			treePaths = append(treePaths, clean+"/")
			entries = append(entries, entry{rel: clean + "/", content: content})
			continue
		}
		treePaths = append(treePaths, clean)
		entries = append(entries, entry{rel: clean, content: content})
	}
	if err := exeformat.ValidateTree(treePaths); err != nil {
		return nil, fmt.Errorf("package contents: %w", err)
	}
	return entries, nil
}

func buildShortcuts(info *nfpm.Info, entries []entry) ([]exeformat.Shortcut, error) {
	installed := map[string]bool{}
	for _, e := range entries {
		if strings.HasSuffix(e.rel, "/") {
			continue
		}
		installed[strings.ToLower(e.rel)] = true
	}
	shortcuts := make([]exeformat.Shortcut, 0, len(info.EXE.Shortcuts))
	seen := map[string]bool{}
	for _, sc := range info.EXE.Shortcuts {
		name, err := exeformat.ShortcutFileName(sc.Name)
		if err != nil {
			return nil, fmt.Errorf("package exe.shortcuts: %w", err)
		}
		target := strings.TrimPrefix(strings.TrimSpace(sc.Target), "/")
		cleanTarget, err := exeformat.CleanRelativePath(target)
		if err != nil {
			return nil, fmt.Errorf("package exe.shortcuts %q target %q: %w", sc.Name, sc.Target, err)
		}
		if !installed[strings.ToLower(cleanTarget)] {
			return nil, fmt.Errorf("package exe.shortcuts %q target %q does not match any installed file", sc.Name, sc.Target)
		}
		dir, err := exeformat.NormalizeShortcutDirectory(sc.Directory)
		if err != nil {
			return nil, fmt.Errorf("package exe.shortcuts %q: %w", sc.Name, err)
		}
		key := strings.ToLower(dir + "/" + name)
		if seen[key] {
			return nil, fmt.Errorf("package exe.shortcuts %q duplicates another shortcut in %s", sc.Name, dir)
		}
		seen[key] = true
		shortcuts = append(shortcuts, exeformat.Shortcut{
			Name:        name,
			Target:      cleanTarget,
			Directory:   dir,
			Arguments:   sc.Arguments,
			Description: sc.Description,
		})
	}
	return shortcuts, nil
}

// Package writes a new Windows self-extracting installer to the given writer
// using the given info.
func (*EXE) Package(info *nfpm.Info, w io.Writer) error {
	prepared := *info
	info = &prepared

	arch, err := resolveArch(info)
	if err != nil {
		return err
	}
	installDir := info.EXE.InstallDir
	if installDir == "" {
		installDir = info.Name
	}
	installDir, err = validateInstallDir(installDir)
	if err != nil {
		return err
	}
	if err := nfpm.PrepareForPackager(info, packagerName); err != nil {
		return err
	}
	warnUnsupported(info)

	entries, err := collectEntries(info)
	if err != nil {
		return err
	}
	shortcuts, err := buildShortcuts(info, entries)
	if err != nil {
		return err
	}
	pre, err := loadScript("preinstall", info.Scripts.PreInstall)
	if err != nil {
		return err
	}
	post, err := loadScript("postinstall", info.Scripts.PostInstall)
	if err != nil {
		return err
	}
	preRemove, err := loadScript("preremove", info.Scripts.PreRemove)
	if err != nil {
		return err
	}
	postRemove, err := loadScript("postremove", info.Scripts.PostRemove)
	if err != nil {
		return err
	}
	configPath := ""
	if strings.TrimSpace(info.EXE.ConfigPath) != "" {
		configPath, err = exeformat.ValidateConfigPath(info.EXE.ConfigPath)
		if err != nil {
			return fmt.Errorf("package exe.config_path %q: %w", info.EXE.ConfigPath, err)
		}
	}

	stub, err := buildStub(arch)
	if err != nil {
		return err
	}
	hasIcon := info.EXE.Icon != ""
	if hasIcon {
		iconData, err := os.ReadFile(info.EXE.Icon)
		if err != nil {
			return fmt.Errorf("package exe.icon: %w", err)
		}
		stub, err = injectIcon(stub, iconData)
		if err != nil {
			return fmt.Errorf("package exe.icon %q: %w", info.EXE.Icon, err)
		}
	}

	displayName := info.EXE.DisplayName
	if displayName == "" {
		displayName = info.Name
	}
	publisher := info.EXE.Publisher
	if publisher == "" {
		publisher = maintainer.VendorOrMaintainer(info.Vendor, info.Maintainer)
	}
	manifest := exeformat.Manifest{
		Name:            info.Name,
		DisplayName:     displayName,
		Publisher:       publisher,
		Version:         packageVersion(info),
		Prerelease:      info.Prerelease,
		Release:         info.Release,
		VersionMetadata: info.VersionMetadata,
		InstallDir:      installDir,
		PerUser:         info.EXE.PerUser,
		Icon:            hasIcon,
		ConfigPath:      configPath,
		Shortcuts:       shortcuts,
	}
	if pre != nil {
		manifest.PreInstall = pre.script
	}
	if post != nil {
		manifest.PostInstall = post.script
	}
	if preRemove != nil {
		manifest.PreRemove = preRemove.script
	}
	if postRemove != nil {
		manifest.PostRemove = postRemove.script
	}
	mtime := modtime.Get(info.MTime)

	if _, err := w.Write(stub); err != nil {
		return err
	}
	cw := &countingWriter{w: w}
	zw := zip.NewWriter(cw)
	if err := writeArchive(zw, entries, pre, post, preRemove, postRemove, manifest, mtime); err != nil {
		_ = zw.Close()
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}

	footer := make([]byte, exeformat.FooterSize)
	copy(footer, exeformat.FooterMagic)
	binary.LittleEndian.PutUint64(footer[len(exeformat.FooterMagic):], uint64(cw.n))
	_, err = w.Write(footer)
	return err
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

func writeArchive(
	zw *zip.Writer,
	entries []entry,
	pre, post, preRemove, postRemove *scriptPayload,
	manifest exeformat.Manifest,
	mtime time.Time,
) error {
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	if err := writeZipBytes(zw, exeformat.ManifestName, manifestBytes, mtime, 0o644); err != nil {
		return err
	}
	for _, script := range []*scriptPayload{pre, post, preRemove, postRemove} {
		if script == nil {
			continue
		}
		if err := writeZipBytes(zw, script.script.Path, script.data, mtime, 0o755); err != nil {
			return err
		}
	}
	for _, e := range entries {
		if e.content.Type == files.TypeDir {
			hdr := &zip.FileHeader{
				Name:     e.rel,
				Method:   zip.Store,
				Modified: mtime,
			}
			hdr.SetMode(os.ModeDir | 0o755)
			if _, err := zw.CreateHeader(hdr); err != nil {
				return err
			}
			continue
		}
		if err := writeZipFile(zw, e, mtime); err != nil {
			return err
		}
	}
	return nil
}

func writeZipBytes(zw *zip.Writer, name string, data []byte, mtime time.Time, mode os.FileMode) error {
	hdr := &zip.FileHeader{
		Name:     name,
		Method:   zip.Deflate,
		Modified: mtime,
	}
	hdr.SetMode(mode)
	out, err := zw.CreateHeader(hdr)
	if err != nil {
		return err
	}
	_, err = out.Write(data)
	return err
}

func writeZipFile(zw *zip.Writer, e entry, mtime time.Time) error {
	mode := os.FileMode(0o644)
	if e.content.FileInfo != nil && e.content.FileInfo.Mode != 0 {
		mode = e.content.FileInfo.Mode
	}
	hdr := &zip.FileHeader{
		Name:     e.rel,
		Method:   zip.Deflate,
		Modified: mtime,
	}
	hdr.SetMode(mode)
	out, err := zw.CreateHeader(hdr)
	if err != nil {
		return err
	}
	src, err := os.Open(e.content.Source)
	if err != nil {
		return fmt.Errorf("reading file %s: %w", e.content.Source, err)
	}
	defer src.Close()
	_, err = io.Copy(out, src)
	return err
}
