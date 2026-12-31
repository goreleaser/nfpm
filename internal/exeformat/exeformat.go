// Package exeformat defines the contract between the nfpm exe packager and
// the Windows installer stub it embeds: the archive manifest, the footer that
// locates the archive appended to the stub executable, and the Windows path
// rules shared by the builder and the stub.
package exeformat

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
)

// FooterMagic marks the footer appended after the payload archive.
const FooterMagic = "NFPMEXE\x01"

// FooterSize is the size of the footer: 8 bytes of magic and a little-endian
// uint64 payload size.
const FooterSize = len(FooterMagic) + 8

// ManifestName is the name of the manifest entry in the payload archive.
const ManifestName = "nfpm-manifest.json"

// StateName is the file in the install folder that records the files owned by
// the installer, so updates and rollbacks only touch package-owned paths.
const StateName = ".nfpm-state.json"

// ScriptsDir is the archive directory reserved for bundled maintainer scripts.
const ScriptsDir = ".nfpm-scripts"

// IsReservedPath reports whether a clean relative path collides with installer
// metadata files or the reserved scripts directory, including descendants
// such as "uninstall.exe/child.txt".
func IsReservedPath(rel string) bool {
	lower := strings.ToLower(rel)
	for _, name := range []string{ManifestName, StateName, UninstallerName} {
		name = strings.ToLower(name)
		if lower == name || strings.HasPrefix(lower, name+"/") {
			return true
		}
	}
	scripts := strings.ToLower(ScriptsDir)
	return lower == scripts || strings.HasPrefix(lower, scripts+"/")
}

// UninstallerName is the copy of the installer kept inside the install folder
// and registered as the Windows uninstall command.
const UninstallerName = "uninstall.exe"

// ShortcutDirectory values accepted for shortcuts.
const (
	ShortcutStartMenu = "start_menu"
	ShortcutDesktop   = "desktop"
)

// Script describes a maintainer script stored in the payload archive.
type Script struct {
	// Path is the archive entry holding the script bytes.
	Path string `json:"path"`
	// Ext is the script file extension, including the dot (e.g. ".ps1").
	Ext string `json:"ext"`
}

// Shortcut describes a Windows shortcut created by the installer.
type Shortcut struct {
	// Name is the shortcut file name, including the .lnk extension.
	Name        string `json:"name"`
	Target      string `json:"target"`
	Directory   string `json:"directory,omitempty"`
	Arguments   string `json:"arguments,omitempty"`
	Description string `json:"description,omitempty"`
}

// Manifest describes how the stub installs the payload.
type Manifest struct {
	Name            string     `json:"name"`
	DisplayName     string     `json:"display_name,omitempty"`
	Publisher       string     `json:"publisher,omitempty"`
	Version         string     `json:"version"`
	Prerelease      string     `json:"prerelease,omitempty"`
	Release         string     `json:"release,omitempty"`
	VersionMetadata string     `json:"version_metadata,omitempty"`
	InstallDir      string     `json:"install_dir"`
	PerUser         bool       `json:"per_user"`
	Icon            bool       `json:"icon,omitempty"`
	PreInstall      *Script    `json:"preinstall,omitempty"`
	PostInstall     *Script    `json:"postinstall,omitempty"`
	PreRemove       *Script    `json:"preremove,omitempty"`
	PostRemove      *Script    `json:"postremove,omitempty"`
	ConfigPath      string     `json:"config_path,omitempty"`
	Shortcuts       []Shortcut `json:"shortcuts,omitempty"`
}

