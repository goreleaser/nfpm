package msi_test

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"debug/pe"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goreleaser/nfpm/v2"
	"github.com/goreleaser/nfpm/v2/files"
	"github.com/goreleaser/nfpm/v2/msi"
	gomsi "go.digitalxero.dev/go-msi"
	pkcs12 "software.sslmate.com/src/go-pkcs12"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cfbMagic is the OLE Compound File header shared by .msi files.
// nolint: gochecknoglobals
var cfbMagic = []byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}

// Component.Attributes bits (Microsoft Learn).
const (
	attrRegistryKeyPath int16 = 0x4
	attrPermanent       int16 = 0x10
	attr64bit           int16 = 0x100
)

// Upgrade.Attributes bits and ServiceControl.Event bits (Microsoft Learn).
const (
	upgradeMigrateFeatures     int32 = 0x1
	upgradeOnlyDetect          int32 = 0x2
	upgradeVersionMaxInclusive int32 = 0x200

	serviceEventStart           int16 = 0x1
	serviceEventStop            int16 = 0x2
	serviceEventUninstallStop   int16 = 0x20
	serviceEventUninstallDelete int16 = 0x80
)

// CustomAction.Type bits: type 34 is an executable run from a directory; the
// modifiers make it deferred, run as SYSTEM, and hide its command line from
// the log.
const (
	caTypeMask      int16 = 0x3F
	caTypeEXEInDir  int16 = 34
	caDeferred      int16 = 0x400
	caNoImpersonate int16 = 0x800
	caHideTarget    int16 = 0x2000
)

// Golden values of the derivation contract: the upgrade code and component
// GUIDs of packages already installed on users' machines are derived from
// these seeds, so a change here silently orphans every existing install.
// Update them only with a deliberate, documented migration.
const (
	goldenUpgradeCode   = "{98EF4BAC-CB49-52FF-A5CB-A37D3B48CD6E}"
	goldenComponentGUID = "{E1A61890-5690-5C92-B173-3466FCA5EB93}"
	goldenRegistryGUID  = "{C6308198-2D0C-5B62-9813-92795F87F50F}"
)

func exampleInfo() *nfpm.Info {
	return nfpm.WithDefaults(&nfpm.Info{
		Name:        "TestApp",
		Arch:        "amd64",
		Description: "Test application",
		Version:     "v1.2.3",
		Maintainer:  "Test <test@example.com>",
		Vendor:      "TestCo",
		Homepage:    "https://example.com",
		Overridables: nfpm.Overridables{
			Contents: []*files.Content{
				{
					Source:      "../testdata/fake",
					Destination: "/Program Files/TestApp/app.exe",
				},
				{
					Source:      "../testdata/whatever.conf",
					Destination: "/app/config.conf",
				},
			},
			MSI: nfpm.MSI{
				Manufacturer: "Test Company",
			},
		},
	})
}

// packageAndValidate builds an MSI, asserts it is a structurally valid,
// ICE-clean Windows Installer database, and returns the raw package bytes.
func packageAndValidate(t *testing.T, info *nfpm.Info) []byte {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, msi.Default.Package(info, &buf))
	require.Positive(t, buf.Len(), "package should not be empty")
	require.True(t, bytes.HasPrefix(buf.Bytes(), cfbMagic), "output should be a CFB container")

	v, err := gomsi.NewValidator().WithAllICEs().Build()
	require.NoError(t, err)
	findings, err := v.Validate(bytes.NewReader(buf.Bytes()))
	require.NoError(t, err)
	for _, f := range findings {
		if f.Severity() == gomsi.SeverityError {
			t.Errorf("ICE error finding %s: %s", f.ICE(), f.Message())
		}
	}
	return buf.Bytes()
}

// buildDB packages info and opens the result for table assertions.
func buildDB(t *testing.T, info *nfpm.Info) gomsi.Database {
	t.Helper()
	return openDB(t, packageAndValidate(t, info))
}

func openDB(t *testing.T, raw []byte) gomsi.Database {
	t.Helper()
	db, err := gomsi.Open(bytes.NewReader(raw))
	require.NoError(t, err)
	return db
}

// tableRows returns the rows of a table, failing the test if it is absent.
func tableRows(t *testing.T, db gomsi.Database, table string) []gomsi.Row {
	t.Helper()
	rows, err := db.Table(table)
	require.NoError(t, err, "table %s", table)
	return rows
}

// hasTable reports whether the package lists the table at all.
func hasTable(db gomsi.Database, table string) bool {
	_, err := db.Table(table)
	return err == nil
}

// rowWhere returns the first row whose column has the given value, failing
// the test when none does.
func rowWhere(t *testing.T, rows []gomsi.Row, column string, value any) gomsi.Row {
	t.Helper()
	for _, r := range rows {
		if r[column] == value {
			return r
		}
	}
	require.Failf(t, "row not found", "no row with %s == %v", column, value)
	return nil
}

// property returns the value of a Property row, or "" when absent.
func property(t *testing.T, db gomsi.Database, name string) string {
	t.Helper()
	for _, r := range tableRows(t, db, "Property") {
		if r["Property"] == name {
			v, _ := r["Value"].(string)
			return v
		}
	}
	return ""
}

// componentGUIDs maps every Component ID to its ComponentId GUID.
func componentGUIDs(t *testing.T, db gomsi.Database) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, r := range tableRows(t, db, "Component") {
		out[r["Component"].(string)], _ = r["ComponentId"].(string)
	}
	return out
}

// componentFor returns the Component row owning the file with the given long
// name.
func componentFor(t *testing.T, db gomsi.Database, fileName string) gomsi.Row {
	t.Helper()
	for _, f := range tableRows(t, db, "File") {
		name, _ := f["FileName"].(string)
		if name == fileName || strings.HasSuffix(name, "|"+fileName) {
			return rowWhere(t, tableRows(t, db, "Component"), "Component", f["Component_"])
		}
	}
	require.Failf(t, "file not found", "no File row named %q", fileName)
	return nil
}

// longName strips the short half of a short|long Filename cell.
func longName(v any) string {
	s, _ := v.(string)
	if _, long, ok := strings.Cut(s, "|"); ok {
		return long
	}
	return s
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &logs
}

func TestConventionalExtension(t *testing.T) {
	require.Equal(t, ".msi", msi.Default.ConventionalExtension())
}

func TestConventionalFileName(t *testing.T) {
	// Exercises both arch mapping (amd64 -> x64) and version conversion
	// (v1.2.3 -> 1.2.3).
	require.Equal(t, "TestApp_1.2.3_x64.msi", msi.Default.ConventionalFileName(exampleInfo()))
}

func TestArchMapping(t *testing.T) {
	tests := map[string]string{
		"amd64":   "x64",
		"x86_64":  "x64",
		"386":     "x86",
		"i386":    "x86",
		"arm64":   "arm64",
		"aarch64": "arm64",
		"arm":     "arm",
		"arm7":    "arm",
		"ia64":    "intel64",
	}
	for in, want := range tests {
		t.Run(in, func(t *testing.T) {
			info := exampleInfo()
			info.Arch = in
			name := msi.Default.ConventionalFileName(info)
			require.Contains(t, name, "_"+want+".msi")

			var buf bytes.Buffer
			require.NoError(t, msi.Default.Package(info, &buf),
				"every mapped architecture must be packageable")
		})
	}
}

// TestArchSetsPlatform proves the architecture reaches the SummaryInformation
// Template, so a package declares the platform it was actually built for
// instead of always claiming x64.
func TestArchSetsPlatform(t *testing.T) {
	for arch, template := range map[string]string{
		"amd64":   "x64;",
		"386":     "Intel;",
		"arm":     "Arm;",
		"arm64":   "Arm64;",
		"ia64":    "Intel64;",
		"x86_64":  "x64;",
		"aarch64": "Arm64;",
	} {
		t.Run(arch, func(t *testing.T) {
			info := exampleInfo()
			info.Arch = arch

			db := buildDB(t, info)
			require.True(t, strings.HasPrefix(db.Summary().Template(), template),
				"expected Template platform %q for arch %q, got %q", template, arch, db.Summary().Template())
		})
	}
}

// TestUnsupportedArch proves an architecture Windows Installer has no platform
// for is rejected rather than silently packaged as a 32-bit x86 install.
func TestUnsupportedArch(t *testing.T) {
	for _, arch := range []string{"all", "neutral", "ppc64le", "s390x", "riscv64", "mips", "totally-bogus"} {
		t.Run(arch, func(t *testing.T) {
			info := exampleInfo()
			info.Arch = arch

			var buf bytes.Buffer
			err := msi.Default.Package(info, &buf)
			require.Error(t, err)
			require.Contains(t, err.Error(), "is not supported by Windows Installer")
		})
	}
}

func TestArchOverride(t *testing.T) {
	info := exampleInfo()
	info.Arch = "amd64"
	info.MSI.Arch = "x86"
	require.Contains(t, msi.Default.ConventionalFileName(info), "_x86.msi")

	// Case must not create a different product line.
	upper := exampleInfo()
	upper.MSI.Arch = "X64"
	require.Equal(t, "TestApp_1.2.3_x64.msi", msi.Default.ConventionalFileName(upper))
	require.Equal(t, property(t, buildDB(t, exampleInfo()), "UpgradeCode"), property(t, buildDB(t, upper), "UpgradeCode"))
}

func TestVersionConversion(t *testing.T) {
	tests := map[string]string{
		"1.2.3":                  "1.2.3",
		"v1.2.3":                 "1.2.3",
		"1.0.0":                  "1.0.0",
		"2.5":                    "2.5.0",
		"1":                      "1.0.0",
		"1.2.3.4":                "1.2.3",
		"v1.0.0-0.1.b1+git.abcd": "1.0.0",
	}
	for in, want := range tests {
		t.Run(in, func(t *testing.T) {
			info := exampleInfo()
			info.Version = in
			require.Regexp(t, "^TestApp_"+strings.ReplaceAll(want, ".", `\.`)+`(-[0-9a-f]{64})?_x64\.msi$`, msi.Default.ConventionalFileName(info))
		})
	}
}

// TestVersionOutOfRange proves a version Windows Installer cannot represent is
// an error rather than a silently clamped (and therefore colliding) one.
func TestVersionOutOfRange(t *testing.T) {
	t.Run("shared version", func(t *testing.T) {
		info := exampleInfo()
		info.Version = "2024.1.0"
		err := msi.Default.Package(info, io.Discard)
		require.Error(t, err)
		require.Contains(t, err.Error(), `version "2024.1.0"`)
		require.Contains(t, err.Error(), "set msi.version")
	})

	t.Run("msi.version", func(t *testing.T) {
		info := exampleInfo()
		info.MSI.Version = "1.2.70000"
		err := msi.Default.Package(info, io.Discard)
		require.Error(t, err)
		require.Contains(t, err.Error(), `msi.version "1.2.70000"`)
	})
}

// TestVersionOverride proves msi.version replaces the shared version in both the
// package and its conventional file name.
func TestVersionOverride(t *testing.T) {
	info := exampleInfo()
	info.Version = "2024.1.0"
	info.MSI.Version = "24.1.0"

	require.Contains(t, msi.Default.ConventionalFileName(info), "TestApp_24.1.0-")
	require.Equal(t, "24.1.0", property(t, buildDB(t, info), "ProductVersion"))
}

func TestPackageMinimal(t *testing.T) {
	db := buildDB(t, exampleInfo())
	require.Equal(t, "TestApp", property(t, db, "ProductName"))
	require.Equal(t, "1.2.3", property(t, db, "ProductVersion"))
	require.Equal(t, "Test Company", property(t, db, "Manufacturer"))
	require.Equal(t, "1", property(t, db, "ALLUSERS"), "per-machine by default")
}

