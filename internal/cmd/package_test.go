package cmd_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anchore/ar"
	goversion "github.com/caarlos0/go-version"
	"github.com/goreleaser/nfpm/v2"
	"github.com/goreleaser/nfpm/v2/files"
	"github.com/goreleaser/nfpm/v2/internal/cmd"
	"github.com/goreleaser/nfpm/v2/internal/exeformat"
	"github.com/sassoftware/go-rpmutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gomsi "go.digitalxero.dev/go-msi"
)

func runCLITest(t *testing.T, args ...string) int {
	t.Helper()
	code := 0
	cmd.Execute(goversion.Info{}, func(c int) { code = c }, args)
	return code
}

func rpmPayloadFile(t *testing.T, data []byte, name string) []byte {
	t.Helper()
	rpmFile, err := rpmutils.ReadRpm(bytes.NewReader(data))
	require.NoError(t, err)
	pr, err := rpmFile.PayloadReader()
	require.NoError(t, err)
	for {
		hdr, err := pr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		if strings.TrimPrefix(hdr.Filename(), ".") == name {
			b, err := io.ReadAll(pr)
			require.NoError(t, err)
			return b
		}
	}
	require.Failf(t, "payload file not found", name)
	return nil
}

func TestCLISRPMKeepsRPMDocContent(t *testing.T) {
	dir := t.TempDir()
	doc := filepath.Join(dir, "README")
	require.NoError(t, os.WriteFile(doc, []byte("doc body"), 0o600))
	configFile := writeEXEConfig(t, nfpm.Config{Info: nfpm.Info{
		Name: "srpmdoc", Arch: "amd64", Version: "1.0.0",
		Description: "srpm doc test", Maintainer: "Tester",
		Overridables: nfpm.Overridables{
			Contents: files.Contents{{
				Source:      doc,
				Destination: "/usr/share/doc/srpmdoc/README",
				Type:        files.TypeRPMDoc,
				Packager:    "rpm",
			}},
		},
	}})
	out := filepath.Join(dir, "srpmdoc.src.rpm")
	require.Zero(t, runCLITest(t, "pkg", "--config", configFile, "--packager", "srpm", "--target", out))
	data, err := os.ReadFile(out)
	require.NoError(t, err)

	spec := string(rpmPayloadFile(t, data, "/srpmdoc.spec"))
	assert.Contains(t, spec, "%doc")
	assert.Contains(t, spec, "/usr/share/doc/srpmdoc/README")

	payloadTar := rpmPayloadFile(t, data, "/srpmdoc-1.0.0.tar.gz")
	gz, err := gzip.NewReader(bytes.NewReader(payloadTar))
	require.NoError(t, err)
	tr := tar.NewReader(gz)
	names := map[string]string{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		if hdr.Typeflag == tar.TypeReg {
			b, err := io.ReadAll(tr)
			require.NoError(t, err)
			names[hdr.Name] = string(b)
		}
	}
	assert.Equal(t, "doc body", names["usr/share/doc/srpmdoc/README"])
}

func TestCLIMSIKeepsFirstLicenseOrder(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "first.txt")
	second := filepath.Join(dir, "second.txt")
	require.NoError(t, os.WriteFile(first, []byte("First license text"), 0o600))
	require.NoError(t, os.WriteFile(second, []byte("Second license text"), 0o600))
	info := nfpm.Info{
		Name: "licensetest", Arch: "amd64", Version: "1.0.0",
		Description: "license order test", Maintainer: "Tester",
		Contents: files.Contents{
			{Source: first, Destination: "/Program Files/TestApp/z-license.txt", Type: files.TypeRPMLicense},
			{Source: second, Destination: "/Program Files/TestApp/a-license.txt", Type: files.TypeRPMLicense},
		},
	}
	info.MSI.MinimalUI = true
	configFile := writeEXEConfig(t, nfpm.Config{Info: info})
	out := filepath.Join(dir, "licensetest.msi")
	require.Zero(t, runCLITest(t, "pkg", "--config", configFile, "--packager", "msi", "--target", out))
	data, err := os.ReadFile(out)
	require.NoError(t, err)
	db, err := gomsi.Open(bytes.NewReader(data))
	require.NoError(t, err)
	rows, err := db.Table("Control")
	require.NoError(t, err)
	var licenseText string
	for _, row := range rows {
		if row["Control"] == "License" {
			licenseText, _ = row["Text"].(string)
		}
	}
	assert.Contains(t, licenseText, "First license text")
	assert.NotContains(t, licenseText, "Second license text")
}