// ValidateConfigPath validates the optional configuration file or directory
// offered for removal during uninstall. It must be an absolute Windows path
// with a concrete subfolder, or start with %ENVVAR%\ followed by a concrete
// subfolder. The returned path uses backslash separators and no trailing
// separator.
func ValidateConfigPath(raw string) (string, error) {
	path := strings.TrimSpace(raw)
	if path == "" {
		return "", errors.New("configuration path is empty")
	}
	path = strings.ReplaceAll(path, "/", `\`)
	path = strings.TrimRight(path, `\`)
	if path == "" {
		return "", fmt.Errorf("configuration path %q is invalid", raw)
	}
	checkComponents := func(rest string) error {
		if rest == "" {
			return fmt.Errorf("configuration path %q must not be a drive or variable root", raw)
		}
		for _, part := range strings.Split(rest, `\`) {
			if strings.ContainsRune(part, '%') {
				return fmt.Errorf("configuration path %q contains an unexpected environment reference", raw)
			}
			if err := ValidateWindowsComponent(part); err != nil {
				return fmt.Errorf("configuration path %q: %w", raw, err)
			}
		}
		return nil
	}
	if strings.HasPrefix(path, "%") {
		end := strings.IndexByte(path[1:], '%')
		if end <= 0 {
			return "", fmt.Errorf("configuration path %q has an invalid environment reference", raw)
		}
		name := path[1 : 1+end]
		if err := validateEnvReference(name); err != nil {
			return "", fmt.Errorf("configuration path %q: %w", raw, err)
		}
		rest := path[1+end+1:]
		if rest == "" || !strings.HasPrefix(rest, `\`) {
			return "", fmt.Errorf("configuration path %q must include a subfolder after %%%s%%", raw, name)
		}
		if err := checkComponents(strings.TrimPrefix(rest, `\`)); err != nil {
			return "", err
		}
		return path, nil
	}
	if len(path) < 4 || !isASCIILetter(path[0]) || path[1] != ':' || path[2] != '\\' {
		return "", fmt.Errorf("configuration path %q must be an absolute Windows path or start with %%VAR%%", raw)
	}
	if err := checkComponents(path[3:]); err != nil {
		return "", err
	}
	return path, nil
}

func validateEnvReference(name string) error {
	if name == "" {
		return errors.New("environment reference is empty")
	}
	for _, r := range name {
		valid := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_' || r == '(' || r == ')'
		if !valid {
			return fmt.Errorf("invalid environment reference %%%s%%", name)
		}
	}
	return nil
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// ShortcutFileName validates a shortcut display name and returns the .lnk
// file name used on disk.
func ShortcutFileName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("shortcut name is empty")
	}
	if !strings.HasSuffix(strings.ToLower(name), ".lnk") {
		name += ".lnk"
	}
	if err := ValidateWindowsComponent(name); err != nil {
		return "", err
	}
	return name, nil
}

// NormalizeShortcutDirectory validates and normalizes the shortcut directory
// setting, defaulting to the Start Menu Programs folder.
func NormalizeShortcutDirectory(dir string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(dir)) {
	case "", ShortcutStartMenu:
		return ShortcutStartMenu, nil
	case ShortcutDesktop:
		return ShortcutDesktop, nil
	default:
		return "", fmt.Errorf("shortcut directory %q must be start_menu or desktop", dir)
	}
}

// LocatePayload finds the zip payload appended to an installer executable.
// Authenticode signing appends a certificate table after the installer bytes
// (with alignment padding), so the footer is located by scanning backwards
// from the start of the certificate table rather than assuming physical EOF.
func LocatePayload(r io.ReaderAt, fileSize int64) (offset, length int64, err error) {
	if fileSize < int64(FooterSize) {
		return 0, 0, errors.New("missing installer payload")
	}
	limit := fileSize
	if certOffset, ok := authenticodeTableOffset(r, fileSize); ok {
		limit = certOffset
	}
	const maxScan = 1 << 20
	start := limit - maxScan
	if start < 0 {
		start = 0
	}
	buf := make([]byte, limit-start)
	if _, err := r.ReadAt(buf, start); err != nil && !errors.Is(err, io.EOF) {
		return 0, 0, fmt.Errorf("reading installer payload: %w", err)
	}
	magic := []byte(FooterMagic)
	for i := len(buf) - FooterSize; i >= 0; i-- {
		if !bytes.Equal(buf[i:i+len(magic)], magic) {
			continue
		}
		footerPos := start + int64(i)
		payloadSize := int64(binary.LittleEndian.Uint64(buf[i+len(magic):]))
		if payloadSize <= 0 || payloadSize > footerPos {
			continue
		}
		payloadOffset := footerPos - payloadSize
		var zipHeader [4]byte
		if payloadOffset+4 > fileSize {
			continue
		}
		if _, err := r.ReadAt(zipHeader[:], payloadOffset); err != nil {
			continue
		}
		if string(zipHeader[:]) != "PK\x03\x04" {
			continue
		}
		return payloadOffset, payloadSize, nil
	}
	return 0, 0, errors.New("missing installer payload")
}

// authenticodeTableOffset returns the file offset of the PE certificate table
// (the security data directory entry), if the image has one.
func authenticodeTableOffset(r io.ReaderAt, fileSize int64) (int64, bool) {
	if fileSize < 0x40 {
		return 0, false
	}
	var dos [0x40]byte
	if _, err := r.ReadAt(dos[:], 0); err != nil {
		return 0, false
	}
	if dos[0] != 'M' || dos[1] != 'Z' {
		return 0, false
	}
	peOffset := int64(binary.LittleEndian.Uint32(dos[0x3c:]))
	if peOffset < 0 || peOffset+24 > fileSize {
		return 0, false
	}
	var coff [24]byte
	if _, err := r.ReadAt(coff[:], peOffset); err != nil {
		return 0, false
	}
	if string(coff[:4]) != "PE\x00\x00" {
		return 0, false
	}
	optSize := int64(binary.LittleEndian.Uint16(coff[20:]))
	optOffset := peOffset + 24
	if optSize < 112 || optOffset+optSize > fileSize {
		return 0, false
	}
	// We only need up to the first 5 data directories.
	readSize := optSize
	if readSize > 160 {
		readSize = 160
	}
	opt := make([]byte, readSize)
	if _, err := r.ReadAt(opt, optOffset); err != nil {
		return 0, false
	}
	if len(opt) < 112 {
		return 0, false
	}
	var numberOfRvaAndSizesOff, dataDirOff int
	switch binary.LittleEndian.Uint16(opt) {
	case 0x10b: // PE32
		numberOfRvaAndSizesOff = 92
		dataDirOff = 96
	case 0x20b: // PE32+
		numberOfRvaAndSizesOff = 108
		dataDirOff = 112
	default:
		return 0, false
	}
	if len(opt) < dataDirOff+5*8 {
		return 0, false
	}
	if binary.LittleEndian.Uint32(opt[numberOfRvaAndSizesOff:]) < 5 {
		return 0, false
	}
	entry := opt[dataDirOff+4*8 : dataDirOff+5*8]
	va := int64(binary.LittleEndian.Uint32(entry))
	size := binary.LittleEndian.Uint32(entry[4:])
	if va <= 0 || size == 0 || va >= fileSize || va < int64(FooterSize) {
		return 0, false
	}
	return va, true
}

// reservedDeviceNames are the DOS device names Windows reserves regardless of
// extension or case.
// nolint: gochecknoglobals
var reservedDeviceNames = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true,
	"COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"COM¹": true, "COM²": true, "COM³": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true,
	"LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
	"LPT¹": true, "LPT²": true, "LPT³": true,
	"CONIN$": true, "CONOUT$": true,
}

// ValidateWindowsComponent checks one path component against Windows naming
// rules, so installers built on Unix behave the same on Windows.
func ValidateWindowsComponent(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("component %q is empty or relative", name)
	}
	if strings.HasSuffix(name, " ") || strings.HasSuffix(name, ".") {
		return fmt.Errorf("component %q ends with a space or dot", name)
	}
	for _, r := range name {
		if r < 0x20 {
			return fmt.Errorf("component %q contains a control character", name)
		}
		if strings.ContainsRune(`<>:"/\|?*`, r) {
			return fmt.Errorf("component %q contains a character Windows forbids", name)
		}
	}
	base := name
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	base = strings.TrimRight(base, " .")
	if reservedDeviceNames[strings.ToUpper(base)] {
		return fmt.Errorf("component %q is a reserved Windows device name", name)
	}
	return nil
}

