package cmd_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	goversion "github.com/caarlos0/go-version"
	"github.com/goreleaser/nfpm/v2"
	"github.com/goreleaser/nfpm/v2/files"
	"github.com/goreleaser/nfpm/v2/internal/cmd"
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

func TestCLISymlinkTargetPreservesLink(t *testing.T) {
	dir := t.TempDir()
	payload := filepath.Join(dir, "app.txt")
	require.NoError(t, os.WriteFile(payload, []byte("payload"), 0o600))
	configFile := writeEXEConfig(t, nfpm.Config{Info: nfpm.Info{
		Name: "linktest", Arch: "amd64", Version: "1.0.0",
		Description: "link test", Maintainer: "Tester",
		Overridables: nfpm.Overridables{
			Contents: files.Contents{{Source: payload, Destination: "/app.txt"}},
		},
	}})
	referent := filepath.Join(dir, "real.deb")
	require.NoError(t, os.WriteFile(referent, []byte("old"), 0o600))
	link := filepath.Join(dir, "link.deb")
	require.NoError(t, os.Symlink(referent, link))
	require.Zero(t, runCLITest(t, "pkg", "--config", configFile, "--packager", "deb", "--target", link))
	li, err := os.Lstat(link)
	require.NoError(t, err)
	assert.NotZero(t, li.Mode()&os.ModeSymlink, "symlink target must stay a symlink")
	data, err := os.ReadFile(referent)
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(data, []byte("!<arch>\n")))
}
