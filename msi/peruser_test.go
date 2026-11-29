package msi_test

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"unicode/utf16"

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

// ICE64: every folder created in the user profile is removed, if empty, with the
// component that every package has. Their removal order is Windows Installer's
// business: testdata/acceptance verifies it on Windows.
func TestPerUserRemovesFolders(t *testing.T) {
	info := perUserInfo()
	for i := range 110 {
		info.Contents = append(info.Contents, &files.Content{
			Source: "../testdata/whatever.conf", Destination: fmt.Sprintf("/many/d%03d/sub/a.conf", i),
		})
	}
	db := buildDB(t, info)
	removed := map[any]bool{}
	for _, r := range tableRows(t, db, "RemoveFile") {
		assert.Nil(t, r["FileName"])
		assert.Equal(t, int16(2), r["InstallMode"], "on removal of the component")
		assert.Equal(t, "NfpmInstallLocation", r["Component_"])
		removed[r["DirProperty"]] = true
	}
	standard := map[any]bool{
		"TARGETDIR": true, "LocalAppDataFolder": true, "AppDataFolder": true,
		"ProgramMenuFolder": true, "DesktopFolder": true,
	}
	for _, d := range tableRows(t, db, "Directory") {
		directory := d["Directory"]
		assert.Equal(t, !standard[directory], removed[directory], "%s", directory)
	}
}

// Shortcut.Target holds 255 characters: a name that does not fit, once escaped,
// is read from a property.
func TestPerUserShortcutLongTarget(t *testing.T) {
	for _, name := range []string{
		strings.Repeat("[", 65) + ".exe",
		strings.Repeat("a", 245) + ".exe",
		// characters outside the basic plane take two UTF-16 units
		strings.Repeat("[", 45) + strings.Repeat("\U0001F600", 30) + ".exe",
	} {
		info := perUserInfo()
		info.Contents = []*files.Content{{Source: "../testdata/fake", Destination: "/" + name}}
		info.MSI.Shortcuts = []nfpm.MSIShortcut{{Name: "App", Target: "/" + name, Directory: "DesktopFolder"}}
		db := buildDB(t, info)
		shortcuts := tableRows(t, db, "Shortcut")
		require.Len(t, shortcuts, 1)
		target, _ := shortcuts[0]["Target"].(string)
		assert.LessOrEqual(t, len(utf16.Encode([]rune(target))), 255)
		match := regexp.MustCompile(`^\[INSTALLFOLDER\]\[(\w+)\]$`).FindStringSubmatch(target)
		require.NotNil(t, match, target)
		assert.Equal(t, name, property(t, db, match[1]))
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