func TestCLIDebHandlesLiteralGlobFilename(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src")
	require.NoError(t, os.Mkdir(srcDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "guide[1].txt"), []byte("guide"), 0o600))
	configFile := writeEXEConfig(t, nfpm.Config{Info: nfpm.Info{
		Name: "globtest", Arch: "amd64", Version: "1.0.0",
		Description: "glob test", Maintainer: "Tester",
		Overridables: nfpm.Overridables{
			Contents: files.Contents{{
				Source:      filepath.Join(srcDir, "*.txt"),
				Destination: "/usr/share/doc/globtest/",
			}},
		},
	}})
	out := filepath.Join(dir, "globtest.deb")
	require.Zero(t, runCLITest(t, "pkg", "--config", configFile, "--packager", "deb", "--target", out))
	data, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(data, []byte("!<arch>\n")))
}

func TestCLIDebRebuildAllowsSymlinkTextMatchingTarget(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "linktest.deb")
	configFile := writeEXEConfig(t, nfpm.Config{Info: nfpm.Info{
		Name: "linktest", Arch: "amd64", Version: "1.0.0",
		Description: "symlink target test", Maintainer: "Tester",
		Overridables: nfpm.Overridables{
			Contents: files.Contents{{
				Source:      out,
				Destination: "/usr/lib/linktest/link",
				Type:        files.TypeSymlink,
			}},
		},
	}})
	require.Zero(t, runCLITest(t, "pkg", "--config", configFile, "--packager", "deb", "--target", out))
	require.Zero(t, runCLITest(t, "pkg", "--config", configFile, "--packager", "deb", "--target", out))
	data, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.Equal(t, filepath.ToSlash(out), debSymlinkTarget(t, data, "usr/lib/linktest/link"))
}

func TestCLIDebRebuildAllowsChangelogSourceMatchingTarget(t *testing.T) {
	dir := t.TempDir()
	changelog := filepath.Join(dir, "changelog.yaml")
	require.NoError(t, os.WriteFile(changelog, []byte(`- deb:
    urgency: medium
    distributions:
      - bookworm
  semver: "1.1.0-1"
  date: "2009-12-08T22:00:00Z"
  packager: "Tester <test@example.com>"
  changes:
    - note: "rebuild regression note"
`), 0o600))
	out := filepath.Join(dir, "debchangelog.deb")
	configFile := writeEXEConfig(t, nfpm.Config{Info: nfpm.Info{
		Name: "debchangelog", Arch: "amd64", Version: "1.0.0",
		Description: "changelog rebuild test", Maintainer: "Tester",
		Changelog: changelog,
		Overridables: nfpm.Overridables{
			Contents: files.Contents{{
				Source:      out,
				Destination: "/usr/share/doc/debchangelog/other.gz",
				Type:        files.TypeDebChangelog,
			}},
		},
	}})
	require.Zero(t, runCLITest(t, "pkg", "--config", configFile, "--packager", "deb", "--target", out))
	require.Zero(t, runCLITest(t, "pkg", "--config", configFile, "--packager", "deb", "--target", out))
	data, err := os.ReadFile(out)
	require.NoError(t, err)
	archived := debFileContent(t, data, "usr/share/doc/debchangelog/changelog.Debian.gz")
	assert.Contains(t, archived, "rebuild regression note")
}

func debFileContent(t *testing.T, deb []byte, wantName string) string {
	t.Helper()
	tr, err := ar.NewReader(bytes.NewReader(deb))
	require.NoError(t, err)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			require.Fail(t, "data.tar.gz not found in deb")
		}
		require.NoError(t, err)
		if strings.TrimSuffix(hdr.Name, "/") != "data.tar.gz" {
			continue
		}
		compressed, err := io.ReadAll(tr)
		require.NoError(t, err)
		gz, err := gzip.NewReader(bytes.NewReader(compressed))
		require.NoError(t, err)
		tarReader := tar.NewReader(gz)
		for {
			hdr, err := tarReader.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			require.NoError(t, err)
			if strings.TrimPrefix(hdr.Name, "./") == wantName {
				content, err := io.ReadAll(tarReader)
				require.NoError(t, err)
				if strings.HasSuffix(wantName, ".gz") {
					inner, err := gzip.NewReader(bytes.NewReader(content))
					require.NoError(t, err)
					plain, err := io.ReadAll(inner)
					require.NoError(t, err)
					require.NoError(t, inner.Close())
					return string(plain)
				}
				return string(content)
			}
		}
		require.Failf(t, "file not found in deb data tar", wantName)
	}
}

