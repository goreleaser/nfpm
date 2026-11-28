package msi_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/goreleaser/nfpm/v2"
	"github.com/goreleaser/nfpm/v2/files"
	"github.com/goreleaser/nfpm/v2/msi"
	"github.com/stretchr/testify/require"
)

func TestEnvironment(t *testing.T) {
	for _, tt := range []struct {
		perUser            bool
		mode, name, wanted string
	}{
		{false, "", "=-*FOO", "bar"},
		{false, "set", "=-*FOO", "bar"},
		{false, "APPEND", "=-*FOO", "[~];bar"},
		{false, "prepend", "=-*FOO", "bar;[~]"},
		{true, "append", "=-FOO", "[~];bar"},
	} {
		info := exampleInfo()
		info.MSI.PerUser = tt.perUser
		for _, c := range info.Contents {
			c.Destination = strings.TrimPrefix(c.Destination, "/Program Files")
		}
		info.MSI.Environment = []nfpm.MSIEnvironment{{Name: "FOO", Value: "bar", Mode: tt.mode}}
		db := buildDB(t, info)

		rows := tableRows(t, db, "Environment")
		require.Len(t, rows, 1)
		require.Equal(t, tt.name, rows[0]["Name"], "mode %q", tt.mode)
		require.Equal(t, tt.wanted, rows[0]["Value"], "mode %q", tt.mode)
		rowWhere(t, tableRows(t, db, "Component"), "Component", rows[0]["Component_"])
		rowWhere(t, tableRows(t, db, "InstallExecuteSequence"), "Action", "RemoveEnvironmentStrings")
		rowWhere(t, tableRows(t, db, "InstallExecuteSequence"), "Action", "WriteEnvironmentStrings")
	}
}

func TestEnvironmentInvalid(t *testing.T) {
	path := func(value, mode string) nfpm.MSIEnvironment {
		return nfpm.MSIEnvironment{Name: "PATH", Value: value, Mode: mode}
	}
	for name, vars := range map[string][]nfpm.MSIEnvironment{
		"name must be provided":  {{Value: "x"}},
		"value must be provided": {{Name: "FOO"}},
		"must not start with":    {{Name: "*FOO", Value: "x"}},
		"must not contain =":     {{Name: "A=B", Value: "x"}},
		"name is too long":       {{Name: strings.Repeat("A", 253), Value: "x"}},
		"value is too long":      {path(strings.Repeat("a", 252), "append")},
		"[~]":                    {path("a[~]b", "append")},
		"single entry":           {path("a;b", "append")},
		"mode":                   {path("a", "replace")},
		"conflicts":              {path("a", "append"), {Name: "path", Value: "b"}},
		"duplicates":             {path("a", "append"), path("A", "prepend")},
		"another entry":          {path("[TOOLS]", "append"), path("[TOOLS]", "prepend")},
	} {
		info := exampleInfo()
		info.MSI.Environment = vars
		var buf bytes.Buffer
		err := msi.Default.Package(info, &buf)
		require.Error(t, err, name)
		require.Contains(t, err.Error(), name)
	}
}

// Windows Installer never removes permanent components, such as those of files
// in system folders, so they must not own the variables: otherwise these would
// outlive the product.
func TestEnvironmentOwnerIsRemovedOnUninstall(t *testing.T) {
	file := func(destination string) *files.Content {
		return &files.Content{Source: "../testdata/fake", Destination: destination}
	}
	for name, contents := range map[string]files.Contents{
		"system file first": {file("/Windows/nfpm-probe.txt"), file("/zzz/app.exe")},
		"system files only": {file("/Windows/nfpm-probe.txt")},
		"no files":          nil,
	} {
		t.Run(name, func(t *testing.T) {
			info := exampleInfo()
			info.Contents = contents
			info.MSI.Environment = []nfpm.MSIEnvironment{{Name: "PATH", Value: "[INSTALLFOLDER]", Mode: "append"}}
			db := buildDB(t, info)

			rows := tableRows(t, db, "Environment")
			require.Len(t, rows, 1)
			owner := rowWhere(t, tableRows(t, db, "Component"), "Component", rows[0]["Component_"])
			require.Equal(t, "NfpmInstallLocation", owner["Component"])
			attributes, ok := owner["Attributes"].(int16)
			require.True(t, ok, "attributes are %T", owner["Attributes"])
			require.Zero(t, attributes&0x10, "the owner must not be permanent")
		})
	}
}

// Property names are case sensitive, so values that reference them differ when
// only their case does.
func TestEnvironmentPropertyReferenceCase(t *testing.T) {
	info := exampleInfo()
	info.MSI.Properties = map[string]string{"TOOLS": `C:\ToolsA`, "tools": `C:\ToolsB`}
	info.MSI.Environment = []nfpm.MSIEnvironment{
		{Name: "PATH", Value: "[TOOLS]", Mode: "append"},
		{Name: "Path", Value: "[tools]", Mode: "append"},
	}
	require.Len(t, tableRows(t, buildDB(t, info), "Environment"), 2)
}

// Replacing PATH can leave the computer unable to boot: it can only be extended.
func TestEnvironmentPathIsNeverReplaced(t *testing.T) {
	for _, name := range []string{"PATH", "Path", "path"} {
		for _, mode := range []string{"", "set", "SET", "append", "prepend"} {
			info := exampleInfo()
			info.MSI.Environment = []nfpm.MSIEnvironment{{Name: name, Value: "[INSTALLFOLDER]", Mode: mode}}
			var buf bytes.Buffer
			err := msi.Default.Package(info, &buf)
			if mode == "append" || mode == "prepend" {
				require.NoError(t, err, "%s %q", name, mode)
			} else {
				require.ErrorContains(t, err, "replacing PATH", "%s %q", name, mode)
			}
		}
	}
}
