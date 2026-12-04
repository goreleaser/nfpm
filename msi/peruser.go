package msi

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/goreleaser/nfpm/v2"
	"go.digitalxero.dev/go-msi"
)

const maxShortcutTarget = 255

// addUserKeyPath gives a component of a per-user package a registry value
// under HKCU as its key path, as Windows Installer requires for resources in
// the user profile (ICE38). The value is removed with the component.
func addUserKeyPath(comp msi.ComponentBuilder, info *nfpm.Info, upgradeCode, componentID string) {
	key := `Software\nFPM\MSI\` + upgradeCode + `\` + info.Arch + `\Components`
	comp.WithAttributes(componentAttributes(installFolder, is64bit(info.Arch))|msidbComponentAttributesRegistryKeyPath).
		RegistryKey(msi.RegistryRootHKCU, key).
		Value(componentID, "1").
		AsKeyPath()
}

// removeUserFolders removes, if empty, every folder the package creates in the
// user profile (ICE64), children before their parents. directories maps each
// subdirectory's path to its identifier.
func removeUserFolders(b msi.PackageBuilder, directories map[string]string) {
	paths := slices.SortedFunc(maps.Keys(directories), func(a, b string) int {
		return cmp.Or(
			cmp.Compare(strings.Count(b, "/"), strings.Count(a, "/")),
			cmp.Compare(a, b),
		)
	})
	component := b.Directory(installFolder).Component("NfpmInstallLocation")
	for _, p := range paths {
		component.WithRemoveFolder(directories[p])
	}
	component.WithRemoveFolder(installFolder)
	component.WithRemoveFolder(perUserProgramsFolder)
}

// shortcutTarget returns the formatted path of an installed file for a shortcut
// that is not advertised. Escaping can make a valid name exceed the width of
// Shortcut.Target: such a name is read from a private property instead.
func shortcutTarget(b msi.PackageBuilder, p placement, ids *idTable) (string, error) {
	directory := "[" + p.directoryID + "]"
	target := directory + escapeFormatted(p.fileName)
	// Windows counts the width in UTF-16 units
	if len(utf16.Encode([]rune(target))) <= maxShortcutTarget {
		return target, nil
	}
	property, err := ids.id("sct", p.componentID)
	if err != nil {
		return "", err
	}
	b.WithProperty(property, p.fileName)
	return directory + "[" + property + "]", nil
}

// escapeFormatted keeps the square brackets of a name literal in a formatted
// field.
func escapeFormatted(s string) string {
	return strings.NewReplacer("[", `[\[]`, "]", `[\]]`).Replace(s)
}