// CleanRelativePath validates a slash-separated relative path and returns it
// unchanged when every component is valid.
func CleanRelativePath(rel string) (string, error) {
	if rel == "" {
		return "", errors.New("path is empty")
	}
	if strings.HasPrefix(rel, "/") || strings.HasSuffix(rel, "/") {
		return "", fmt.Errorf("path %q must not start or end with a slash", rel)
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		if err := ValidateWindowsComponent(part); err != nil {
			return "", err
		}
	}
	return strings.Join(parts, "/"), nil
}

// CleanInstallDir validates the manifest's install folder name. Backslashes
// are accepted as separators; relative markers and empty names are rejected
// after normalization.
func CleanInstallDir(dir string) (string, error) {
	dir = strings.TrimSpace(strings.ReplaceAll(dir, `\`, "/"))
	if dir == "" {
		return "", errors.New("install directory is empty")
	}
	if strings.HasPrefix(dir, "/") {
		return "", fmt.Errorf("install directory %q must be relative", dir)
	}
	for strings.HasSuffix(dir, "/") {
		dir = strings.TrimSuffix(dir, "/")
	}
	if dir == "" || dir == "." {
		return "", fmt.Errorf("install directory %q must name a folder", dir)
	}
	return CleanRelativePath(dir)
}

type treeNode struct {
	raw   string
	isDir bool
}

// ValidateTree validates all relative paths and rejects case-insensitive
// duplicates and file/directory collisions anywhere in the tree. Directory
// entries are identified by a trailing slash.
func ValidateTree(paths []string) error {
	nodes := make(map[string]treeNode, len(paths))
	for _, raw := range paths {
		isDir := strings.HasSuffix(raw, "/")
		rel := strings.TrimSuffix(raw, "/")
		clean, err := CleanRelativePath(rel)
		if err != nil {
			return fmt.Errorf("invalid Windows path %q: %w", raw, err)
		}
		key := strings.ToLower(clean)
		if prev, ok := nodes[key]; ok {
			return fmt.Errorf("paths %q and %q resolve to the same Windows path", prev.raw, raw)
		}
		nodes[key] = treeNode{raw: raw, isDir: isDir}
	}
	for key, node := range nodes {
		parts := strings.Split(key, "/")
		for i := 1; i < len(parts); i++ {
			parent := strings.Join(parts[:i], "/")
			if p, ok := nodes[parent]; ok && !p.isDir {
				return fmt.Errorf("path %q is a file but also a directory for %q", p.raw, node.raw)
			}
		}
	}
	return nil
}
