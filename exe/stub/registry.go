//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"github.com/goreleaser/nfpm/v2/internal/exeformat"
)

const (
	hkeyCurrentUser  = 0x80000001
	hkeyLocalMachine = 0x80000002

	keyQueryValue = 0x0001
	keySetValue   = 0x0002
	keyWow6464    = 0x0100
	regSZ         = 1
	regDWORD      = 4
	errorNotFound = 2
	regCreatedNew = 1
	uninstallPath = `Software\Microsoft\Windows\CurrentVersion\Uninstall\`
)

// nolint: gochecknoglobals
var (
	advapi32DLL          = syscall.NewLazyDLL("advapi32.dll")
	procRegCreateKeyExW  = advapi32DLL.NewProc("RegCreateKeyExW")
	procRegOpenKeyExW    = advapi32DLL.NewProc("RegOpenKeyExW")
	procRegSetValueExW   = advapi32DLL.NewProc("RegSetValueExW")
	procRegQueryValueExW = advapi32DLL.NewProc("RegQueryValueExW")
	procRegDeleteValueW  = advapi32DLL.NewProc("RegDeleteValueW")
	procRegDeleteKeyW    = advapi32DLL.NewProc("RegDeleteKeyW")
	procRegCloseKey      = advapi32DLL.NewProc("RegCloseKey")
)

// nolint: gochecknoglobals
var uninstallValueNames = []string{
	"DisplayName",
	"DisplayVersion",
	"Publisher",
	"InstallLocation",
	"DisplayIcon",
	"UninstallString",
	"QuietUninstallString",
	"NoModify",
	"NoRepair",
}

type registryValue struct {
	existed bool
	typ     uint32
	data    []byte
}

type registrySnapshot struct {
	keyExisted bool
	values     map[string]registryValue
}

func uninstallKeyRoot(perUser bool) uintptr {
	if perUser {
		return hkeyCurrentUser
	}
	return hkeyLocalMachine
}

func uninstallSubkey(name string) string {
	name = strings.TrimSpace(name)
	name = strings.Map(func(r rune) rune {
		if r == '\\' || r == '/' {
			return '_'
		}
		return r
	}, name)
	if name == "" {
		name = "nfpm"
	}
	return uninstallPath + name
}

func regError(op string, code uintptr) error {
	if code == 0 {
		return nil
	}
	return fmt.Errorf("%s: %w", op, syscall.Errno(code))
}

func snapshotUninstall(manifest *exeformat.Manifest) (registrySnapshot, error) {
	return snapshotUninstallForKey(manifest.PerUser, manifest.Name)
}

func snapshotUninstallForKey(perUser bool, name string) (registrySnapshot, error) {
	snap := registrySnapshot{values: map[string]registryValue{}}
	root := uninstallKeyRoot(perUser)
	subkey, err := syscall.UTF16PtrFromString(uninstallSubkey(name))
	if err != nil {
		return snap, err
	}
	var hkey uintptr
	r, _, _ := procRegOpenKeyExW.Call(root, uintptr(unsafe.Pointer(subkey)), 0, keyQueryValue|keyWow6464, uintptr(unsafe.Pointer(&hkey)))
	if r == errorNotFound {
		return snap, nil
	}
	if r != 0 {
		return snap, regError("opening uninstall registry key", r)
	}
	snap.keyExisted = true
	defer procRegCloseKey.Call(hkey)
	for _, name := range uninstallValueNames {
		val, err := queryRegistryValue(hkey, name)
		if err != nil {
			return snap, err
		}
		snap.values[name] = val
	}
	return snap, nil
}

func queryRegistryValue(hkey uintptr, name string) (registryValue, error) {
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return registryValue{}, err
	}
	var typ uint32
	var size uint32
	r, _, _ := procRegQueryValueExW.Call(
		hkey, uintptr(unsafe.Pointer(namePtr)), 0,
		uintptr(unsafe.Pointer(&typ)), 0, uintptr(unsafe.Pointer(&size)),
	)
	if r == errorNotFound {
		return registryValue{}, nil
	}
	if r != 0 {
		return registryValue{}, regError("querying uninstall registry value "+name, r)
	}
	data := make([]byte, size)
	if size > 0 {
		r, _, _ = procRegQueryValueExW.Call(
			hkey, uintptr(unsafe.Pointer(namePtr)), 0,
			uintptr(unsafe.Pointer(&typ)), uintptr(unsafe.Pointer(&data[0])), uintptr(unsafe.Pointer(&size)),
		)
		if r != 0 {
			return registryValue{}, regError("reading uninstall registry value "+name, r)
		}
		data = data[:size]
	}
	return registryValue{existed: true, typ: typ, data: data}, nil
}

func registryStringValue(val registryValue) (string, bool) {
	if !val.existed || val.typ != regSZ || len(val.data) < 2 {
		return "", false
	}
	chars := make([]uint16, 0, len(val.data)/2)
	for i := 0; i+1 < len(val.data); i += 2 {
		c := uint16(val.data[i]) | uint16(val.data[i+1])<<8
		if c == 0 {
			break
		}
		chars = append(chars, c)
	}
	return syscall.UTF16ToString(chars), true
}

type registeredInstallation struct {
	perUser  bool
	location string
}

func registeredInstallLocations(manifest *exeformat.Manifest) ([]registeredInstallation, error) {
	var found []registeredInstallation
	for _, perUser := range []bool{false, true} {
		snap, err := snapshotUninstallForKey(perUser, manifest.Name)
		if err != nil {
			return nil, err
		}
		if !snap.keyExisted {
			continue
		}
		location := ""
		if val, ok := snap.values["InstallLocation"]; ok {
			location, _ = registryStringValue(val)
		}
		found = append(found, registeredInstallation{
			perUser:  perUser,
			location: strings.TrimSpace(location),
		})
	}
	return found, nil
}

// crossScopeRegistrationError describes an installation in the opposite
// registry scope. It is shared by the early validation and the final recheck
// performed while holding the package-wide commit lock.
func crossScopeRegistrationError(manifest *exeformat.Manifest, inst registeredInstallation, root string, uninstall bool) error {
	scope := "per-machine"
	otherScope := "per-user"
	if inst.perUser {
		scope, otherScope = "per-user", "per-machine"
	}
	loc := inst.location
	if loc == "" {
		loc = "unknown location"
	}
	if uninstall {
		return fmt.Errorf("package %q is installed (%s) in %q; cannot uninstall it as a %s installation", manifest.Name, scope, loc, otherScope)
	}
	return fmt.Errorf("package %q is already installed (%s) in %q; uninstall the %s copy before installing %s to %q", manifest.Name, scope, loc, otherScope, scope, root)
}

// checkCrossScopeRegistration is the final line of defense against two
// opposite-scope operations that both passed their early checks. Callers must
// hold the package-wide cross-scope lock while calling it and while committing
// the corresponding registry mutation.
func checkCrossScopeRegistration(manifest *exeformat.Manifest, root string, uninstall bool) error {
	existing, err := registeredInstallLocations(manifest)
	if err != nil {
		return err
	}
	for _, inst := range existing {
		if inst.perUser != manifest.PerUser {
			return crossScopeRegistrationError(manifest, inst, root, uninstall)
		}
	}
	return nil
}

func applyUninstallEntry(manifest *exeformat.Manifest, root, uninstallerPath string) error {
	subkeyName := uninstallSubkey(manifest.Name)
	rootKey := uninstallKeyRoot(manifest.PerUser)
	subkey, err := syscall.UTF16PtrFromString(subkeyName)
	if err != nil {
		return err
	}
	var hkey uintptr
	var disposition uint32
	r, _, _ := procRegCreateKeyExW.Call(
		rootKey, uintptr(unsafe.Pointer(subkey)), 0, 0, 0,
		keySetValue|keyQueryValue|keyWow6464, 0,
		uintptr(unsafe.Pointer(&hkey)), uintptr(unsafe.Pointer(&disposition)),
	)
	if r != 0 {
		return regError("creating uninstall registry key", r)
	}
	defer procRegCloseKey.Call(hkey)

	displayName := manifest.DisplayName
	if displayName == "" {
		displayName = manifest.Name
	}
	uninstallerQuoted := `"` + uninstallerPath + `"`
	displayIconPath := uninstallDisplayIcon(manifest, root, uninstallerPath)
	stringsToWrite := []struct{ name, value string }{
		{"DisplayName", displayName},
		{"DisplayVersion", manifest.Version},
		{"Publisher", manifest.Publisher},
		{"InstallLocation", root},
		{"DisplayIcon", `"` + displayIconPath + `",0`},
		{"UninstallString", uninstallerQuoted + " /uninstall"},
		{"QuietUninstallString", uninstallerQuoted + " /uninstall /quiet"},
	}
	for _, kv := range stringsToWrite {
		if err := setRegistryString(hkey, kv.name, kv.value); err != nil {
			return err
		}
	}
	for _, name := range []string{"NoModify", "NoRepair"} {
		if err := setRegistryDWORD(hkey, name, 1); err != nil {
			return err
		}
	}
	return nil
}

// uninstallDisplayIcon picks the icon shown in Add/Remove Programs. When the
// package embeds its own icon, the uninstaller carries it. Otherwise use the
// first shortcut target that is an actual icon-capable file, falling back to
// the uninstaller for non-icon payloads such as .txt or .bat.
func uninstallDisplayIcon(manifest *exeformat.Manifest, root, uninstallerPath string) string {
	if manifest.Icon {
		return uninstallerPath
	}
	for _, shortcut := range manifest.Shortcuts {
		target := filepath.Join(root, filepath.FromSlash(shortcut.Target))
		switch strings.ToLower(filepath.Ext(target)) {
		case ".exe", ".dll", ".ico", ".cpl", ".scr":
		default:
			continue
		}
		if info, err := os.Stat(target); err == nil && !info.IsDir() {
			return target
		}
	}
	return uninstallerPath
}

func setRegistryString(hkey uintptr, name, value string) error {
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	data, err := syscall.UTF16FromString(value)
	if err != nil {
		return err
	}
	r, _, _ := procRegSetValueExW.Call(
		hkey, uintptr(unsafe.Pointer(namePtr)), 0, regSZ,
		uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)*2),
	)
	return regError("setting uninstall registry value "+name, r)
}

func setRegistryDWORD(hkey uintptr, name string, value uint32) error {
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	r, _, _ := procRegSetValueExW.Call(
		hkey, uintptr(unsafe.Pointer(namePtr)), 0, regDWORD,
		uintptr(unsafe.Pointer(&value)), 4,
	)
	return regError("setting uninstall registry value "+name, r)
}

func restoreUninstallSnapshot(manifest *exeformat.Manifest, snap registrySnapshot) error {
	rootKey := uninstallKeyRoot(manifest.PerUser)
	subkeyName := uninstallSubkey(manifest.Name)
	subkey, err := syscall.UTF16PtrFromString(subkeyName)
	if err != nil {
		return err
	}
	if !snap.keyExisted {
		r, _, _ := procRegDeleteKeyW.Call(rootKey, uintptr(unsafe.Pointer(subkey)))
		if r != 0 && r != errorNotFound {
			return regError("removing uninstall registry key", r)
		}
		return nil
	}
	var hkey uintptr
	var disposition uint32
	r, _, _ := procRegCreateKeyExW.Call(
		rootKey, uintptr(unsafe.Pointer(subkey)), 0, 0, 0,
		keySetValue|keyQueryValue|keyWow6464, 0,
		uintptr(unsafe.Pointer(&hkey)), uintptr(unsafe.Pointer(&disposition)),
	)
	if r != 0 {
		return regError("restoring uninstall registry key", r)
	}
	defer procRegCloseKey.Call(hkey)
	for _, name := range uninstallValueNames {
		val, ok := snap.values[name]
		namePtr, err := syscall.UTF16PtrFromString(name)
		if err != nil {
			return err
		}
		if !ok || !val.existed {
			r, _, _ := procRegDeleteValueW.Call(hkey, uintptr(unsafe.Pointer(namePtr)))
			if r != 0 && r != errorNotFound {
				return regError("deleting uninstall registry value "+name, r)
			}
			continue
		}
		var dataPtr uintptr
		if len(val.data) > 0 {
			dataPtr = uintptr(unsafe.Pointer(&val.data[0]))
		}
		r, _, _ := procRegSetValueExW.Call(
			hkey, uintptr(unsafe.Pointer(namePtr)), 0, uintptr(val.typ),
			dataPtr, uintptr(len(val.data)),
		)
		if r != 0 {
			return regError("restoring uninstall registry value "+name, r)
		}
	}
	return nil
}

func deleteUninstallEntry(manifest *exeformat.Manifest) error {
	rootKey := uninstallKeyRoot(manifest.PerUser)
	subkey, err := syscall.UTF16PtrFromString(uninstallSubkey(manifest.Name))
	if err != nil {
		return err
	}
	r, _, _ := procRegDeleteKeyW.Call(rootKey, uintptr(unsafe.Pointer(subkey)))
	if r != 0 && r != errorNotFound {
		return regError("removing uninstall registry key", r)
	}
	return nil
}