func debSymlinkTarget(t *testing.T, deb []byte, wantName string) string {
	t.Helper()
	tr, err := ar.NewReader(bytes.NewReader(deb))
	require.NoError(t, err)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			require.Fail(t, "data.tar.gz not found in deb")
		}
		require.NoError(t, err)
		if strings.TrimSuffix(hdr.Name, "/") != "data.tar.gz" {
			continue
		}
		compressed, err := io.ReadAll(tr)
		require.NoError(t, err)
		gz, err := gzip.NewReader(bytes.NewReader(compressed))
		require.NoError(t, err)
		tarReader := tar.NewReader(gz)
		for {
			hdr, err := tarReader.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			require.NoError(t, err)
			if hdr.Typeflag == tar.TypeSymlink && strings.HasSuffix(hdr.Name, wantName) {
				return hdr.Linkname
			}
		}
		require.Failf(t, "symlink not found", wantName)
	}
}

func exePayloadEntries(t *testing.T, data []byte) []string {
	t.Helper()
	offset, size, err := exeformat.LocatePayload(bytes.NewReader(data), int64(len(data)))
	require.NoError(t, err)
	payload := data[offset : offset+size]
	zr, err := zip.NewReader(bytes.NewReader(payload), size)
	require.NoError(t, err)
	names := make([]string, 0, len(zr.File))
	for _, zf := range zr.File {
		names = append(names, zf.Name)
	}
	return names
}

func TestCLIStagingFileOutsideTree(t *testing.T) {
	for _, tt := range []struct {
		name      string
		symlink   bool
		caseAlias bool
	}{
		{name: "direct"},
		{name: "symlinked", symlink: true},
		{name: "case alias", caseAlias: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			srcTree := filepath.Join(root, "tree")
			require.NoError(t, os.MkdirAll(filepath.Join(srcTree, "keep"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(srcTree, "keep", "file.txt"), []byte("keep"), 0o600))
			tmpReal := filepath.Join(srcTree, "tmp")
			require.NoError(t, os.Mkdir(tmpReal, 0o755))
			tmpDir := tmpReal
			if tt.symlink {
				link := filepath.Join(root, "tmp-link")
				if err := os.Symlink(tmpReal, link); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
				tmpDir = link
			}
			if tt.caseAlias {
				realInfo, err := os.Stat(tmpReal)
				require.NoError(t, err)
				alias := filepath.Join(strings.ToUpper(srcTree), "TMP")
				aliasInfo, err := os.Stat(alias)
				if err != nil || !os.SameFile(realInfo, aliasInfo) {
					t.Skip("filesystem is case-sensitive")
				}
				tmpDir = alias
			}
			t.Setenv("TMPDIR", tmpDir)
			t.Setenv("TMP", tmpDir)
			t.Setenv("TEMP", tmpDir)
			outDir := filepath.Join(root, "out")
			require.NoError(t, os.Mkdir(outDir, 0o755))
			configFile := writeEXEConfig(t, nfpm.Config{Info: nfpm.Info{
				Name: "stagetest", Arch: "amd64", Version: "1.0.0",
				Description: "stage test", Maintainer: "Tester",
				Overridables: nfpm.Overridables{
					Contents: files.Contents{{
						Source:      srcTree,
						Destination: "/opt/stagetest",
						Type:        files.TypeTree,
					}},
					EXE: nfpm.EXE{InstallDir: "stagetest"},
				},
			}})
			out := filepath.Join(outDir, "stagetest.exe")
			require.Zero(t, runCLITest(t, "pkg", "--config", configFile, "--packager", "exe", "--target", out))
			data, err := os.ReadFile(out)
			require.NoError(t, err)
			entries := exePayloadEntries(t, data)
			for _, name := range entries {
				assert.NotContains(t, name, "nfpm-package")
			}
			hasFile := false
			for _, name := range entries {
				if name == "opt/stagetest/keep/file.txt" {
					hasFile = true
				}
			}
			assert.True(t, hasFile, "tree file must be packaged: %v", entries)
			leftover, err := os.ReadDir(tmpReal)
			require.NoError(t, err)
			assert.Empty(t, leftover)
		})
	}
}