func TestPackageWithContents(t *testing.T) {
	info := exampleInfo()
	info.Contents = append(info.Contents,
		&files.Content{Source: "../testdata/whatever.conf", Destination: "/Program Files/TestApp/sub/extra.txt"},
		&files.Content{Source: "../testdata/whatever.conf", Destination: "relative/path/file.txt"},
	)
	db := buildDB(t, info)

	var names []string
	for _, f := range tableRows(t, db, "File") {
		names = append(names, longName(f["FileName"]))
	}
	require.ElementsMatch(t, []string{"app.exe", "config.conf", "extra.txt", "file.txt"}, names)
}

func TestPEFileVersions(t *testing.T) {
	// Use a real PE without version resources, as produced by a normal Go build.
	source := filepath.Join(t.TempDir(), "testapp.exe")
	cmd := exec.Command("go", "build", "-o", source, "../testdata/acceptance/testapp/")
	cmd.Env = append(cmd.Environ(), "GOOS=windows", "GOARCH=amd64")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)

	const destination = "/Program Files/TestApp/app.exe"
	for _, tc := range []struct {
		name      string
		versions  map[string]string
		want      any
		wantError string
	}{
		{
			name:      "missing version requires an explicit choice",
			wantError: "PE image has no fixed file version resource",
		},
		{
			name:     "intentionally unversioned",
			versions: map[string]string{destination: ""},
		},
		{
			name:     "explicit version with normalized destination",
			versions: map[string]string{`C:\Program Files\TestApp\app.exe`: "1.2.3.4"},
			want:     "1.2.3.4",
		},
		{
			name:      "unknown destination",
			versions:  map[string]string{"/missing.exe": ""},
			wantError: "does not match any contents destination",
		},
		{
			name: "duplicate normalized destination",
			versions: map[string]string{
				destination: "", `C:\Program Files\TestApp\app.exe`: "1.2.3.4",
			},
			wantError: "duplicate Windows path",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := exampleInfo()
			info.Contents[0].Source = source
			info.MSI.FileVersions = tc.versions
			if tc.wantError != "" {
				err := msi.Default.Package(info, io.Discard)
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			db := buildDB(t, info)
			for _, row := range tableRows(t, db, "File") {
				if longName(row["FileName"]) == "app.exe" {
					assert.Equal(t, tc.want, row["Version"])
					return
				}
			}
			t.Fatal("payload missing from File table")
		})
	}
}

