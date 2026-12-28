package msi

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	"github.com/goreleaser/nfpm/v2"
	"go.digitalxero.dev/go-msi"
)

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

// escapeFormatted keeps the square brackets of a name literal in a formatted
// field.
func escapeFormatted(s string) string {
	return strings.NewReplacer("[", `[\[]`, "]", `[\]]`).Replace(s)
}
