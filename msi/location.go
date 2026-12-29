package msi

import (
	"cmp"
	"maps"
	"slices"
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
// their default paths, which the install then does not use. The parents belong
// to a component of their own, installed only if INSTALLFOLDER is below them.
// The saved INSTALLFOLDER is set on upgrades too, so its path has to be compared.
func removeInstallFolders(b msi.PackageBuilder, info *nfpm.Info, upgradeCode string, ids *idTable) error {
	segments := installDirSegments(info)
	if !info.MSI.PerUser || len(segments) == 1 {
		return nil
	}
	dirs := slices.SortedFunc(maps.Keys(ids.dirs), func(a, b string) int {
		return cmp.Or(cmp.Compare(strings.Count(b, "/"), strings.Count(a, "/")), cmp.Compare(a, b))
	})
	below := func(root string) []string {
		var found []string
		for _, dir := range dirs {
			if strings.HasPrefix(dir, strings.ToLower(root)+"/") {
				found = append(found, ids.dirs[dir])
			}
		}
		return append(found, root)
	}

	location := b.Directory(installFolder).Component("NfpmInstallLocation")
	for _, id := range below(installFolder) {
		location.WithRemoveFolder(id)
	}

	const defaultParent = "NfpmInstallParent"
	parentIDs := below(perUserProgramsFolder)
	parents := b.Directory(parentIDs[0]).Component("NfpmInstallParents").
		WithGUID(deriveGUID(identitySeed("install-parents", upgradeCode, info.Arch))).
		WithAttributes(msidbComponentAttributesRegistryKeyPath).
		AssociateToFeature(mainFeature)
	parents.RegistryKey(msi.RegistryRootHKCU, installStateKey(info, upgradeCode)).
		Value("InstallParents", "1").AsKeyPath()
	for _, id := range parentIDs {
		parents.WithRemoveFolder(id)
	}
	set := b.CustomAction("NfpmSetInstallParent").SetProperty(defaultParent,
		`[LocalAppDataFolder]Programs\`+escapeFormatted(strings.Join(segments[:len(segments)-1], `\`))+`\`)
	for _, sequence := range []msi.SequenceTable{msi.InstallUISequence, msi.InstallExecuteSequence} {
		set.ScheduleBefore(sequence, "CostInitialize", "")
	}
	return msi.SetComponentCondition(parents, "NOT INSTALLFOLDER OR INSTALLFOLDER ~<< "+defaultParent)
}

// escapeFormatted keeps the square brackets of a name literal in Formatted text,
// where they otherwise refer to a property.
func escapeFormatted(s string) string {
	return strings.NewReplacer("[", `[\[]`, "]", `[\]]`).Replace(s)
}
