package msi_test

import (
	"strings"
	"testing"

	"github.com/goreleaser/nfpm/v2"
	"github.com/goreleaser/nfpm/v2/files"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func perUserInfo() *nfpm.Info {
	info := exampleInfo()
	info.MSI.PerUser = true
	info.Contents = []*files.Content{
		{Source: "../testdata/fake", Destination: "/app.exe"},
		{Source: "../testdata/whatever.conf", Destination: "/share/doc/we[1]rd.conf"},
		{Source: "../testdata/whatever.conf", Destination: "/AppData/Roaming/TestApp/user.conf"},
	}
	info.MSI.Registry = []nfpm.MSIRegistry{
		{Root: "HKCU", Key: `Software\TestApp`, Name: "a", Value: "b"},
		{Root: "HKCR", Key: `.testapp`, Name: "c", Value: "d"},
	}
	info.MSI.Shortcuts = []nfpm.MSIShortcut{
		{Name: "App", Target: "/app.exe", Directory: "ProgramMenuFolder"},
		{Name: "Doc", Target: "/share/doc/we[1]rd.conf", Directory: "DesktopFolder"},
	}
	return info
}

// ICE38: every component installed into the user profile has a registry value
// under HKCU (or HKMU) as its key path.
func TestPerUserKeyPaths(t *testing.T) {
	db := buildDB(t, perUserInfo())
	registry := tableRows(t, db, "Registry")
	for _, component := range tableRows(t, db, "Component") {
		name := component["Component"]
		attrs, ok := component["Attributes"].(int16)
		require.True(t, ok)
		assert.NotZero(t, attrs&attrRegistryKeyPath, "%s", name)
		value := rowWhere(t, registry, "Registry", component["KeyPath"])
		assert.Equal(t, name, value["Component_"])
		// -1 is HKMU, 1 is HKCU
		assert.Contains(t, []any{int16(-1), int16(1)}, value["Root"], "%s", name)
	}
}

func TestPerUserClassesRoot(t *testing.T) {
	row := rowWhere(t, tableRows(t, buildDB(t, perUserInfo()), "Registry"), "Key", `Software\Classes\.testapp`)
	assert.Equal(t, int16(1), row["Root"], "HKCU")
}

// ICE64: every folder created in the user profile is removed on uninstall,
// children before their parents.
func TestPerUserRemovesFolders(t *testing.T) {
	db := buildDB(t, perUserInfo())
	parents := map[any]any{}
	for _, d := range tableRows(t, db, "Directory") {
		parents[d["Directory"]] = d["Directory_Parent"]
	}
	removed := map[any]string{}
	for _, r := range tableRows(t, db, "RemoveFile") {
		assert.Nil(t, r["FileName"])
		removed[r["DirProperty"]], _ = r["FileKey"].(string)
	}
	standard := map[any]bool{
		"TARGETDIR": true, "LocalAppDataFolder": true, "AppDataFolder": true,
		"ProgramMenuFolder": true, "DesktopFolder": true,
	}
	for directory, parent := range parents {
		if standard[directory] {
			assert.NotContains(t, removed, directory)
			continue
		}
		require.Contains(t, removed, directory)
		if !standard[parent] {
			assert.Less(t, removed[directory], removed[parent], "%s before %s", directory, parent)
		}
	}
}

// Advertised shortcuts need a file key path, which per-user components cannot
// have, so they point at the file instead.
func TestPerUserShortcuts(t *testing.T) {
	db := buildDB(t, perUserInfo())
	targets := map[string]string{}
	for _, s := range tableRows(t, db, "Shortcut") {
		name, _ := s["Name"].(string)
		targets[name[strings.Index(name, "|")+1:]], _ = s["Target"].(string)
	}
	assert.Equal(t, "[INSTALLFOLDER]app.exe", targets["App"])
	assert.Regexp(t, `^\[d_doc_\w+\]we\[\\\[\]1\[\\\]\]rd\.conf$`, targets["Doc"])
}

func TestPerMachineIsUnchangedByPerUserRules(t *testing.T) {
	db := buildDB(t, exampleInfo())
	_, err := db.Table("RemoveFile")
	require.Error(t, err)
	for _, component := range tableRows(t, db, "Component") {
		if component["Component"] == "NfpmInstallLocation" {
			continue
		}
		assert.Equal(t, attr64bit, component["Attributes"], "%s", component["Component"])
	}
}

// HKU cannot be a per-user key path either, so such a value's component gets
// one under HKCU.
func TestPerUserUsersRoot(t *testing.T) {
	info := perUserInfo()
	info.MSI.Registry = []nfpm.MSIRegistry{{Root: "HKU", Key: `.DEFAULT\Software\TestApp`, Name: "a", Value: "b"}}
	db := buildDB(t, info)
	registry := tableRows(t, db, "Registry")
	value := rowWhere(t, registry, "Key", `.DEFAULT\Software\TestApp`)
	assert.Equal(t, int16(3), value["Root"], "HKU is kept as authored")
	component := rowWhere(t, tableRows(t, db, "Component"), "Component", value["Component_"])
	assert.Equal(t, int16(1), rowWhere(t, registry, "Registry", component["KeyPath"])["Root"], "HKCU")
}
