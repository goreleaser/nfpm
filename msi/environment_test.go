package msi_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/goreleaser/nfpm/v2"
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
	} {
		info := exampleInfo()
		info.MSI.Environment = vars
		var buf bytes.Buffer
		err := msi.Default.Package(info, &buf)
		require.Error(t, err, name)
		require.Contains(t, err.Error(), name)
	}
}

// The variables belong to the component of a file, so a package without files
// has nowhere to put them.
func TestEnvironmentWithoutFiles(t *testing.T) {
	info := exampleInfo()
	info.Contents = nil
	info.MSI.Environment = []nfpm.MSIEnvironment{{Name: "FOO", Value: "bar"}}
	var buf bytes.Buffer
	require.ErrorContains(t, msi.Default.Package(info, &buf), "requires at least one file")
}