// TestInstallFolder proves where the product's own files land: under the
// platform's Program Files folder for per-machine installs, with the
// configured install directory name.
func TestInstallFolder(t *testing.T) {
	parentOf := func(t *testing.T, db gomsi.Database, dir string) (string, string) {
		t.Helper()
		row := rowWhere(t, tableRows(t, db, "Directory"), "Directory", dir)
		parent, _ := row["Directory_Parent"].(string)
		return parent, longName(row["DefaultDir"])
	}

	t.Run("64bit", func(t *testing.T) {
		info := exampleInfo()
		info.MSI.InstallDir = "My Application"
		db := buildDB(t, info)
		parent, name := parentOf(t, db, "INSTALLFOLDER")
		require.Equal(t, "ProgramFiles64Folder", parent)
		require.Equal(t, "My Application", name)
		require.Equal(t, 2, db.Summary().WordCount(), "per-machine packages keep the elevation-capable default")

		// Contents without a well-known prefix live under it.
		comp := componentFor(t, db, "config.conf")
		dir := rowWhere(t, tableRows(t, db, "Directory"), "Directory", comp["Directory_"])
		require.Equal(t, "INSTALLFOLDER", dir["Directory_Parent"])
	})

	t.Run("32bit", func(t *testing.T) {
		info := exampleInfo()
		info.Arch = "386"
		db := buildDB(t, info)
		parent, name := parentOf(t, db, "INSTALLFOLDER")
		require.Equal(t, "ProgramFilesFolder", parent)
		require.Equal(t, "TestApp", name, "install_dir defaults to the product name")
		require.False(t, hasTable(db, "ProgramFiles64Folder"))
		for _, r := range tableRows(t, db, "Directory") {
			require.NotEqual(t, "ProgramFiles64Folder", r["Directory"],
				"a 32-bit package must not reference the 64-bit program files folder")
		}
	})

	t.Run("per user", func(t *testing.T) {
		info := exampleInfo()
		info.MSI.PerUser = true
		info.Contents = []*files.Content{{Source: "../testdata/fake", Destination: "/app.exe"}}
		db := buildDB(t, info)

		parent, _ := parentOf(t, db, "INSTALLFOLDER")
		require.Equal(t, "LocalProgramsFolder", parent)
		parent, name := parentOf(t, db, "LocalProgramsFolder")
		require.Equal(t, "LocalAppDataFolder", parent)
		require.Equal(t, "Programs", name)
		parent, _ = parentOf(t, db, "LocalAppDataFolder")
		require.Equal(t, "TARGETDIR", parent)
		require.Empty(t, property(t, db, "ALLUSERS"), "a per-user package must not set ALLUSERS")
		require.Equal(t, 2|8, db.Summary().WordCount(), "per-user packages must be authored as non-elevating")
		require.GreaterOrEqual(t, db.Summary().PageCount(), 400, "non-elevating packages require MSI 4.0")
	})

	// chain walks INSTALLFOLDER's parents up to TARGETDIR and returns their
	// long names, INSTALLFOLDER first.
	chain := func(t *testing.T, db gomsi.Database) []string {
		t.Helper()
		var names []string
		for dir := "INSTALLFOLDER"; dir != "TARGETDIR"; {
			parent, name := parentOf(t, db, dir)
			names = append(names, name)
			dir = parent
		}
		return names
	}

	t.Run("nested 64bit", func(t *testing.T) {
		info := exampleInfo()
		info.MSI.InstallDir = `My Company\My Application`
		info.Contents = []*files.Content{{Source: "../testdata/fake", Destination: "/app.exe"}}
		db := buildDB(t, info)
		require.Equal(t, []string{"My Application", "My Company", "."}, chain(t, db))
		parent, _ := parentOf(t, db, "INSTALLFOLDER")
		grandparent, _ := parentOf(t, db, parent)
		require.Equal(t, "ProgramFiles64Folder", grandparent)

		comp := componentFor(t, db, "app.exe")
		require.Equal(t, "INSTALLFOLDER", comp["Directory_"])
	})

	t.Run("nested 32bit with forward slashes", func(t *testing.T) {
		info := exampleInfo()
		info.Arch = "386"
		info.MSI.InstallDir = "My Company//Tools/My Application/"
		info.Contents = []*files.Content{{Source: "../testdata/fake", Destination: "/app.exe"}}
		db := buildDB(t, info)
		require.Equal(t, []string{"My Application", "Tools", "My Company", "."}, chain(t, db))
		for _, r := range tableRows(t, db, "Directory") {
			require.NotEqual(t, "ProgramFiles64Folder", r["Directory"])
		}
	})

	t.Run("nested per user", func(t *testing.T) {
		info := exampleInfo()
		info.MSI.PerUser = true
		info.MSI.InstallDir = `My Company\My Application`
		info.Contents = []*files.Content{{Source: "../testdata/fake", Destination: "/app.exe"}}
		db := buildDB(t, info)
		require.Equal(t, []string{"My Application", "My Company", "Programs", "."}, chain(t, db))
	})

	// removedFolders returns the long names of the folders removed on uninstall
	// and the components they belong to, in table order.
	type removedFolder struct{ component, name string }
	removedFolders := func(t *testing.T, db gomsi.Database) []removedFolder {
		t.Helper()
		var removed []removedFolder
		for _, r := range tableRows(t, db, "RemoveFile") {
			require.Nil(t, r["FileName"], "only the folder itself is removed")
			require.Equal(t, int16(2), r["InstallMode"], "folders are removed on uninstall only")
			_, name := parentOf(t, db, r["DirProperty"].(string))
			removed = append(removed, removedFolder{r["Component_"].(string), name})
		}
		return removed
	}

	t.Run("nested per user removes its folders", func(t *testing.T) {
		info := exampleInfo()
		info.MSI.PerUser = true
		info.MSI.InstallDir = `My Company\Tools\My Application`
		info.Contents = []*files.Content{
			{Source: "../testdata/fake", Destination: "/app.exe"},
			{Source: "../testdata/whatever.conf", Destination: "/etc/app/app.conf"},
			{Source: "../testdata/whatever.conf", Destination: "/AppData/Roaming/Other/app.conf"},
		}
		db := buildDB(t, info)
		require.Equal(t, []removedFolder{
			{"NfpmInstallLocation", "app"},
			{"NfpmInstallLocation", "etc"},
			{"NfpmInstallLocation", "My Application"},
			{"NfpmInstallParent2", "Tools"},
			{"NfpmInstallParent1", "My Company"},
			{"NfpmInstallParent0", "Programs"},
		}, removedFolders(t, db), "every folder of the install path goes, children before their parents")

		// A redirected INSTALLFOLDER leaves its parents at their default paths
		// and may still be below some of them, so each one has its own condition.
		components := tableRows(t, db, "Component")
		location := rowWhere(t, components, "Component", "NfpmInstallLocation")
		require.Nil(t, location["Condition"])
		guids := map[any]bool{location["ComponentId"]: true}
		keyPaths := map[any]bool{}
		for id, path := range map[string]string{
			"NfpmInstallParent0": `[LocalAppDataFolder]Programs\`,
			"NfpmInstallParent1": `[LocalAppDataFolder]Programs\My Company\`,
			"NfpmInstallParent2": `[LocalAppDataFolder]Programs\My Company\Tools\`,
		} {
			parent := rowWhere(t, components, "Component", id)
			require.Equal(t, "NOT INSTALLFOLDER OR INSTALLFOLDER ~<< "+id, parent["Condition"])
			require.Equal(t, attrRegistryKeyPath, parent["Attributes"])
			marker := rowWhere(t, tableRows(t, db, "Registry"), "Registry", parent["KeyPath"])
			require.Equal(t, int16(1), marker["Root"], "a component in the user profile needs an HKCU key path")
			require.False(t, guids[parent["ComponentId"]], "%s shares its component GUID", id)
			require.False(t, keyPaths[marker["Name"]], "%s shares its key path", id)
			guids[parent["ComponentId"]], keyPaths[marker["Name"]] = true, true

			ca := rowWhere(t, tableRows(t, db, "CustomAction"), "Source", id)
			require.Equal(t, int16(51), ca["Type"])
			require.Equal(t, path, ca["Target"])
			for _, table := range []string{"InstallExecuteSequence", "InstallUISequence"} {
				rows := tableRows(t, db, table)
				set := rowWhere(t, rows, "Action", ca["Action"])
				require.Nil(t, set["Condition"])
				require.Less(t, set["Sequence"].(int16), rowWhere(t, rows, "Action", "CostInitialize")["Sequence"].(int16))
			}
		}
	})

	t.Run("nested per user parent with brackets and braces", func(t *testing.T) {
		info := exampleInfo()
		info.MSI.PerUser = true
		info.MSI.InstallDir = `My {[Company]}\My Application`
		info.Contents = []*files.Content{{Source: "../testdata/fake", Destination: "/app.exe"}}
		ca := rowWhere(t, tableRows(t, buildDB(t, info), "CustomAction"), "Source", "NfpmInstallParent1")
		require.Equal(t, `[LocalAppDataFolder]Programs\My [\{][\[]Company[\]][\}]\`, ca["Target"],
			"a folder name holds no property reference or conditional text")
	})

	for _, tc := range []struct {
		name, installDir string
		perUser          bool
	}{
		{"single per-user folder", "My Application", true},
		{"nested per-machine folder", `My Company\My Application`, false},
	} {
		t.Run(tc.name+" adds no folder removal", func(t *testing.T) {
			info := exampleInfo()
			info.MSI.PerUser = tc.perUser
			info.MSI.InstallDir = tc.installDir
			info.Contents = []*files.Content{{Source: "../testdata/fake", Destination: "/etc/app.exe"}}
			db := buildDB(t, info)
			require.False(t, hasTable(db, "RemoveFile"))
			for _, r := range tableRows(t, db, "Component") {
				require.NotContains(t, r["Component"], "NfpmInstallParent")
			}
			for _, r := range tableRows(t, db, "CustomAction") {
				require.NotContains(t, r["Action"], "InstallParent")
			}
		})
	}

	for _, tc := range []struct{ name, installDir, dest, parent string }{
		{
			"nested shares parents with explicit contents",
			`My Company\My Application`, "/Program Files/My Company/shared.conf", "My Company",
		},
		{
			"nested shares parents with explicit contents in another case",
			`My Company\My Application`, "/Program Files/my company/shared.conf", "My Company",
		},
		// The long s (U+017F) uppercases to "S" but is its own lowercase.
		{
			"nested shares parents that only match in uppercase",
			"\u017fuite/Product", "/Program Files/Suite/shared.conf", "\u017fuite",
		},
		{
			"nested shares parents with explicit contents that only match in uppercase",
			"Suite/Product", "/Program Files/\u017fuite/shared.conf", "Suite",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := exampleInfo()
			info.MSI.InstallDir = tc.installDir
			info.Contents = []*files.Content{
				{Source: "../testdata/fake", Destination: "/app.exe"},
				{Source: "../testdata/whatever.conf", Destination: tc.dest},
			}
			db := buildDB(t, info)
			installParent, _ := parentOf(t, db, "INSTALLFOLDER")
			comp := componentFor(t, db, "shared.conf")
			require.Equal(t, installParent, comp["Directory_"],
				"a file in the install folder's parent must reuse its Directory row")
			var parentDirs []string
			for _, r := range tableRows(t, db, "Directory") {
				if long := longName(r["DefaultDir"]); strings.EqualFold(long, tc.parent) {
					parentDirs = append(parentDirs, long)
				}
			}
			require.Equal(t, []string{tc.parent}, parentDirs,
				"the folder keeps the install_dir spelling and is declared once")
		})
	}

	t.Run("nested explicit subtree uses INSTALLFOLDER", func(t *testing.T) {
		info := exampleInfo()
		info.MSI.InstallDir = `My Company\My Application`
		info.Contents = []*files.Content{
			{Source: "../testdata/fake", Destination: "/Program Files/my company/my application/app.exe"},
		}
		db := buildDB(t, info)
		require.Equal(t, "INSTALLFOLDER", componentFor(t, db, "app.exe")["Directory_"])
	})

	t.Run("nested shares folders below a parent spelled two ways", func(t *testing.T) {
		info := exampleInfo()
		info.MSI.InstallDir = "\u017fuite/Product"
		info.Contents = []*files.Content{
			{Source: "../testdata/fake", Destination: "/Program Files/Suite/sub/app.exe"},
			{Source: "../testdata/whatever.conf", Destination: "/Program Files/\u017fuite/sub/shared.conf"},
		}
		db := buildDB(t, info)
		sub := componentFor(t, db, "app.exe")["Directory_"]
		require.Equal(t, sub, componentFor(t, db, "shared.conf")["Directory_"])
		installParent, _ := parentOf(t, db, "INSTALLFOLDER")
		parent, _ := parentOf(t, db, sub.(string))
		require.Equal(t, installParent, parent)
	})

	// Names can fold to the same spelling with different UTF-8 lengths: the
	// long s (U+017F) is two bytes and folds to "s". Others only match in
	// uppercase (dotless i, U+0131) or lowercase (dotted I, U+0130).
	for _, tc := range []struct{ name, installDir, dest string }{
		{"explicit subtree folds to a different byte length", "\u017fuite", "/Program Files/Suite/shared.conf"},
		{"nested explicit subtree folds to a different byte length", "Company/\u017fuite", "/Program Files/Company/Suite/shared.conf"},
		{"explicit subtree only matches by case folding", "Kit", "/Program Files/\u212Ait/shared.conf"},
		{"explicit subtree only matches in uppercase", "Ix", "/Program Files/\u0131x/shared.conf"},
		{"nested explicit subtree only matches in uppercase", "Company/Ix", "/Program Files/Company/\u0131x/shared.conf"},
		{"nested explicit subtree parent only matches in uppercase", "Ix/Product", "/Program Files/\u0131x/Product/shared.conf"},
		{"nested explicit subtree parent only matches in lowercase", "ix/Product", "/Program Files/\u0130x/Product/shared.conf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := exampleInfo()
			info.MSI.InstallDir = tc.installDir
			info.Contents = []*files.Content{
				{Source: "../testdata/fake", Destination: "/app.exe"},
				{Source: "../testdata/whatever.conf", Destination: tc.dest},
			}
			db := buildDB(t, info)
			require.Equal(t, "INSTALLFOLDER", componentFor(t, db, "shared.conf")["Directory_"])
		})
	}

	// A single folder is authored as is, so DefaultDir syntax keeps working:
	// "target:source", "short|long" and "." for the parent folder itself. A
	// one-letter target is not a drive.
	for _, dir := range []string{"App:Source", "X:Source", "APP~1|My App", ".", "App:.", ".:Source"} {
		for _, perUser := range []bool{false, true} {
			t.Run(fmt.Sprintf("single folder DefaultDir %s per user %t", dir, perUser), func(t *testing.T) {
				info := exampleInfo()
				info.MSI.PerUser = perUser
				info.MSI.InstallDir = dir
				info.Contents = []*files.Content{{Source: "../testdata/fake", Destination: "/app.exe"}}
				db := buildDB(t, info)
				row := rowWhere(t, tableRows(t, db, "Directory"), "Directory", "INSTALLFOLDER")
				require.Equal(t, dir, row["DefaultDir"])
				require.Equal(t, "INSTALLFOLDER", componentFor(t, db, "app.exe")["Directory_"])
			})
		}
	}
}

// TestContentDirectorySpelling pins the lookup for ordinary content folders:
// spellings that match in lowercase share the first one's directory. The
// Kelvin sign (U+212A) lowercases to "k" but is its own uppercase.
func TestContentDirectorySpelling(t *testing.T) {
	info := exampleInfo()
	info.MSI.InstallDir = "App"
	info.Contents = []*files.Content{
		{Source: "../testdata/fake", Destination: "/\u212Ait/a.exe"},
		{Source: "../testdata/fake", Destination: "/Kit/b.exe"},
	}
	db := buildDB(t, info)
	require.Equal(t, componentFor(t, db, "a.exe")["Directory_"], componentFor(t, db, "b.exe")["Directory_"])
}

// TestInstallDirDefaultSeparator proves a separator in the product name never
// turns into a nested install folder nobody asked for.
func TestInstallDirDefaultSeparator(t *testing.T) {
	for _, product := range []string{"TCP/IP Tool", `TCP\IP Tool`} {
		t.Run(product, func(t *testing.T) {
			info := exampleInfo()
			info.MSI.ProductName = product
			err := msi.Default.Package(info, io.Discard)
			require.ErrorContains(t, err, "msi.product_name")
			require.ErrorContains(t, err, "set msi.install_dir")

			info = exampleInfo()
			info.MSI.ProductName = product
			info.MSI.InstallDir = product
			row := rowWhere(t, tableRows(t, buildDB(t, info), "Directory"), "Directory", "INSTALLFOLDER")
			require.Equal(t, "IP Tool", longName(row["DefaultDir"]), "an explicit path still nests")
		})
	}
}

func TestInstallDirInvalid(t *testing.T) {
	for _, dir := range []string{
		`\`, "//", `Company\..\MyApp`, `.\MyApp`,
		`C:\Apps\MyApp`, "C:/Apps/MyApp", `C:\`,
		`\Company\MyApp`, "/Company/MyApp", `\MyApp`, "/MyApp",
		`\\server\share\MyApp`, "//server/share/MyApp",
		`Company:Source\MyApp`, `Company\MyApp:Source`,
		`COMPAN~1|My Company\MyApp`, `Company\MYAPP~1|My App`,
	} {
		t.Run(dir, func(t *testing.T) {
			info := exampleInfo()
			info.MSI.InstallDir = dir
			err := msi.Default.Package(info, io.Discard)
			require.ErrorContains(t, err, "msi.install_dir")
		})
	}
}

// TestInstallDirEscapeWarning covers paths in double-quoted YAML, which reads
// `\P`, `\N`, `\L` and `\_` as characters that Windows allows in a folder name.
func TestInstallDirEscapeWarning(t *testing.T) {
	for _, tc := range []struct {
		dir  string
		warn bool
	}{
		{"Company\u2029roduct", true},
		{"Company\u0085ame", true},
		{"Company\u2028auncher", true},
		{"Company\u00a0App", true},
		{"Company\\Sub\u2029roduct", true},
		{`Company\Product`, false},
		{"My Application", false},
		{"\u30a2\u30d7\u30ea\u3000App", false},
	} {
		t.Run(fmt.Sprintf("%+q", tc.dir), func(t *testing.T) {
			logs := captureLogs(t)
			info := exampleInfo()
			info.MSI.InstallDir = tc.dir
			info.Contents = []*files.Content{{Source: "../testdata/fake", Destination: "/app.exe"}}
			row := rowWhere(t, tableRows(t, buildDB(t, info), "Directory"), "Directory", "INSTALLFOLDER")
			require.Equal(t, tc.dir[strings.LastIndex(tc.dir, `\`)+1:], longName(row["DefaultDir"]))
			if tc.warn {
				require.Contains(t, logs.String(), "use single quotes")
			} else {
				require.Empty(t, logs.String())
			}
		})
	}
}

func TestUnicodeMetadata(t *testing.T) {
	for _, tc := range []struct {
		name, product, manufacturer string
	}{
		{"accented", "Café", "Müller GmbH"},
		{"Japanese", "アプリ", "日本株式会社"},
		{"Cyrillic", "Приложение", "Компания"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := exampleInfo()
			info.MSI.ProductName = tc.product
			info.MSI.Manufacturer = "" // exercise the shared vendor fallback
			info.Vendor = tc.manufacturer
			db := buildDB(t, info)
			require.Equal(t, tc.product, property(t, db, "ProductName"))
			require.Equal(t, tc.manufacturer, property(t, db, "Manufacturer"))
			require.Equal(t, tc.product, db.Summary().Subject())
			require.Equal(t, tc.manufacturer, db.Summary().Author())
		})
	}
	for _, field := range []string{"product", "manufacturer"} {
		t.Run("unrepresentable "+field, func(t *testing.T) {
			info := exampleInfo()
			if field == "product" {
				info.MSI.ProductName = "App 😀"
			} else {
				info.MSI.Manufacturer = "Company 😀"
			}
			var buf bytes.Buffer
			err := msi.Default.Package(info, &buf)
			require.ErrorContains(t, err, "summary metadata cannot be represented losslessly")
			require.Zero(t, buf.Len(), "unsupported names must fail before writing output")
		})
	}
}

// TestPerUserValidation proves a per-user package cannot claim per-machine
// resources it could not create without elevation.
func TestPerUserValidation(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(*nfpm.Info)
		expect string
	}{
		{
			name:   "program files destination",
			mutate: func(*nfpm.Info) {},
			expect: "per-machine location",
		},
		{
			name: "system32 destination",
			mutate: func(info *nfpm.Info) {
				info.Contents = []*files.Content{{Source: "../testdata/fake", Destination: "/Windows/System32/x.dll"}}
			},
			expect: "per-machine location",
		},
		{
			name: "HKLM registry",
			mutate: func(info *nfpm.Info) {
				info.Contents = []*files.Content{{Source: "../testdata/fake", Destination: "/app.exe"}}
				info.MSI.Registry = []nfpm.MSIRegistry{{Root: "hklm", Key: `Software\X`, Name: "a", Value: "b"}}
			},
			expect: "HKLM requires a per-machine install",
		},
		{
			name: "service",
			mutate: func(info *nfpm.Info) {
				info.Contents = []*files.Content{{Source: "../testdata/fake", Destination: "/svc.exe"}}
				info.MSI.Services = []nfpm.MSIService{{Name: "Svc", Executable: "/svc.exe"}}
			},
			expect: "Windows services require a per-machine install",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			info := exampleInfo()
			info.MSI.PerUser = true
			tt.mutate(info)
			err := msi.Default.Package(info, io.Discard)
			require.Error(t, err)
			require.Contains(t, err.Error(), tt.expect)
		})
	}

	t.Run("HKCU registry is fine", func(t *testing.T) {
		info := exampleInfo()
		info.MSI.PerUser = true
		info.Contents = []*files.Content{{Source: "../testdata/fake", Destination: "/app.exe"}}
		info.MSI.Registry = []nfpm.MSIRegistry{{Root: "HKCU", Key: `Software\X`, Name: "a", Value: "b"}}
		buildDB(t, info)
	})
}

// TestManufacturerFallback proves an MSI builds without any msi-specific
// manufacturer: the root vendor is embedded instead.
func TestManufacturerFallback(t *testing.T) {
	info := exampleInfo()
	info.MSI.Manufacturer = ""
	require.Equal(t, "TestCo", property(t, buildDB(t, info), "Manufacturer"))
}

func TestManufacturerFromQuotedMaintainer(t *testing.T) {
	info := exampleInfo()
	info.MSI.Manufacturer = ""
	info.Vendor = ""
	info.Maintainer = `"Jane <Ops>" <jane@example.com>`
	require.Equal(t, "Jane <Ops>", property(t, buildDB(t, info), "Manufacturer"))
}

func TestNoManufacturer(t *testing.T) {
	info := exampleInfo()
	info.MSI.Manufacturer = ""
	info.Vendor = ""
	info.Maintainer = ""
	var buf bytes.Buffer
	err := msi.Default.Package(info, &buf)
	require.Error(t, err)
	require.Contains(t, err.Error(), "msi.manufacturer, vendor, or maintainer")
}

func TestManufacturerDefaults(t *testing.T) {
	tests := []struct {
		name         string
		vendor       string
		maintainer   string
		manufacturer string
		want         string
	}{
		{"explicit wins", "TestCo", "Jane Doe <jane@example.com>", "Explicit Co", "Explicit Co"},
		{"vendor", "TestCo", "Jane Doe <jane@example.com>", "", "TestCo"},
		{"maintainer email stripped", "", "Jane Doe <jane@example.com>", "", "Jane Doe"},
		{"maintainer without email", "", "Jane Doe", "", "Jane Doe"},
		{"quoted maintainer", "", `"Jane Doe" <jane@example.com>`, "", "Jane Doe"},
		{"quoted angle brackets", "", `"Jane <Ops>" <jane@example.com>`, "", "Jane <Ops>"},
		{"all empty", "", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info := exampleInfo()
			info.Vendor = tt.vendor
			info.Maintainer = tt.maintainer
			info.MSI.Manufacturer = tt.manufacturer
			msi.Default.SetPackagerDefaults(info)
			require.Equal(t, tt.want, info.MSI.Manufacturer)
		})
	}
}

func TestInvalidProductCode(t *testing.T) {
	for _, code := range []string{
		"not-a-guid",                              // no braces
		"{not-a-guid}",                            // braced but not hex {8-4-4-4-12}
		"{12345678-1234-1234-1234-123456789AB}",   // node too short
		"{12345678-1234-1234-1234-123456789ABCD}", // node too long
		"{12345678-1234-1234-1234-123456789ABG}",  // non-hex digit
		"12345678-1234-1234-1234-123456789ABC",    // missing braces
	} {
		t.Run(code, func(t *testing.T) {
			info := exampleInfo()
			info.MSI.ProductCode = code
			var buf bytes.Buffer
			err := msi.Default.Package(info, &buf)
			require.Error(t, err)
			require.Contains(t, err.Error(), "product_code")
		})
	}
}

func TestExplicitGUIDs(t *testing.T) {
	info := exampleInfo()
	info.MSI.ProductCode = "{12345678-1234-1234-1234-123456789ABC}"
	info.MSI.UpgradeCode = "{ABCDEF01-2345-6789-ABCD-EF0123456789}"
	db := buildDB(t, info)
	require.Equal(t, "{12345678-1234-1234-1234-123456789ABC}", property(t, db, "ProductCode"))
	require.Equal(t, "{ABCDEF01-2345-6789-ABCD-EF0123456789}", property(t, db, "UpgradeCode"))
}

// TestLowercaseGUIDs proves that a canonical but lowercase GUID is accepted:
// validation is case-insensitive and the codes are normalized to uppercase
// before go-msi (which requires uppercase) sees them.
func TestLowercaseGUIDs(t *testing.T) {
	info := exampleInfo()
	info.MSI.ProductCode = "{12345678-1234-1234-1234-123456789abc}"
	info.MSI.UpgradeCode = "{abcdef01-2345-6789-abcd-ef0123456789}"
	db := buildDB(t, info)
	require.Equal(t, "{12345678-1234-1234-1234-123456789ABC}", property(t, db, "ProductCode"))
	require.Equal(t, "{ABCDEF01-2345-6789-ABCD-EF0123456789}", property(t, db, "UpgradeCode"))
}

// TestDerivedCodes guards against shipping an MSI without a ProductCode
// (msiexec fails such installs with error 1605) and pins the derivation
// contract: the codes of packages already installed on users' machines are
// derived from these seeds, so they must never change by accident.
func TestDerivedCodes(t *testing.T) {
	info := exampleInfo()
	require.Empty(t, info.MSI.ProductCode)
	require.Empty(t, info.MSI.UpgradeCode)

	var buf bytes.Buffer
	require.NoError(t, msi.Default.Package(info, &buf))
	db := openDB(t, buf.Bytes())

	require.Equal(t, goldenUpgradeCode, property(t, db, "UpgradeCode"))
	require.NotEmpty(t, property(t, db, "ProductCode"))
	require.NotEqual(t, property(t, db, "ProductCode"), property(t, db, "UpgradeCode"))

	comp := componentFor(t, db, "app.exe")
	require.Equal(t, goldenComponentGUID, comp["ComponentId"])

	// Derivation must be reproducible.
	var buf2 bytes.Buffer
	require.NoError(t, msi.Default.Package(exampleInfo(), &buf2))
	require.Equal(t, buf.Bytes(), buf2.Bytes(), "builds with identical input must be reproducible")
}

// TestComponentGUIDsStableAcrossReleases is the Windows Installer component
// rule: the same resource at the same path keeps its component GUID in every
// release. Without it, uninstalling an older release removes the files of a
// newer one.
func TestComponentGUIDsStableAcrossReleases(t *testing.T) {
	v1 := exampleInfo()
	v1.Version = "1.0.0"
	v2 := exampleInfo()
	v2.Version = "1.1.0"
	v2.MSI.Registry = []nfpm.MSIRegistry{{Root: "HKLM", Key: `Software\TestCo\TestApp`, Name: "InstallPath", Value: "x"}}
	v1.MSI.Registry = v2.MSI.Registry

	db1, db2 := buildDB(t, v1), buildDB(t, v2)
	require.NotEqual(t, property(t, db1, "ProductCode"), property(t, db2, "ProductCode"),
		"every release needs its own ProductCode")
	require.Equal(t, property(t, db1, "UpgradeCode"), property(t, db2, "UpgradeCode"))
	require.Equal(t, componentGUIDs(t, db1), componentGUIDs(t, db2),
		"component GUIDs must not change between releases")
}

// TestComponentGUIDsDifferPerArch proves x86 and x64 builds sharing a pinned
// upgrade code still get distinct component GUIDs: they install different
// resources (different files, different registry views).
func TestComponentGUIDsDifferPerArch(t *testing.T) {
	x64 := exampleInfo()
	x64.MSI.UpgradeCode = "{ABCDEF01-2345-6789-ABCD-EF0123456789}"
	x86 := exampleInfo()
	x86.Arch = "386"
	x86.MSI.UpgradeCode = x64.MSI.UpgradeCode

	g64, g86 := componentGUIDs(t, buildDB(t, x64)), componentGUIDs(t, buildDB(t, x86))
	require.Len(t, g86, len(g64))
	for id, guid := range g64 {
		require.NotEqual(t, guid, g86[id], "component %s must not share a GUID across architectures", id)
	}
}

func TestShortcut(t *testing.T) {
	info := exampleInfo()
	info.MSI.Shortcuts = []nfpm.MSIShortcut{
		{
			Name:        "Test App",
			Target:      "/Program Files/TestApp/app.exe",
			Description: "Launch Test App",
		},
	}
	db := buildDB(t, info)

	rows := tableRows(t, db, "Shortcut")
	require.Len(t, rows, 1)
	require.Equal(t, "Test App", longName(rows[0]["Name"]))
	require.Contains(t, rows[0]["Name"], "|", "a name with a space needs the short|long form")
	require.Equal(t, "ProgramMenuFolder", rows[0]["Directory_"], "defaults to the Start menu")
	require.Equal(t, "Launch Test App", rows[0]["Description"])
	require.Equal(t, "MainFeature", rows[0]["Target"], "advertised shortcuts target the feature")
	require.Equal(t, componentFor(t, db, "app.exe")["Component"], rows[0]["Component_"])
}

func TestShortcutTargetNotInContents(t *testing.T) {
	info := exampleInfo()
	info.MSI.Shortcuts = []nfpm.MSIShortcut{
		{Name: "Test App", Target: "/Program Files/TestApp/missing.exe"},
	}
	var buf bytes.Buffer
	err := msi.Default.Package(info, &buf)
	require.Error(t, err)
	require.Contains(t, err.Error(), "does not match any contents destination")
}

func TestShortcutInvalidDirectory(t *testing.T) {
	info := exampleInfo()
	info.MSI.Shortcuts = []nfpm.MSIShortcut{
		{Name: "Test App", Target: "/Program Files/TestApp/app.exe", Directory: "NotARealFolder"},
	}
	err := msi.Default.Package(info, io.Discard)
	require.Error(t, err)
	require.Contains(t, err.Error(), `msi.shortcuts[0].directory "NotARealFolder"`)
}

// TestShortcutOptionalFields exercises the optional shortcut fields, including
// an icon, which adds an Icon row to the package.
func TestShortcutOptionalFields(t *testing.T) {
	info := exampleInfo()
	source := filepath.Join(t.TempDir(), "app.exe")
	cmd := exec.Command("go", "build", "-o", source, "../testdata/acceptance/testapp/")
	cmd.Env = append(cmd.Environ(), "GOOS=windows", "GOARCH=amd64")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	info.Contents[0].Source = source
	info.MSI.FileVersions = map[string]string{info.Contents[0].Destination: ""}
	t.Run("PE without icon resources", func(t *testing.T) {
		noIcons := exampleInfo()
		noIcons.MSI.Shortcuts = []nfpm.MSIShortcut{{Name: "App", Target: noIcons.Contents[0].Destination, Icon: source}}
		require.ErrorContains(t, msi.Default.Package(noIcons, io.Discard), "PE image containing icon resources")
	})
	info.MSI.Shortcuts = []nfpm.MSIShortcut{
		{
			Name:        "Test App",
			Target:      "/Program Files/TestApp/app.exe",
			Directory:   "DesktopFolder",
			Description: "Launch Test App",
			Arguments:   "--verbose",
			Icon:        "../testdata/msi/icon.dll",
		},
	}
	db := buildDB(t, info)
	rows := tableRows(t, db, "Shortcut")
	require.Len(t, rows, 1)
	require.Equal(t, "DesktopFolder", rows[0]["Directory_"])
	require.Equal(t, "--verbose", rows[0]["Arguments"])
	icons := tableRows(t, db, "Icon")
	require.Len(t, icons, 1)
	require.Equal(t, icons[0]["Name"], rows[0]["Icon_"])
	require.Equal(t, ".exe", filepath.Ext(icons[0]["Name"].(string)))
	payload := icons[0]["Data"].([]byte)
	image, err := pe.NewFile(bytes.NewReader(payload))
	require.NoError(t, err, "advertised icons must contain a PE image")
	defer image.Close()
	require.NotNil(t, image.Section(".rsrc"), "the icon image must contain resources")
	want, err := os.ReadFile("../testdata/msi/icon.dll")
	require.NoError(t, err)
	require.Equal(t, want, payload)
}

func TestShortcutSharedIcon(t *testing.T) {
	for _, extension := range []string{".exe", ".dll"} {
		t.Run(extension, func(t *testing.T) {
			info := exampleInfo()
			info.Contents = append(info.Contents, &files.Content{
				Source: "../testdata/fake", Destination: "/App/other" + extension,
			})
			info.MSI.Shortcuts = []nfpm.MSIShortcut{
				{Name: "Start", Target: info.Contents[0].Destination, Icon: "../testdata/msi/icon.dll"},
				{Name: "Desktop", Target: info.Contents[0].Destination, Directory: "DesktopFolder", Icon: "../testdata/msi/icon.dll"},
				{Name: "Other", Target: "/App/other" + extension, Icon: "../testdata/msi/icon.dll"},
			}
			db := buildDB(t, info)
			shortcuts := tableRows(t, db, "Shortcut")
			require.Len(t, shortcuts, 3)
			start := rowWhere(t, shortcuts, "Directory_", "ProgramMenuFolder")
			desktop := rowWhere(t, shortcuts, "Directory_", "DesktopFolder")
			require.Equal(t, start["Icon_"], desktop["Icon_"])
			icons := tableRows(t, db, "Icon")
			if extension == ".exe" {
				require.Len(t, icons, 1, "reuse the icon for all executable targets")
			} else {
				require.Len(t, icons, 2, "different target extensions require different Icon rows")
			}
			for _, shortcut := range shortcuts {
				component := rowWhere(t, tableRows(t, db, "Component"), "Component", shortcut["Component_"])
				file := rowWhere(t, tableRows(t, db, "File"), "File", component["KeyPath"])
				require.Equal(t, filepath.Ext(longName(file["FileName"])), filepath.Ext(shortcut["Icon_"].(string)))
			}
		})
	}
}

func TestShortcutRejectsNonPEIcon(t *testing.T) {
	rawICO := filepath.Join(t.TempDir(), "raw.ico")
	// An ICO header must not be accepted simply by renaming it to .exe.
	require.NoError(t, os.WriteFile(rawICO, []byte{0, 0, 1, 0, 1, 0}, 0o600))
	renamedICO := filepath.Join(t.TempDir(), "raw.exe")
	require.NoError(t, os.WriteFile(renamedICO, []byte{0, 0, 1, 0, 1, 0}, 0o600))
	for _, icon := range []string{"../testdata/fake", rawICO, renamedICO} {
		t.Run(icon, func(t *testing.T) {
			info := exampleInfo()
			info.MSI.Shortcuts = []nfpm.MSIShortcut{{Name: "App", Target: info.Contents[0].Destination, Icon: icon}}
			err := msi.Default.Package(info, io.Discard)
			require.Error(t, err)
			require.Contains(t, err.Error(), "PE image containing icon resources")
		})
	}
}

func TestShortcutMalformedIconResources(t *testing.T) {
	fixture, err := os.ReadFile("../testdata/msi/icon.dll")
	require.NoError(t, err)
	image, err := pe.NewFile(bytes.NewReader(fixture))
	require.NoError(t, err)
	defer image.Close()
	resource := int(image.Section(".rsrc").Offset)
	for _, tc := range []struct {
		name   string
		mutate func([]byte) []byte
		want   string
	}{
		{
			name:   "truncated resource header",
			mutate: func(data []byte) []byte { return data[:resource+8] },
			want:   "reading icon resource directory",
		},
		{
			name:   "truncated resource entries",
			mutate: func(data []byte) []byte { return data[:resource+16] },
			want:   "reading icon resource entries",
		},
		{
			name: "entry count exceeds resource size",
			mutate: func(data []byte) []byte {
				binary.LittleEndian.PutUint16(data[resource+14:], 65535)
				return data
			},
			want: "PE image containing icon resources",
		},
		{
			name: "subdirectory outside resource range",
			mutate: func(data []byte) []byte {
				binary.LittleEndian.PutUint32(data[resource+20:], 0xffffffff)
				return data
			},
			want: "PE image containing icon resources",
		},
		{
			name: "missing group icon",
			mutate: func(data []byte) []byte {
				binary.LittleEndian.PutUint32(data[resource+24:], 16) // RT_VERSION instead of RT_GROUP_ICON
				return data
			},
			want: "PE image containing icon resources",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filename := filepath.Join(t.TempDir(), "broken.dll")
			require.NoError(t, os.WriteFile(filename, tc.mutate(bytes.Clone(fixture)), 0o600))
			info := exampleInfo()
			info.MSI.Shortcuts = []nfpm.MSIShortcut{{Name: "App", Target: info.Contents[0].Destination, Icon: filename}}
			require.ErrorContains(t, msi.Default.Package(info, io.Discard), tc.want)
		})
	}
}

func TestShortcutIconRequiresTargetExtension(t *testing.T) {
	info := exampleInfo()
	info.Contents[0].Destination = "/App/run"
	info.MSI.Shortcuts = []nfpm.MSIShortcut{{Name: "App", Target: "/app/RUN", Icon: "../testdata/msi/icon.dll"}}
	require.ErrorContains(t, msi.Default.Package(info, io.Discard), "requires a target file extension")
}

func TestShortcutMissingIcon(t *testing.T) {
	info := exampleInfo()
	info.MSI.Shortcuts = []nfpm.MSIShortcut{
		{
			Name:   "Test App",
			Target: "/Program Files/TestApp/app.exe",
			Icon:   "/does/not/exist.ico",
		},
	}
	err := msi.Default.Package(info, io.Discard)
	require.Error(t, err)
	require.Contains(t, err.Error(), "shortcut icon")
}

func withService(svc nfpm.MSIService) *nfpm.Info {
	info := exampleInfo()
	info.Contents = append(info.Contents, &files.Content{
		Source:      "../testdata/fake",
		Destination: "/Program Files/TestApp/svc.exe",
	})
	svc.Executable = "/Program Files/TestApp/svc.exe"
	info.MSI.Services = []nfpm.MSIService{svc}
	return info
}

// TestService proves a service is registered on the executable's component and
// controlled on both install and uninstall: stopped before its files are
// touched, started when asked, and stopped and deleted on removal.
func TestService(t *testing.T) {
	db := buildDB(t, withService(nfpm.MSIService{
		Name:         "TestSvc",
		DisplayName:  "Test Service",
		Description:  "A test service",
		StartType:    "auto",
		Account:      "NT AUTHORITY\\LocalService",
		Arguments:    "--serve",
		Dependencies: []string{"Tcpip", "Dnscache"},
		Start:        true,
	}))

	comp := componentFor(t, db, "svc.exe")
	installs := tableRows(t, db, "ServiceInstall")
	require.Len(t, installs, 1)
	si := installs[0]
	require.Equal(t, "TestSvc", si["Name"])
	require.Equal(t, "Test Service", si["DisplayName"])
	require.Equal(t, "A test service", si["Description"])
	require.Equal(t, int32(2), si["StartType"], "auto start")
	require.Equal(t, "NT AUTHORITY\\LocalService", si["StartName"])
	require.Equal(t, "--serve", si["Arguments"])
	require.Contains(t, si["Dependencies"], "Tcpip")
	require.Equal(t, comp["Component"], si["Component_"])

	controls := tableRows(t, db, "ServiceControl")
	require.Len(t, controls, 1)
	events := controls[0]["Event"].(int16)
	require.Equal(t, serviceEventStop|serviceEventStart|serviceEventUninstallStop|serviceEventUninstallDelete, events)
	require.Equal(t, comp["Component"], controls[0]["Component_"])
}

// TestServiceNoStart proves the service is still stopped on install and
// stopped and deleted on uninstall when it should not be started.
func TestServiceNoStart(t *testing.T) {
	db := buildDB(t, withService(nfpm.MSIService{Name: "TestSvc", StartType: "demand"}))
	controls := tableRows(t, db, "ServiceControl")
	require.Len(t, controls, 1)
	events := controls[0]["Event"].(int16)
	require.Equal(t, serviceEventStop|serviceEventUninstallStop|serviceEventUninstallDelete, events)
	require.Equal(t, int32(3), tableRows(t, db, "ServiceInstall")[0]["StartType"], "demand start")
}

func TestServiceTargetNotInContents(t *testing.T) {
	info := exampleInfo()
	info.MSI.Services = []nfpm.MSIService{
		{Name: "TestSvc", Executable: "/Program Files/TestApp/missing.exe", StartType: "demand"},
	}
	var buf bytes.Buffer
	err := msi.Default.Package(info, &buf)
	require.Error(t, err)
	require.Contains(t, err.Error(), "does not match any contents destination")
}

func TestServiceInvalidStartType(t *testing.T) {
	// boot and system are driver-only start types; the ServiceInstall table
	// always emits Win32 own-process services, for which CreateService rejects
	// them, so they must not be accepted.
	for _, startType := range []string{"bogus", "boot", "system"} {
		t.Run(startType, func(t *testing.T) {
			info := exampleInfo()
			info.MSI.Services = []nfpm.MSIService{
				{Name: "TestSvc", Executable: "/Program Files/TestApp/app.exe", StartType: startType},
			}
			var buf bytes.Buffer
			err := msi.Default.Package(info, &buf)
			require.Error(t, err)
			require.Contains(t, err.Error(), "start_type")
		})
	}
}

func TestServiceValidStartTypes(t *testing.T) {
	for startType, want := range map[string]int32{"auto": 2, "demand": 3, "disabled": 4, "AUTO": 2} {
		t.Run(startType, func(t *testing.T) {
			info := exampleInfo()
			info.MSI.Services = []nfpm.MSIService{
				{Name: "TestSvc", Executable: "/Program Files/TestApp/app.exe", StartType: startType},
			}
			db := buildDB(t, info)
			require.Equal(t, want, tableRows(t, db, "ServiceInstall")[0]["StartType"])
		})
	}
}

// TestRegistry proves registry values are written from their own components,
// keyed by the value (with the RegistryKeyPath attribute Windows Installer
// needs to read the KeyPath as a Registry row rather than a File row), with a
// GUID that survives releases.
func TestRegistry(t *testing.T) {
	info := exampleInfo()
	info.MSI.Registry = []nfpm.MSIRegistry{
		{Root: "HKLM", Key: `Software\TestCo\TestApp`, Name: "InstallPath", Value: "C:\\TestApp"},
		{Root: "hkcu", Key: `Software\TestCo\TestApp`, Name: "Enabled", Value: "1"},
	}
	db := buildDB(t, info)

	regs := tableRows(t, db, "Registry")
	require.Len(t, regs, 3)
	hklm := rowWhere(t, regs, "Name", "InstallPath")
	require.Equal(t, int16(2), hklm["Root"], "HKLM")
	require.Equal(t, `Software\TestCo\TestApp`, hklm["Key"])
	require.Equal(t, "C:\\TestApp", hklm["Value"])
	hkcu := rowWhere(t, regs, "Name", "Enabled")
	require.Equal(t, int16(1), hkcu["Root"], "HKCU, case-insensitively")

	comps := tableRows(t, db, "Component")
	for _, reg := range regs {
		comp := rowWhere(t, comps, "Component", reg["Component_"])
		require.Equal(t, reg["Registry"], comp["KeyPath"], "the value is the component's key path")
		attrs := comp["Attributes"].(int16)
		require.NotZero(t, attrs&attrRegistryKeyPath, "KeyPath must be flagged as a registry key path")
		if reg["Component_"] != "NfpmInstallLocation" {
			require.NotZero(t, attrs&attr64bit, "user registry rows of a 64-bit package bypass WOW6432Node")
			require.Equal(t, "INSTALLFOLDER", comp["Directory_"])
		}
	}
	require.Equal(t, goldenRegistryGUID, rowWhere(t, comps, "Component", hklm["Component_"])["ComponentId"])
}

func TestRegistryInvalidRoot(t *testing.T) {
	info := exampleInfo()
	info.MSI.Registry = []nfpm.MSIRegistry{
		{Root: "HKXX", Key: `Software\TestCo`, Name: "x", Value: "y"},
	}
	var buf bytes.Buffer
	err := msi.Default.Package(info, &buf)
	require.Error(t, err)
	require.Contains(t, err.Error(), "root")
}

// upgradeRows returns the Upgrade rows split into the remove-older row and the
// detect-newer (downgrade block) row, either of which may be nil.
func upgradeRows(t *testing.T, db gomsi.Database) (remove, detectNewer gomsi.Row) {
	t.Helper()
	for _, r := range tableRows(t, db, "Upgrade") {
		require.Equal(t, property(t, db, "UpgradeCode"), r["UpgradeCode"])
		switch r["ActionProperty"] {
		case "WIX_DOWNGRADE_DETECTED":
			detectNewer = r
		case "WIX_UPGRADE_DETECTED":
			remove = r
		}
	}
	return remove, detectNewer
}

// TestMajorUpgradeDefault proves a default configuration replaces older
// installs and blocks downgrades: the Upgrade table finds related products,
// RemoveExistingProducts removes them, and a newer install is refused.
func TestMajorUpgradeDefault(t *testing.T) {
	db := buildDB(t, exampleInfo())
	for _, table := range []string{"InstallExecuteSequence", "InstallUISequence"} {
		rows := tableRows(t, db, table)
		detect := rowWhere(t, rows, "Action", "FindRelatedProducts")
		conditions := rowWhere(t, rows, "Action", "LaunchConditions")
		require.Less(t, detect["Sequence"].(int16), conditions["Sequence"].(int16),
			"%s must detect newer products before checking the downgrade condition", table)
	}

	remove, detectNewer := upgradeRows(t, db)
	require.NotNil(t, remove, "older versions must be detected for removal")
	require.NotNil(t, detectNewer, "newer versions must be detected to block downgrades")
	require.Equal(t, "1.2.3", remove["VersionMax"])
	require.NotZero(t, remove["Attributes"].(int32)&upgradeMigrateFeatures)
	require.Zero(t, remove["Attributes"].(int32)&upgradeVersionMaxInclusive, "the same version is not an upgrade by default")
	require.Equal(t, "1.2.3", detectNewer["VersionMin"])

	seq := tableRows(t, db, "InstallExecuteSequence")
	rep := rowWhere(t, seq, "Action", "RemoveExistingProducts")
	files := rowWhere(t, seq, "Action", "InstallFiles")
	require.Less(t, rep["Sequence"].(int16), files["Sequence"].(int16),
		"the old product is removed before the new files land")

	conditions := tableRows(t, db, "LaunchCondition")
	require.Len(t, conditions, 2)
	condition := rowWhere(t, conditions, "Condition", "NOT WIX_DOWNGRADE_DETECTED")
	require.Contains(t, condition["Description"], "newer version")
}

func TestMajorUpgradeOptions(t *testing.T) {
	t.Run("downgrade message", func(t *testing.T) {
		info := exampleInfo()
		info.MSI.Upgrade.DowngradeErrorMessage = "A newer version of TestApp is already installed."
		db := buildDB(t, info)
		conditions := tableRows(t, db, "LaunchCondition")
		require.Len(t, conditions, 2)
		require.Equal(t, "A newer version of TestApp is already installed.", rowWhere(t, conditions, "Condition", "NOT WIX_DOWNGRADE_DETECTED")["Description"])
	})

	t.Run("allow downgrades", func(t *testing.T) {
		info := exampleInfo()
		info.MSI.Upgrade.AllowDowngrades = true
		db := buildDB(t, info)
		remove, detectNewer := upgradeRows(t, db)
		require.NotNil(t, remove)
		require.Nil(t, detectNewer, "no downgrade detection")
		require.Len(t, tableRows(t, db, "LaunchCondition"), 1, "equal-version protection remains active")
		newer := rowWhere(t, tableRows(t, db, "Upgrade"), "ActionProperty", "NFPM_NEWER_PRODUCTS")
		require.Equal(t, "1.2.3", newer["VersionMin"])
		require.Empty(t, newer["VersionMax"], "newer products must be in the removal range")
		require.Equal(t, upgradeMigrateFeatures, newer["Attributes"], "remove strictly newer versions")
		require.Equal(t, "1.2.3", remove["VersionMax"])
		require.Empty(t, remove["VersionMin"])
		require.Zero(t, remove["Attributes"].(int32)&upgradeVersionMaxInclusive)
		require.Contains(t, property(t, db, "SecureCustomProperties"), "NFPM_NEWER_PRODUCTS")
		require.Len(t, tableRows(t, db, "Upgrade"), 3)
	})

	t.Run("allow same version", func(t *testing.T) {
		info := exampleInfo()
		info.MSI.Upgrade.AllowSameVersion = true
		db := buildDB(t, info)
		remove, _ := upgradeRows(t, db)
		require.NotZero(t, remove["Attributes"].(int32)&upgradeVersionMaxInclusive,
			"an equal version must be in the removed range")
	})

	t.Run("allow downgrades and same version", func(t *testing.T) {
		info := exampleInfo()
		info.MSI.Upgrade.AllowDowngrades = true
		info.MSI.Upgrade.AllowSameVersion = true
		db := buildDB(t, info)
		remove, detectNewer := upgradeRows(t, db)
		require.Nil(t, detectNewer)
		require.NotZero(t, remove["Attributes"].(int32)&upgradeVersionMaxInclusive)
		newer := rowWhere(t, tableRows(t, db, "Upgrade"), "ActionProperty", "NFPM_NEWER_PRODUCTS")
		require.Equal(t, upgradeMigrateFeatures, newer["Attributes"])
	})
}

// TestLicenseContent proves a shared contents entry of type license is both
// installed as a file and used as the install-UI license text.
func TestLicenseContent(t *testing.T) {
	dir := t.TempDir()
	license := filepath.Join(dir, "LICENSE.txt")
	require.NoError(t, os.WriteFile(license, []byte("Test license text"), 0o600))

	info := exampleInfo()
	info.MSI.MinimalUI = true
	info.Contents = append(info.Contents, &files.Content{
		Source:      license,
		Destination: "/Program Files/TestApp/LICENSE.txt",
		Type:        files.TypeRPMLicense,
	})
	db := buildDB(t, info)

	componentFor(t, db, "LICENSE.txt")
	var shown bool
	for _, c := range tableRows(t, db, "Control") {
		if text, _ := c["Text"].(string); strings.Contains(text, "Test license text") {
			shown = true
		}
	}
	require.True(t, shown, "license text must be shown by the install UI")
}

func TestMinimalUIOff(t *testing.T) {
	db := buildDB(t, exampleInfo())
	require.False(t, hasTable(db, "Dialog"), "no UI unless asked for")
}

func TestMissingLicenseFile(t *testing.T) {
	info := exampleInfo()
	info.Contents = append(info.Contents, &files.Content{
		Source:      "/does/not/exist/LICENSE.txt",
		Destination: "/Program Files/TestApp/LICENSE.txt",
		Type:        files.TypeRPMLicense,
	})
	var buf bytes.Buffer
	err := msi.Default.Package(info, &buf)
	require.Error(t, err)
}

func TestSetPackagerDefaults(t *testing.T) {
	info := &nfpm.Info{
		Name: "MyApp",
		Overridables: nfpm.Overridables{
			MSI: nfpm.MSI{
				Manufacturer: "Co",
				Services:     []nfpm.MSIService{{Name: "S", Executable: "x"}},
				Shortcuts:    []nfpm.MSIShortcut{{Name: "S", Target: "x"}},
			},
		},
	}
	msi.Default.SetPackagerDefaults(info)

	require.Equal(t, "MyApp", info.MSI.ProductName)
	require.Equal(t, "Co", info.MSI.Manufacturer)
	require.Equal(t, "MyApp", info.MSI.InstallDir)
	require.False(t, info.MSI.PerUser)
	require.Equal(t, "demand", info.MSI.Services[0].StartType)
	require.Equal(t, "ProgramMenuFolder", info.MSI.Shortcuts[0].Directory)
}

// TestRootFieldProperties proves shared root metadata lands in the standard
// ARP property rows.
func TestRootFieldProperties(t *testing.T) {
	db := buildDB(t, exampleInfo())
	require.Equal(t, "Test application", property(t, db, "ARPCOMMENTS"))
	require.Equal(t, "https://example.com", property(t, db, "ARPURLINFOABOUT"))
}

func TestRootFieldPropertiesUserOverride(t *testing.T) {
	info := exampleInfo()
	info.MSI.Properties = map[string]string{"ARPCOMMENTS": "custom comment", "MYPROP": "value"}
	db := buildDB(t, info)
	require.Equal(t, "custom comment", property(t, db, "ARPCOMMENTS"),
		"root description must not override the user-provided property")
	require.Equal(t, "value", property(t, db, "MYPROP"))
}

// TestReservedProperties proves the properties nfpm derives from its own
// fields cannot be set through msi.properties (they would duplicate the
// Property primary key).
func TestReservedProperties(t *testing.T) {
	for key, field := range map[string]string{
		"ProductName":    "msi.product_name",
		"ProductVersion": "msi.version",
		"Manufacturer":   "msi.manufacturer",
		"ProductCode":    "msi.product_code",
		"UpgradeCode":    "msi.upgrade_code",
		"ALLUSERS":       "msi.per_user",
	} {
		t.Run(key, func(t *testing.T) {
			info := exampleInfo()
			info.MSI.Properties = map[string]string{key: "x"}
			err := msi.Default.Package(info, io.Discard)
			require.Error(t, err)
			require.Contains(t, err.Error(), `msi.properties["`+key+`"]`)
			require.Contains(t, err.Error(), field)
		})
	}

	t.Run("ProductLanguage", func(t *testing.T) {
		info := exampleInfo()
		info.MSI.Properties = map[string]string{"ProductLanguage": "1031"}
		err := msi.Default.Package(info, io.Discard)
		require.Error(t, err)
		require.Contains(t, err.Error(), "cannot be overridden")
	})

	t.Run("empty value", func(t *testing.T) {
		info := exampleInfo()
		info.MSI.Properties = map[string]string{"MYPROP": ""}
		err := msi.Default.Package(info, io.Discard)
		require.Error(t, err)
		require.Contains(t, err.Error(), `msi.properties["MYPROP"] must not be empty`)
	})
}

// TestDestinations covers the Windows destination edge cases: a bare drive is
// not a file, two spellings of one path must not both be packaged, and a
// drive-rooted directory destination is fine.
func TestDestinations(t *testing.T) {
	for _, dest := range []string{"/program files/TestApp/app.exe", "/Program Files/testapp/app.exe", "/Program Files/TestApp/APP.EXE"} {
		t.Run("case collision "+dest, func(t *testing.T) {
			info := exampleInfo()
			info.Contents = append(info.Contents, &files.Content{Source: "../testdata/whatever.conf", Destination: dest})
			err := msi.Default.Package(info, io.Discard)
			require.ErrorContains(t, err, "resolve to the same Windows path")
		})
	}

	t.Run("case varied references", func(t *testing.T) {
		info := exampleInfo()
		info.MSI.Shortcuts = []nfpm.MSIShortcut{{Name: "App", Target: "/program files/testapp/APP.EXE"}}
		info.MSI.Services = []nfpm.MSIService{{Name: "App", Executable: "/PROGRAM FILES/TESTAPP/app.EXE"}}
		info.MSI.FileVersions = map[string]string{"/program files/testapp/App.Exe": "2.3.4"}
		db := buildDB(t, info)
		comp := componentFor(t, db, "app.exe")
		require.Equal(t, comp["Component"], tableRows(t, db, "Shortcut")[0]["Component_"])
		require.Equal(t, comp["Component"], tableRows(t, db, "ServiceInstall")[0]["Component_"])
		file := rowWhere(t, tableRows(t, db, "File"), "Component_", comp["Component"])
		require.Equal(t, "2.3.4", file["Version"])
	})

	t.Run("case duplicate version overrides", func(t *testing.T) {
		info := exampleInfo()
		info.MSI.FileVersions = map[string]string{
			"/Program Files/TestApp/app.exe": "1.0.0", "/program files/testapp/APP.EXE": "2.0.0",
		}
		require.ErrorContains(t, msi.Default.Package(info, io.Discard), "duplicate Windows path")
	})
	for _, dst := range []string{"C:", "/C:"} {
		t.Run("bare drive "+dst, func(t *testing.T) {
			info := exampleInfo()
			info.Contents = []*files.Content{{Source: "../testdata/fake", Destination: dst}}
			err := msi.Default.Package(info, io.Discard)
			require.Error(t, err)
			require.Contains(t, err.Error(), "is empty once the drive letter is removed")
		})
	}

	t.Run("colliding spellings", func(t *testing.T) {
		info := exampleInfo()
		info.Contents = append(info.Contents, &files.Content{
			Source:      "../testdata/whatever.conf",
			Destination: "C:/Program Files/TestApp/app.exe",
		})
		err := msi.Default.Package(info, io.Discard)
		require.Error(t, err)
		require.Contains(t, err.Error(), "resolve to the same Windows path")
	})

	t.Run("drive root directory", func(t *testing.T) {
		info := exampleInfo()
		info.Contents = []*files.Content{{Source: "../testdata/whatever.conf", Destination: "C:/"}}
		db := buildDB(t, info)
		comp := componentFor(t, db, "whatever.conf")
		require.Equal(t, "INSTALLFOLDER", comp["Directory_"])
	})

	t.Run("drive letter is ignored", func(t *testing.T) {
		info := exampleInfo()
		info.Contents = []*files.Content{{Source: "../testdata/fake", Destination: `C:\Program Files\TestApp\app.exe`}}
		db := buildDB(t, info)
		comp := componentFor(t, db, "app.exe")
		dir := rowWhere(t, tableRows(t, db, "Directory"), "Directory", comp["Directory_"])
		require.Equal(t, "ProgramFiles64Folder", dir["Directory_Parent"])
	})
}

func TestResolvedDestinationCollisions(t *testing.T) {
	for _, tc := range []struct {
		name, arch, installDir, first, second string
		perUser, allowed                      bool
	}{
		{name: "default product folder", first: "/app.exe", second: "/Program Files/TestApp/app.exe"},
		{name: "case and drive aliases", first: "/APP.EXE", second: "C:/program files/testapp/app.exe"},
		{name: "custom install folder", installDir: "Custom Folder", first: "/sub/app.exe", second: "/Program Files/Custom Folder/sub/app.exe"},
		{name: "32-bit folder alias", arch: "386", first: "/app.exe", second: "/Program Files (x86)/TestApp/app.exe"},
		{name: "per-user folder", perUser: true, first: "/app.exe", second: "/AppData/Local/Programs/TestApp/app.exe"},
		{name: "Windows system directory alias", arch: "386", first: "/Windows/System32/app.dll", second: "/Windows/SysWOW64/app.dll"},
		{name: "distinct 32 and 64 bit roots", first: "/app.exe", second: "/Program Files (x86)/TestApp/app.exe", allowed: true},
		{name: "distinct install folders", installDir: "Other", first: "/app.exe", second: "/Program Files/TestApp/app.exe", allowed: true},
		{name: "nested install folder", installDir: `Co\Custom Folder`, first: "/sub/app.exe", second: "/Program Files/co/custom folder/sub/app.exe"},
		{name: "nested per-user folder", perUser: true, installDir: `Co\App`, first: "/app.exe", second: "/AppData/Local/Programs/Co/App/app.exe"},
		{name: "nested install folder parent", installDir: `Co\App`, first: "/app.exe", second: "/Program Files/Co/app.exe", allowed: true},
		{name: "nested install folder parent spelled two ways", installDir: "\u017fuite/App", first: "/Program Files/Suite/app.exe", second: "/Program Files/\u017fuite/app.exe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := exampleInfo()
			if tc.arch != "" {
				info.Arch = tc.arch
			}
			info.MSI.PerUser = tc.perUser
			info.MSI.InstallDir = tc.installDir
			info.Contents = []*files.Content{
				{Source: "../testdata/fake", Destination: tc.first},
				{Source: "../testdata/whatever.conf", Destination: tc.second},
			}
			if tc.allowed {
				require.Len(t, tableRows(t, buildDB(t, info), "File"), 2)
				return
			}
			err := msi.Default.Package(info, io.Discard)
			require.ErrorContains(t, err, "resolve to the same Windows path")
			require.Contains(t, err.Error(), tc.first)
			// PrepareForPackager adds the leading slash to drive paths.
			require.Contains(t, err.Error(), tc.second)
		})
	}
}

// customAction returns the CustomAction row and its InstallExecuteSequence
// row for the given action.
func customAction(t *testing.T, db gomsi.Database, action string) (gomsi.Row, gomsi.Row) {
	t.Helper()
	ca := rowWhere(t, tableRows(t, db, "CustomAction"), "Action", action)
	seq := rowWhere(t, tableRows(t, db, "InstallExecuteSequence"), "Action", action)
	return ca, seq
}

// TestScriptsCustomActions proves each maintainer script becomes a deferred,
// elevated custom action scheduled around file installation or removal with
// the conditions that give it deb/rpm hook semantics.
func TestScriptsCustomActions(t *testing.T) {
	dir := t.TempDir()
	ps1 := filepath.Join(dir, "hook.ps1")
	bat := filepath.Join(dir, "hook.bat")
	require.NoError(t, os.WriteFile(ps1, []byte("Write-Output 'hello'\n"), 0o600))
	require.NoError(t, os.WriteFile(bat, []byte("@echo off\r\necho hello\r\n"), 0o600))

	info := exampleInfo()
	info.Scripts = nfpm.Scripts{
		PreInstall:  ps1,
		PostInstall: bat,
		PreRemove:   ps1,
		PostRemove:  ps1,
	}
	db := buildDB(t, info)
	seq := tableRows(t, db, "InstallExecuteSequence")
	installFiles := rowWhere(t, seq, "Action", "InstallFiles")["Sequence"].(int16)
	removeFiles := rowWhere(t, seq, "Action", "RemoveFiles")["Sequence"].(int16)

	for _, tt := range []struct {
		action    string
		before    int16
		after     int16
		condition string
	}{
		{"NfpmPreInstall", installFiles, 0, "NOT Installed"},
		{"NfpmPostInstall", 0, installFiles, "NOT Installed"},
		{"NfpmPreRemove", removeFiles, 0, `REMOVE="ALL" AND NOT UPGRADINGPRODUCTCODE`},
		{"NfpmPostRemove", 0, removeFiles, `REMOVE="ALL" AND NOT UPGRADINGPRODUCTCODE`},
	} {
		t.Run(tt.action, func(t *testing.T) {
			ca, s := customAction(t, db, tt.action)
			typ := ca["Type"].(int16)
			require.Equal(t, caTypeEXEInDir, typ&caTypeMask, "an executable run from a directory")
			require.NotZero(t, typ&caDeferred, "deferred")
			require.NotZero(t, typ&caNoImpersonate, "runs as SYSTEM")
			require.NotZero(t, typ&caHideTarget, "the embedded script stays out of the log")
			require.Equal(t, "TARGETDIR", ca["Source"])
			require.Contains(t, ca["Target"], "powershell.exe")
			require.Contains(t, ca["Target"], "-EncodedCommand")

			require.Equal(t, tt.condition, s["Condition"])
			sequence := s["Sequence"].(int16)
			if tt.before != 0 {
				require.Less(t, sequence, tt.before)
			}
			if tt.after != 0 {
				require.Greater(t, sequence, tt.after)
			}
		})
	}
}

func TestScriptUnsupportedExtension(t *testing.T) {
	dir := t.TempDir()
	sh := filepath.Join(dir, "hook.sh")
	require.NoError(t, os.WriteFile(sh, []byte("#!/bin/sh\n"), 0o600))

	info := exampleInfo()
	info.Scripts.PreInstall = sh
	var buf bytes.Buffer
	err := msi.Default.Package(info, &buf)
	require.Error(t, err)
	require.Contains(t, err.Error(), ".ps1, .bat, or .cmd")
}

func TestScriptMissingFile(t *testing.T) {
	info := exampleInfo()
	info.Scripts.PostInstall = "/does/not/exist.ps1"
	var buf bytes.Buffer
	err := msi.Default.Package(info, &buf)
	require.Error(t, err)
	require.Contains(t, err.Error(), "scripts.postinstall")
}

// TestScriptUnreadable covers the read failure in addScripts. A directory named
// hook.ps1 clears validateScripts — it stats fine, is under the size limit and
// has a supported extension — then fails when the body is read.
func TestScriptUnreadable(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "hook.ps1")
	require.NoError(t, os.Mkdir(dir, 0o700))

	info := exampleInfo()
	info.Scripts.PreInstall = dir
	err := msi.Default.Package(info, io.Discard)
	require.Error(t, err)
	require.Contains(t, err.Error(), "scripts.preinstall")
}

// TestScriptSizeLimit pins both sides of the size limit: the largest accepted
// script builds, one byte more is rejected.
func TestScriptSizeLimit(t *testing.T) {
	dir := t.TempDir()
	const limit = 8 * 1024

	largest := filepath.Join(dir, "largest.ps1")
	require.NoError(t, os.WriteFile(largest, bytes.Repeat([]byte("#"), limit), 0o600))
	info := exampleInfo()
	info.Scripts.PreRemove = largest
	buildDB(t, info)

	big := filepath.Join(dir, "big.ps1")
	require.NoError(t, os.WriteFile(big, bytes.Repeat([]byte("#"), limit+1), 0o600))
	info = exampleInfo()
	info.Scripts.PreRemove = big
	err := msi.Default.Package(info, io.Discard)
	require.Error(t, err)
	require.Contains(t, err.Error(), "at most")
}

func TestSigning(t *testing.T) {
	pfxPath, passphrase := makeTestPFX(t)

	info := exampleInfo()
	info.MSI.Signature = nfpm.MSISignature{
		PFXFile:       pfxPath,
		KeyPassphrase: passphrase,
	}

	var buf bytes.Buffer
	require.NoError(t, msi.Default.Package(info, &buf))
	require.True(t, bytes.HasPrefix(buf.Bytes(), cfbMagic))

	_, err := gomsi.Verify(bytes.NewReader(buf.Bytes()))
	require.NoError(t, err, "signed MSI should verify")
}

func TestSigningMissingPFX(t *testing.T) {
	info := exampleInfo()
	info.MSI.Signature.PFXFile = "/does/not/exist.pfx"
	var buf bytes.Buffer
	err := msi.Default.Package(info, &buf)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "PFX file not found")
}

// TestSigningWrongPassphrase proves a PFX that exists but cannot be opened
// surfaces as a signing failure rather than a generic error.
func TestSigningWrongPassphrase(t *testing.T) {
	pfxPath, _ := makeTestPFX(t)

	info := exampleInfo()
	info.MSI.Signature = nfpm.MSISignature{
		PFXFile:       pfxPath,
		KeyPassphrase: "wrong-passphrase",
	}

	var buf bytes.Buffer
	err := msi.Default.Package(info, &buf)
	require.Error(t, err)

	var expectedError *nfpm.ErrSigningFailure
	require.ErrorAs(t, err, &expectedError)
}

// TestSigningPFXNotAccessible covers the stat failure that is not ErrNotExist:
// a path whose parent is a regular file yields ENOTDIR on unix. Windows reports
// that as ERROR_PATH_NOT_FOUND, which maps to fs.ErrNotExist and takes the
// not-found branch instead, so the distinction only exists off Windows.
func TestSigningPFXNotAccessible(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows maps a non-directory path component to ErrNotExist")
	}

	info := exampleInfo()
	info.MSI.Signature.PFXFile = filepath.Join("../testdata/whatever.conf", "nope.pfx")

	var buf bytes.Buffer
	err := msi.Default.Package(info, &buf)
	require.Error(t, err)
	require.Contains(t, err.Error(), "unable to access PFX file")
}

// TestSigningWithTimestampURL exercises the timestamp branch of the signer
// build. Building the signer does not contact the network; the URL is only
// fetched later, while writing the package, so a stub server that rejects the
// request proves the URL was plumbed through and reached.
func TestSigningWithTimestampURL(t *testing.T) {
	pfxPath, passphrase := makeTestPFX(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	info := exampleInfo()
	info.MSI.Signature = nfpm.MSISignature{
		PFXFile:       pfxPath,
		KeyPassphrase: passphrase,
		TimestampURL:  srv.URL,
	}

	err := msi.Default.Package(info, io.Discard)
	require.Error(t, err, "a failing timestamp authority must fail the package")
	var signingFailure *nfpm.ErrSigningFailure
	require.ErrorAs(t, err, &signingFailure)
	var upstreamFailure *gomsi.SigningError
	require.ErrorAs(t, err, &upstreamFailure, "preserve the upstream signing cause")
	require.Positive(t, hits.Load(), "the configured timestamp URL must actually be requested")
}

type causeWriter struct{ cause error }

func (w causeWriter) Write([]byte) (int, error) { return 0, w.cause }

func TestDestinationFailureIsNotSigningFailure(t *testing.T) {
	pfxPath, passphrase := makeTestPFX(t)
	for _, signed := range []bool{false, true} {
		info := exampleInfo()
		if signed {
			info.MSI.Signature = nfpm.MSISignature{PFXFile: pfxPath, KeyPassphrase: passphrase}
		}
		cause := errors.New("destination writer failed")
		err := msi.Default.Package(info, causeWriter{cause: cause})
		require.ErrorIs(t, err, cause)
		var signingFailure *nfpm.ErrSigningFailure
		assert.NotErrorAs(t, err, &signingFailure)
		var upstreamFailure *gomsi.SigningError
		assert.NotErrorAs(t, err, &upstreamFailure)
	}
}

// errWriter fails every write, to exercise the package-writing error path.
type errWriter struct{}

func (errWriter) Write([]byte) (int, error) {
	return 0, errors.New("write failed")
}

func TestWriteMSIError(t *testing.T) {
	err := msi.Default.Package(exampleInfo(), errWriter{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "write failed")
}

func TestValidateErrors(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(*nfpm.Info)
		expect string
	}{
		{
			name: "no manufacturer, vendor or maintainer",
			mutate: func(info *nfpm.Info) {
				info.MSI.Manufacturer = ""
				info.Vendor = ""
				info.Maintainer = ""
			},
			expect: "must be provided",
		},
		{
			name: "shortcut without a name",
			mutate: func(info *nfpm.Info) {
				info.MSI.Shortcuts = []nfpm.MSIShortcut{
					{Target: "/Program Files/TestApp/app.exe"},
				}
			},
			expect: "msi.shortcuts[0].name",
		},
		{
			name: "shortcut without a target",
			mutate: func(info *nfpm.Info) {
				info.MSI.Shortcuts = []nfpm.MSIShortcut{{Name: "Test App"}}
			},
			expect: "msi.shortcuts[0].target",
		},
		{
			name: "service without a name",
			mutate: func(info *nfpm.Info) {
				info.MSI.Services = []nfpm.MSIService{
					{Executable: "/Program Files/TestApp/app.exe", StartType: "demand"},
				}
			},
			expect: "msi.services[0].name",
		},
		{
			name: "service without an executable",
			mutate: func(info *nfpm.Info) {
				info.MSI.Services = []nfpm.MSIService{{Name: "TestSvc", StartType: "demand"}}
			},
			expect: "msi.services[0].executable",
		},
		{
			name: "registry entry without a key",
			mutate: func(info *nfpm.Info) {
				info.MSI.Registry = []nfpm.MSIRegistry{{Root: "HKLM", Name: "x", Value: "y"}}
			},
			expect: "msi.registry[0].key",
		},
		{
			name: "invalid upgrade code",
			mutate: func(info *nfpm.Info) {
				info.MSI.UpgradeCode = "not-a-guid"
			},
			expect: "msi.upgrade_code",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			info := exampleInfo()
			tt.mutate(info)
			err := msi.Default.Package(info, io.Discard)
			require.Error(t, err)
			require.Contains(t, err.Error(), tt.expect)
		})
	}
}

// TestPackage386 builds a 32-bit package, covering the 32-bit arms of the
// architecture-dependent helpers in one pass: the ProgramFilesFolder mapping,
// the component attributes, and the [SystemFolder] script interpreter path.
func TestPackage386(t *testing.T) {
	dir := t.TempDir()
	ps1 := filepath.Join(dir, "hook.ps1")
	require.NoError(t, os.WriteFile(ps1, []byte("Write-Output 'hi'\n"), 0o600))

	info := exampleInfo()
	info.Arch = "386"
	info.Scripts.PreInstall = ps1

	db := buildDB(t, info)
	for _, c := range tableRows(t, db, "Component") {
		require.Zero(t, c["Attributes"].(int16)&attr64bit, "no 64-bit components in a 32-bit package")
	}
	ca, _ := customAction(t, db, "NfpmPreInstall")
	require.Contains(t, ca["Target"], "[SystemFolder]")
}

// TestComponentBitness proves the 64-bit component attribute follows the
// folder, not the package: a 64-bit package still installs 32-bit content
// into Program Files (x86) and SysWOW64 (ICE80).
func TestComponentBitness(t *testing.T) {
	info := exampleInfo()
	info.Contents = append(info.Contents,
		&files.Content{Source: "../testdata/fake", Destination: "/Program Files (x86)/TestApp/legacy.exe"},
		&files.Content{Source: "../testdata/fake", Destination: "/Windows/SysWOW64/legacy.dll"},
	)
	db := buildDB(t, info)

	require.NotZero(t, componentFor(t, db, "app.exe")["Attributes"].(int16)&attr64bit)
	require.NotZero(t, componentFor(t, db, "config.conf")["Attributes"].(int16)&attr64bit)
	legacy := componentFor(t, db, "legacy.exe")
	require.Zero(t, legacy["Attributes"].(int16)&attr64bit)
	require.Equal(t, "ProgramFilesFolder",
		rowWhere(t, tableRows(t, db, "Directory"), "Directory", legacy["Directory_"])["Directory_Parent"])
	wow := componentFor(t, db, "legacy.dll")
	require.Zero(t, wow["Attributes"].(int16)&attr64bit)
	require.Equal(t, "SystemFolder", wow["Directory_"])
}

// TestPackageSystemDir proves files installed into a Windows system directory
// are marked permanent, which ICE09 requires, and that the user is told those
// files will outlive the product.
func TestPackageSystemDir(t *testing.T) {
	logs := captureLogs(t)
	info := exampleInfo()
	info.Contents = append(info.Contents,
		&files.Content{Source: "../testdata/fake", Destination: "/Windows/System32/testapp.dll"},
		&files.Content{Source: "../testdata/fake", Destination: "/Windows/System32/other.dll"},
	)
	db := buildDB(t, info)

	comp := componentFor(t, db, "testapp.dll")
	require.Equal(t, "System64Folder", comp["Directory_"])
	require.NotZero(t, comp["Attributes"].(int16)&attrPermanent)
	require.Zero(t, componentFor(t, db, "app.exe")["Attributes"].(int16)&attrPermanent)

	require.Contains(t, logs.String(), "never removes such files")
	require.Equal(t, 1, strings.Count(logs.String(), "never removes such files"), "warned once per system folder")
}

func TestSymlinkRejected(t *testing.T) {
	info := exampleInfo()
	info.Contents = append(info.Contents, &files.Content{Source: "/Program Files/TestApp/app.exe", Destination: "/Program Files/TestApp/link.exe", Type: files.TypeSymlink})
	var out bytes.Buffer
	require.ErrorContains(t, msi.Default.Package(info, &out), "msi does not support symlinks")
	require.Zero(t, out.Len())
}

func TestConfigContentWarns(t *testing.T) {
	logs := captureLogs(t)

	info := exampleInfo()
	info.Contents[1].Type = files.TypeConfigNoReplace
	db := buildDB(t, info)
	componentFor(t, db, "config.conf")
	require.Contains(t, logs.String(), "installed as a regular file")
}

func TestDirectoryContentWithFiles(t *testing.T) {
	info := exampleInfo()
	info.Contents = append(info.Contents, &files.Content{
		Destination: "/Program Files/TestApp",
		Type:        files.TypeDir,
	})
	db := buildDB(t, info)
	require.Len(t, tableRows(t, db, "File"), 2)
}

// TestMultipleLicenses proves the first license wins for the install UI and the
// rest are still installed as ordinary files.
func TestMultipleLicenses(t *testing.T) {
	logs := captureLogs(t)

	dir := t.TempDir()
	first := filepath.Join(dir, "LICENSE.txt")
	second := filepath.Join(dir, "LICENSE2.txt")
	require.NoError(t, os.WriteFile(first, []byte("First license text"), 0o600))
	require.NoError(t, os.WriteFile(second, []byte("Second license text"), 0o600))

	info := exampleInfo()
	info.MSI.MinimalUI = true
	info.Contents = append(info.Contents,
		&files.Content{
			Source:      first,
			Destination: "/Program Files/TestApp/LICENSE.txt",
			Type:        files.TypeRPMLicense,
		},
		&files.Content{
			Source:      second,
			Destination: "/Program Files/TestApp/LICENSE2.txt",
			Type:        files.TypeRPMLicense,
		},
	)

	db := buildDB(t, info)
	componentFor(t, db, "LICENSE.txt")
	componentFor(t, db, "LICENSE2.txt")
	var firstShown, secondShown bool
	for _, c := range tableRows(t, db, "Control") {
		text, _ := c["Text"].(string)
		firstShown = firstShown || strings.Contains(text, "First license text")
		secondShown = secondShown || strings.Contains(text, "Second license text")
	}
	require.True(t, firstShown, "the first license feeds the UI")
	require.False(t, secondShown)
	require.Contains(t, logs.String(), "multiple license contents")
}

func TestMissingContentSource(t *testing.T) {
	info := exampleInfo()
	info.Contents = append(info.Contents, &files.Content{
		Source:      "/does/not/exist/app.exe",
		Destination: "/Program Files/TestApp/missing.exe",
	})
	err := msi.Default.Package(info, io.Discard)
	require.Error(t, err)
}

// TestNoRootMetadata covers the arms where the ARP properties are skipped
// because the corresponding root fields are empty.
func TestNoRootMetadata(t *testing.T) {
	info := exampleInfo()
	info.Description = ""
	info.Homepage = ""
	db := buildDB(t, info)
	require.Empty(t, property(t, db, "ARPCOMMENTS"))
	require.Empty(t, property(t, db, "ARPURLINFOABOUT"))
}

// makeTestPFX generates a self-signed code-signing cert and writes it as a
// password-protected PKCS#12 file, returning its path and passphrase.
func makeTestPFX(t *testing.T) (string, string) {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "nfpm-msi-test"},
		NotBefore:    time.Unix(0, 0),
		NotAfter:     time.Unix(0, 0).AddDate(20, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	const passphrase = "test123"
	pfx, err := pkcs12.Modern.Encode(key, cert, nil, passphrase)
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), "test.pfx")
	require.NoError(t, os.WriteFile(path, pfx, 0o600))
	return path, passphrase
}
