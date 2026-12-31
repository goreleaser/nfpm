package msi

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/goreleaser/nfpm/v2"
	"go.digitalxero.dev/go-msi"
)

// Persist in the explicitly 32-bit registry view, including for x64 packages,
// matching RegLocator's default view. Architecture and UpgradeCode namespace
// the key; HKCU/HKLM separate installation contexts. This private value is an
// owned component key path, so it is removed on uninstall and updated on upgrade.
func persistInstallFolder(b msi.PackageBuilder, info *nfpm.Info, upgradeCode string) {
	key := installStateKey(info, upgradeCode)
	root := msi.RegistryRootHKLM
	if info.MSI.PerUser {
		root = msi.RegistryRootHKCU
	}
	// The component is 32-bit, so it must not sit in a 64-bit folder (ICE80).
	// It installs only a registry value, which its directory does not affect.
	directory := installFolder
	if is64bit(info.Arch) && !info.MSI.PerUser {
		directory = "TARGETDIR"
	}
	b.Directory(directory).Component("NfpmInstallLocation").
		WithGUID(deriveGUID(identitySeed("install-location", upgradeCode, info.Arch))).
		WithAttributes(msidbComponentAttributesRegistryKeyPath).
		RegistryKey(root, key).Value("InstallFolder", "[INSTALLFOLDER]").AsKeyPath()
	b.Directory(directory).Component("NfpmInstallLocation").AssociateToFeature(mainFeature)
	b.Search("NFPM_SAVED_INSTALLFOLDER").InRegistry(root, key, "InstallFolder").AsRawValue()
	restore := b.CustomAction("NfpmRestoreInstallFolder").
		SetProperty(installFolder, "[NFPM_SAVED_INSTALLFOLDER]")
	for _, sequence := range []msi.SequenceTable{msi.InstallUISequence, msi.InstallExecuteSequence} {
		restore.ScheduleBefore(sequence, "CostInitialize", "NOT INSTALLFOLDER AND NFPM_SAVED_INSTALLFOLDER")
	}
}

func installStateKey(info *nfpm.Info, upgradeCode string) string {
	return `Software\nFPM\MSI\` + upgradeCode + `\` + info.Arch
}

// removeInstallFolders removes the folders of a nested per-user install path on
// uninstall, if they are empty. Windows Installer otherwise leaves the ones that
// existed before the install, as in a roaming profile (ICE64). A folder is only
// empty once its children are gone, so the deepest folders go first.
//
// Redirecting INSTALLFOLDER moves the folders below it, but its parents keep
// their default paths. The install may still be below some of them, so each
// parent belongs to a component of its own.
func removeInstallFolders(b msi.PackageBuilder, info *nfpm.Info, upgradeCode string, ids *idTable) error {
	segments := installDirSegments(info)
	if !info.MSI.PerUser || len(segments) == 1 {
		return nil
	}
	dirs := slices.SortedFunc(maps.Keys(ids.dirs), func(a, b string) int {
		return cmp.Or(cmp.Compare(strings.Count(b, "/"), strings.Count(a, "/")), cmp.Compare(a, b))
	})
	location := b.Directory(installFolder).Component("NfpmInstallLocation")
	for _, dir := range dirs {
		if strings.HasPrefix(dir, strings.ToLower(installFolder)+"/") {
			location.WithRemoveFolder(ids.dirs[dir])
		}
	}
	location.WithRemoveFolder(installFolder)

	for depth := len(segments) - 1; depth >= 0; depth-- {
		if err := removeInstallParent(b, info, upgradeCode, ids, segments[:depth]); err != nil {
			return err
		}
	}
	return nil
}

// removeInstallParent removes the default parent folder that segments lead to
// below "%LOCALAPPDATA%\Programs", or Programs itself without any. Its component
// is only installed if INSTALLFOLDER is below that folder. Upgrades set the saved
// INSTALLFOLDER, so its path has to be compared.
func removeInstallParent(b msi.PackageBuilder, info *nfpm.Info, upgradeCode string, ids *idTable, segments []string) error {
	directory, path := perUserProgramsFolder, `[LocalAppDataFolder]Programs\`
	if len(segments) > 0 {
		id, err := ids.dirID(directory + "/" + strings.Join(segments, "/"))
		if err != nil {
			return err
		}
		directory = id
		path += escapeFormatted(strings.Join(segments, `\`)) + `\`
	}

	depth := strconv.Itoa(len(segments))
	// Names both the component and the property holding the folder's path.
	name := "NfpmInstallParent" + depth
	parent := b.Directory(directory).Component(name).
		WithGUID(deriveGUID(identitySeed("install-parent", upgradeCode, info.Arch, depth))).
		WithAttributes(msidbComponentAttributesRegistryKeyPath).
		AssociateToFeature(mainFeature).
		WithRemoveFolder(directory)
	parent.RegistryKey(msi.RegistryRootHKCU, installStateKey(info, upgradeCode)).
		Value("InstallParent"+depth, "1").AsKeyPath()

	set := b.CustomAction("NfpmSetInstallParent"+depth).SetProperty(name, path)
	for _, sequence := range []msi.SequenceTable{msi.InstallUISequence, msi.InstallExecuteSequence} {
		set.ScheduleBefore(sequence, "CostInitialize", "")
	}
	return msi.SetComponentCondition(parent, "NOT INSTALLFOLDER OR INSTALLFOLDER ~<< "+name)
}

// escapeFormatted keeps the brackets and braces of a name literal in Formatted
// text, where they otherwise mark a property and text that depends on one.
func escapeFormatted(s string) string {
	return strings.NewReplacer("[", `[\[]`, "]", `[\]]`, "{", `[\{]`, "}", `[\}]`).Replace(s)
}
