package exe_test

import (
	"archive/zip"
	"bytes"
	"debug/pe"
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goreleaser/nfpm/v2"
	"github.com/goreleaser/nfpm/v2/exe"
	"github.com/goreleaser/nfpm/v2/files"
	"github.com/goreleaser/nfpm/v2/internal/exeformat"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeFixture(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	return p
}

func exampleInfo(t *testing.T) *nfpm.Info {
	t.Helper()
	return nfpm.WithDefaults(&nfpm.Info{
		Name:        "TestApp",
		Arch:        "amd64",
		Description: "Test application",
		Version:     "1.2.3",
		Overridables: nfpm.Overridables{
			Contents: []*files.Content{
				{Source: writeFixture(t, "app.exe", "binary"), Destination: "/app.exe"},
				{Source: writeFixture(t, "readme.txt", "readme"), Destination: "/docs/readme.txt"},
				{Type: files.TypeDir, Destination: "/empty"},
			},
			EXE: nfpm.EXE{
				InstallDir: "TestApp",
			},
		},
	})
}

type built struct {
	raw     []byte
	payload []byte
	pe      *pe.File
	zip     *zip.Reader
}

func build(t *testing.T, info *nfpm.Info) built {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, exe.Default.Package(info, &buf))
	raw := buf.Bytes()
	require.Greater(t, len(raw), exeformat.FooterSize)
	footer := raw[len(raw)-exeformat.FooterSize:]
	require.Equal(t, exeformat.FooterMagic, string(footer[:len(exeformat.FooterMagic)]))
	size := int(binary.LittleEndian.Uint64(footer[len(exeformat.FooterMagic):]))
	require.Positive(t, size)
	require.LessOrEqual(t, size, len(raw)-exeformat.FooterSize)
	payload := raw[len(raw)-exeformat.FooterSize-size : len(raw)-exeformat.FooterSize]
	zr, err := zip.NewReader(bytes.NewReader(payload), int64(len(payload)))
	require.NoError(t, err)
	f, err := pe.NewFile(bytes.NewReader(raw))
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	return built{raw: raw, payload: payload, pe: f, zip: zr}
}

func readZip(t *testing.T, zr *zip.Reader, name string) []byte {
	t.Helper()
	for _, f := range zr.File {
		if f.Name != name {
			continue
		}
		rc, err := f.Open()
		require.NoError(t, err)
		defer rc.Close()
		data, err := io.ReadAll(rc)
		require.NoError(t, err)
		return data
	}
	t.Fatalf("missing zip entry %q", name)
	return nil
}

func TestPackageStructure(t *testing.T) {
	info := exampleInfo(t)
	b := build(t, info)

	assert.Equal(t, uint16(pe.IMAGE_FILE_MACHINE_AMD64), b.pe.Machine)
	manifestBytes := readZip(t, b.zip, exeformat.ManifestName)
	var manifest exeformat.Manifest
	require.NoError(t, json.Unmarshal(manifestBytes, &manifest))
	assert.Equal(t, "TestApp", manifest.Name)
	assert.Equal(t, "1.2.3", manifest.Version)
	assert.Equal(t, "TestApp", manifest.InstallDir)
	assert.False(t, manifest.PerUser)
	assert.Nil(t, manifest.PreInstall)
	assert.Nil(t, manifest.PostInstall)

	assert.Equal(t, []byte("binary"), readZip(t, b.zip, "app.exe"))
	assert.Equal(t, []byte("readme"), readZip(t, b.zip, "docs/readme.txt"))
	var dirs []string
	for _, f := range b.zip.File {
		if f.FileInfo().IsDir() {
			dirs = append(dirs, f.Name)
		}
	}
	assert.Contains(t, dirs, "empty/")
}

func TestPackageArm64(t *testing.T) {
	info := exampleInfo(t)
	info.EXE.Arch = "arm64"
	b := build(t, info)
	assert.Equal(t, uint16(pe.IMAGE_FILE_MACHINE_ARM64), b.pe.Machine)
}

func TestPackagePerUserAndScripts(t *testing.T) {
	info := exampleInfo(t)
	info.EXE.PerUser = true
	pre := writeFixture(t, "pre.ps1", "Write-Host pre")
	post := writeFixture(t, "post.cmd", "@echo post")
	info.Scripts.PreInstall = pre
	info.Scripts.PostInstall = post

	b := build(t, info)
	var manifest exeformat.Manifest
	require.NoError(t, json.Unmarshal(readZip(t, b.zip, exeformat.ManifestName), &manifest))
	assert.True(t, manifest.PerUser)
	require.NotNil(t, manifest.PreInstall)
	require.NotNil(t, manifest.PostInstall)
	assert.Equal(t, ".ps1", manifest.PreInstall.Ext)
	assert.Equal(t, ".cmd", manifest.PostInstall.Ext)
	assert.Equal(t, append([]byte{0xef, 0xbb, 0xbf}, []byte("Write-Host pre")...), readZip(t, b.zip, manifest.PreInstall.Path))
	assert.Equal(t, []byte("@echo post"), readZip(t, b.zip, manifest.PostInstall.Path))
}

func TestPackageOptionalScripts(t *testing.T) {
	pre := writeFixture(t, "pre.ps1", "Write-Host pre")
	post := writeFixture(t, "post.cmd", "@echo post")
	tests := []struct {
		name     string
		pre      string
		post     string
		wantPre  bool
		wantPost bool
	}{
		{name: "none"},
		{name: "pre only", pre: pre, wantPre: true},
		{name: "post only", post: post, wantPost: true},
		{name: "both", pre: pre, post: post, wantPre: true, wantPost: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info := exampleInfo(t)
			info.Scripts.PreInstall = tt.pre
			info.Scripts.PostInstall = tt.post

			b := build(t, info)
			var manifest exeformat.Manifest
			require.NoError(t, json.Unmarshal(readZip(t, b.zip, exeformat.ManifestName), &manifest))
			if tt.wantPre {
				require.NotNil(t, manifest.PreInstall)
				assert.Equal(t, ".ps1", manifest.PreInstall.Ext)
			} else {
				assert.Nil(t, manifest.PreInstall)
			}
			if tt.wantPost {
				require.NotNil(t, manifest.PostInstall)
				assert.Equal(t, ".cmd", manifest.PostInstall.Ext)
			} else {
				assert.Nil(t, manifest.PostInstall)
			}
			var scriptFiles []string
			for _, f := range b.zip.File {
				if strings.HasPrefix(f.Name, exeformat.ScriptsDir+"/") {
					scriptFiles = append(scriptFiles, f.Name)
				}
			}
			assert.Len(t, scriptFiles, boolToInt(tt.wantPre)+boolToInt(tt.wantPost))
		})
	}
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func TestPackageRejectsReservedMetadataDescendants(t *testing.T) {
	for _, dest := range []string{
		"/uninstall.exe/child.txt",
		"/.nfpm-state.json/child.txt",
		"/nfpm-manifest.json/child.txt",
		"/.nfpm-scripts/sub/script.txt",
	} {
		t.Run(dest, func(t *testing.T) {
			info := exampleInfo(t)
			src := writeFixture(t, "child.txt", "child")
			info.Contents = files.Contents{{Source: src, Destination: dest}}
			var buf bytes.Buffer
			err := exe.Default.Package(info, &buf)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "reserved for installer metadata")
		})
	}
}

func TestPackageUninstallScriptsAndConfigPath(t *testing.T) {
	info := exampleInfo(t)
	pre := writeFixture(t, "pre-remove.ps1", "Write-Host preremove")
	post := writeFixture(t, "post-remove.bat", "@echo postremove")
	info.Scripts.PreRemove = pre
	info.Scripts.PostRemove = post
	info.EXE.ConfigPath = `%APPDATA%\TestApp`

	b := build(t, info)
	var manifest exeformat.Manifest
	require.NoError(t, json.Unmarshal(readZip(t, b.zip, exeformat.ManifestName), &manifest))
	assert.Equal(t, `%APPDATA%\TestApp`, manifest.ConfigPath)
	require.NotNil(t, manifest.PreRemove)
	require.NotNil(t, manifest.PostRemove)
	assert.Equal(t, ".ps1", manifest.PreRemove.Ext)
	assert.Equal(t, ".bat", manifest.PostRemove.Ext)
	assert.Equal(t, append([]byte{0xef, 0xbb, 0xbf}, []byte("Write-Host preremove")...), readZip(t, b.zip, manifest.PreRemove.Path))
	assert.Equal(t, []byte("@echo postremove"), readZip(t, b.zip, manifest.PostRemove.Path))

	bad := exampleInfo(t)
	bad.EXE.ConfigPath = `relative\config`
	var buf bytes.Buffer
	assert.Error(t, exe.Default.Package(bad, &buf))
}

func TestPackageReproducible(t *testing.T) {
	info := exampleInfo(t)
	mtime := time.Unix(1700000000, 0).UTC()
	info.MTime = mtime
	for _, c := range info.Contents {
		c.FileInfo = &files.ContentFileInfo{MTime: mtime}
	}
	var first, second bytes.Buffer
	require.NoError(t, exe.Default.Package(info, &first))
	require.NoError(t, exe.Default.Package(info, &second))
	assert.Equal(t, first.Bytes(), second.Bytes())
}

func TestConfigEnvExpansion(t *testing.T) {
	t.Setenv("EXE_ARCH", "arm64")
	t.Setenv("EXE_DIR", "MyApp")
	cfg, err := nfpm.Parse(bytes.NewBufferString(`
name: test
arch: amd64
version: 1.0.0
exe:
  arch: ${EXE_ARCH}
  install_dir: ${EXE_DIR}
  per_user: true
`))
	require.NoError(t, err)
	assert.Equal(t, "arm64", cfg.EXE.Arch)
	assert.Equal(t, "MyApp", cfg.EXE.InstallDir)
	assert.True(t, cfg.EXE.PerUser)

	info, err := cfg.Get("exe")
	require.NoError(t, err)
	assert.Equal(t, "arm64", info.EXE.Arch)
}

func TestConventionalFileName(t *testing.T) {
	info := exampleInfo(t)
	info.Release = "1"
	assert.Equal(t, "TestApp_1.2.3@r.1_amd64.exe", exe.Default.ConventionalFileName(info))
	assert.Equal(t, ".exe", exe.Default.ConventionalExtension())
}

func TestReleaseIdentityDistinguishesPrereleaseAndRelease(t *testing.T) {
	pre := exampleInfo(t)
	pre.Version = "1.2.3"
	pre.Prerelease = "1"
	rel := exampleInfo(t)
	rel.Version = "1.2.3"
	rel.Release = "1"

	preName := exe.Default.ConventionalFileName(pre)
	relName := exe.Default.ConventionalFileName(rel)
	require.NotEqual(t, preName, relName)

	preBuilt := build(t, pre)
	relBuilt := build(t, rel)
	var preManifest, relManifest exeformat.Manifest
	require.NoError(t, json.Unmarshal(readZip(t, preBuilt.zip, exeformat.ManifestName), &preManifest))
	require.NoError(t, json.Unmarshal(readZip(t, relBuilt.zip, exeformat.ManifestName), &relManifest))
	require.NotEqual(t, preManifest.Version, relManifest.Version)
	assert.Equal(t, "1", preManifest.Prerelease)
	assert.Empty(t, preManifest.Release)
	assert.Equal(t, "1", relManifest.Release)
	assert.Empty(t, relManifest.Prerelease)
}

func TestReleaseIdentityDistinguishesLiteralVersionTextFromFields(t *testing.T) {
	rawPre := nfpm.WithDefaults(&nfpm.Info{
		Name: "TestApp", Arch: "amd64", Version: "1.2.3-1", VersionSchema: "none",
		Overridables: nfpm.Overridables{EXE: nfpm.EXE{InstallDir: "TestApp"}},
	})
	explicitPre := nfpm.WithDefaults(&nfpm.Info{
		Name: "TestApp", Arch: "amd64", Version: "1.2.3", Prerelease: "1", VersionSchema: "none",
		Overridables: nfpm.Overridables{EXE: nfpm.EXE{InstallDir: "TestApp"}},
	})
	assert.NotEqual(t, exe.Default.ConventionalFileName(rawPre), exe.Default.ConventionalFileName(explicitPre))

	rawMeta := nfpm.WithDefaults(&nfpm.Info{
		Name: "TestApp", Arch: "amd64", Version: "1.2.3+m.x", VersionSchema: "none",
		Overridables: nfpm.Overridables{EXE: nfpm.EXE{InstallDir: "TestApp"}},
	})
	explicitMeta := nfpm.WithDefaults(&nfpm.Info{
		Name: "TestApp", Arch: "amd64", Version: "1.2.3", VersionMetadata: "x", VersionSchema: "none",
		Overridables: nfpm.Overridables{EXE: nfpm.EXE{InstallDir: "TestApp"}},
	})
	assert.NotEqual(t, exe.Default.ConventionalFileName(rawMeta), exe.Default.ConventionalFileName(explicitMeta))

	builtRaw := build(t, rawPre)
	builtExplicit := build(t, explicitPre)
	var rawManifest, explicitManifest exeformat.Manifest
	require.NoError(t, json.Unmarshal(readZip(t, builtRaw.zip, exeformat.ManifestName), &rawManifest))
	require.NoError(t, json.Unmarshal(readZip(t, builtExplicit.zip, exeformat.ManifestName), &explicitManifest))
	assert.NotEqual(t, rawManifest.Version, explicitManifest.Version)

	literalRelease := nfpm.WithDefaults(&nfpm.Info{
		Name: "TestApp", Arch: "amd64", Version: "1.2.3@r.1", VersionSchema: "none",
		Overridables: nfpm.Overridables{EXE: nfpm.EXE{InstallDir: "TestApp"}},
	})
	explicitRelease := nfpm.WithDefaults(&nfpm.Info{
		Name: "TestApp", Arch: "amd64", Version: "1.2.3", Release: "1", VersionSchema: "none",
		Overridables: nfpm.Overridables{EXE: nfpm.EXE{InstallDir: "TestApp"}},
	})
	assert.NotEqual(t, exe.Default.ConventionalFileName(literalRelease), exe.Default.ConventionalFileName(explicitRelease))
	builtLiteralRelease := build(t, literalRelease)
	builtExplicitRelease := build(t, explicitRelease)
	var literalReleaseManifest, explicitReleaseManifest exeformat.Manifest
	require.NoError(t, json.Unmarshal(readZip(t, builtLiteralRelease.zip, exeformat.ManifestName), &literalReleaseManifest))
	require.NoError(t, json.Unmarshal(readZip(t, builtExplicitRelease.zip, exeformat.ManifestName), &explicitReleaseManifest))
	assert.NotEqual(t, literalReleaseManifest.Version, explicitReleaseManifest.Version)
}

func TestPackageShortcutsAndUninstallMetadata(t *testing.T) {
	info := exampleInfo(t)
	info.Vendor = "Acme"
	info.EXE.DisplayName = "Test Application"
	info.EXE.Publisher = "Acme Publishing"
	info.EXE.Shortcuts = []nfpm.EXEShortcut{
		{Name: "Test App", Target: "/app.exe", Arguments: "--launch", Description: "Launch Test App"},
		{Name: "Test App Desktop.lnk", Target: "app.exe", Directory: "desktop"},
	}
	b := build(t, info)
	var manifest exeformat.Manifest
	require.NoError(t, json.Unmarshal(readZip(t, b.zip, exeformat.ManifestName), &manifest))
	assert.Equal(t, "Test Application", manifest.DisplayName)
	assert.Equal(t, "Acme Publishing", manifest.Publisher)
	require.Len(t, manifest.Shortcuts, 2)
	assert.Equal(t, exeformat.Shortcut{
		Name:        "Test App.lnk",
		Target:      "app.exe",
		Directory:   exeformat.ShortcutStartMenu,
		Arguments:   "--launch",
		Description: "Launch Test App",
	}, manifest.Shortcuts[0])
	assert.Equal(t, exeformat.Shortcut{
		Name:      "Test App Desktop.lnk",
		Target:    "app.exe",
		Directory: exeformat.ShortcutDesktop,
	}, manifest.Shortcuts[1])
}

func TestPowerShellHookNonASCII(t *testing.T) {
	info := exampleInfo(t)
	post := writeFixture(t, "post.ps1", "Write-Host 'café'")
	info.Scripts.PostInstall = post
	b := build(t, info)
	var manifest exeformat.Manifest
	require.NoError(t, json.Unmarshal(readZip(t, b.zip, exeformat.ManifestName), &manifest))
	require.NotNil(t, manifest.PostInstall)
	got := readZip(t, b.zip, manifest.PostInstall.Path)
	assert.Equal(t, append([]byte{0xef, 0xbb, 0xbf}, []byte("Write-Host 'café'")...), got)
}

func TestPowerShellHookExistingBOM(t *testing.T) {
	info := exampleInfo(t)
	script := []byte{0xff, 0xfe, 'W', 0, 'r', 0, 'i', 0, 't', 0, 'e', 0}
	p := filepath.Join(t.TempDir(), "post.ps1")
	require.NoError(t, os.WriteFile(p, script, 0o600))
	info.Scripts.PostInstall = p
	b := build(t, info)
	var manifest exeformat.Manifest
	require.NoError(t, json.Unmarshal(readZip(t, b.zip, exeformat.ManifestName), &manifest))
	assert.Equal(t, script, readZip(t, b.zip, manifest.PostInstall.Path))
}

func TestPowerShellHookInvalidUTF8(t *testing.T) {
	info := exampleInfo(t)
	p := filepath.Join(t.TempDir(), "post.ps1")
	require.NoError(t, os.WriteFile(p, []byte{0xff, 0xfd}, 0o600))
	info.Scripts.PostInstall = p
	var buf bytes.Buffer
	err := exe.Default.Package(info, &buf)
	require.ErrorContains(t, err, "BOM-less PowerShell hooks must be valid UTF-8")
}

func TestPackageSignedPayloadLocation(t *testing.T) {
	info := exampleInfo(t)
	// Find installer lengths with aligned and unaligned payload endings.
	var rawAligned, rawUnaligned []byte
	for n := 1; n <= 64 && (rawAligned == nil || rawUnaligned == nil); n++ {
		info.Contents = []*files.Content{
			{Source: writeFixture(t, "app.exe", strings.Repeat("x", n)), Destination: "/app.exe"},
		}
		info.MTime = time.Unix(1700000000, 0).UTC()
		var buf bytes.Buffer
		require.NoError(t, exe.Default.Package(info, &buf))
		raw := buf.Bytes()
		if len(raw)%8 == 0 && rawAligned == nil {
			rawAligned = append([]byte(nil), raw...)
		}
		if len(raw)%8 != 0 && rawUnaligned == nil {
			rawUnaligned = append([]byte(nil), raw...)
		}
	}
	require.NotNil(t, rawAligned, "could not build aligned installer")
	require.NotNil(t, rawUnaligned, "could not build unaligned installer")

	for name, raw := range map[string][]byte{"aligned": rawAligned, "unaligned": rawUnaligned} {
		t.Run(name, func(t *testing.T) {
			footer := raw[len(raw)-exeformat.FooterSize:]
			size := int64(binary.LittleEndian.Uint64(footer[len(exeformat.FooterMagic):]))
			wantOffset := int64(len(raw)) - int64(exeformat.FooterSize) - size
			signed := appendSignedPayload(t, raw, 16)
			gotOffset, gotSize, err := exeformat.LocatePayload(bytes.NewReader(signed), int64(len(signed)))
			require.NoError(t, err)
			assert.Equal(t, wantOffset, gotOffset)
			assert.Equal(t, size, gotSize)
		})
	}
}

func appendSignedPayload(t *testing.T, raw []byte, certLen int) []byte {
	t.Helper()
	// Mirror Authenticode signing: align the certificate table to 8 bytes and
	// append it after the original file, then point the PE security data
	// directory at it.
	certOffset := (len(raw) + 7) &^ 7
	out := make([]byte, certOffset+certLen)
	copy(out, raw)
	for i := len(raw); i < certOffset; i++ {
		out[i] = 0xa5
	}
	copy(out[certOffset:], bytes.Repeat([]byte("CERT"), (certLen+3)/4))
	// Locate optional header data directory in the PE image.
	peOffset := int(binary.LittleEndian.Uint32(out[0x3c:]))
	optOffset := peOffset + 24
	magic := binary.LittleEndian.Uint16(out[optOffset:])
	dataDirOff := 96
	if magic == 0x20b {
		dataDirOff = 112
	}
	entry := optOffset + dataDirOff + 4*8
	binary.LittleEndian.PutUint32(out[entry:], uint32(certOffset))
	binary.LittleEndian.PutUint32(out[entry+4:], uint32(certLen))
	return out
}

func TestPackageErrors(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*nfpm.Info)
		wantErr string
	}{
		{
			name: "unsupported arch",
			mutate: func(i *nfpm.Info) {
				i.Arch = "386"
			},
			wantErr: "exe supports amd64 and arm64",
		},
		{
			name: "unsafe install dir",
			mutate: func(i *nfpm.Info) {
				i.EXE.InstallDir = "../escape"
			},
			wantErr: "install_dir",
		},
		{
			name: "symlink",
			mutate: func(i *nfpm.Info) {
				i.Contents = append(i.Contents, &files.Content{Type: files.TypeSymlink, Source: "/target", Destination: "/link"})
			},
			wantErr: "does not support symlinks",
		},
		{
			name: "escaping destination",
			mutate: func(i *nfpm.Info) {
				i.Contents = []*files.Content{{Source: "../testdata/fake", Destination: `C:\evil.exe`}}
			},
			wantErr: "must be a relative path",
		},
		{
			name: "case-insensitive duplicate",
			mutate: func(i *nfpm.Info) {
				i.Contents = []*files.Content{
					{Source: "../testdata/fake", Destination: "/App.exe"},
					{Source: "../testdata/fake", Destination: "/app.exe"},
				}
			},
			wantErr: "same Windows path",
		},
		{
			name: "reserved path",
			mutate: func(i *nfpm.Info) {
				i.Contents = []*files.Content{{Source: "../testdata/fake", Destination: "/" + exeformat.ManifestName}}
			},
			wantErr: "reserved",
		},
		{
			name: "bad script extension",
			mutate: func(i *nfpm.Info) {
				i.Scripts.PostInstall = "../testdata/postinstall.sh"
			},
			wantErr: ".ps1, .bat, or .cmd",
		},
		{
			name: "missing script",
			mutate: func(i *nfpm.Info) {
				i.Scripts.PreInstall = "does-not-exist.ps1"
			},
			wantErr: "preinstall",
		},
		{
			name: "install dir dot",
			mutate: func(i *nfpm.Info) {
				i.EXE.InstallDir = "./"
			},
			wantErr: "install_dir",
		},
		{
			name: "install dir collapses",
			mutate: func(i *nfpm.Info) {
				i.EXE.InstallDir = "ReviewDemo/.."
			},
			wantErr: "install_dir",
		},
		{
			name: "install dir reserved name",
			mutate: func(i *nfpm.Info) {
				i.EXE.InstallDir = "NUL"
			},
			wantErr: "install_dir",
		},
		{
			name: "trailing dot collision",
			mutate: func(i *nfpm.Info) {
				i.Contents = []*files.Content{
					{Source: "../testdata/fake", Destination: "/logs"},
					{Source: "../testdata/fake", Destination: "/logs."},
				}
			},
			wantErr: "ends with a space or dot",
		},
		{
			name: "trailing space invalid",
			mutate: func(i *nfpm.Info) {
				i.Contents = []*files.Content{{Source: "../testdata/fake", Destination: "/logs "}}
			},
			wantErr: "ends with a space or dot",
		},
		{
			name: "reserved device with extension",
			mutate: func(i *nfpm.Info) {
				i.Contents = []*files.Content{{Source: "../testdata/fake", Destination: "/NUL.txt"}}
			},
			wantErr: "reserved Windows device name",
		},
		{
			name: "invalid character",
			mutate: func(i *nfpm.Info) {
				i.Contents = []*files.Content{{Source: "../testdata/fake", Destination: "/a|b"}}
			},
			wantErr: "Windows forbids",
		},
		{
			name: "file and directory collision",
			mutate: func(i *nfpm.Info) {
				i.Contents = []*files.Content{
					{Source: "../testdata/fake", Destination: "/bin"},
					{Source: "../testdata/fake", Destination: "/bin/demo.txt"},
				}
			},
			wantErr: "file but also a directory",
		},
		{
			name: "case variant directory collision",
			mutate: func(i *nfpm.Info) {
				i.Contents = []*files.Content{
					{Source: "../testdata/fake", Destination: "/Bin"},
					{Source: "../testdata/fake", Destination: "/bin/demo.txt"},
				}
			},
			wantErr: "file but also a directory",
		},
		{
			name: "reserved state file",
			mutate: func(i *nfpm.Info) {
				i.Contents = []*files.Content{{Source: "../testdata/fake", Destination: "/" + exeformat.StateName}}
			},
			wantErr: "reserved",
		},
		{
			name: "reserved uninstaller",
			mutate: func(i *nfpm.Info) {
				i.Contents = []*files.Content{{Source: "../testdata/fake", Destination: "/" + exeformat.UninstallerName}}
			},
			wantErr: "reserved",
		},
		{
			name: "shortcut invalid name",
			mutate: func(i *nfpm.Info) {
				i.EXE.Shortcuts = []nfpm.EXEShortcut{{Name: "bad/name", Target: "/app.exe"}}
			},
			wantErr: "shortcut",
		},
		{
			name: "shortcut missing target",
			mutate: func(i *nfpm.Info) {
				i.EXE.Shortcuts = []nfpm.EXEShortcut{{Name: "App", Target: "/missing.exe"}}
			},
			wantErr: "does not match any installed file",
		},
		{
			name: "shortcut bad directory",
			mutate: func(i *nfpm.Info) {
				i.EXE.Shortcuts = []nfpm.EXEShortcut{{Name: "App", Target: "/app.exe", Directory: "somewhere"}}
			},
			wantErr: "start_menu or desktop",
		},
		{
			name: "shortcut duplicate",
			mutate: func(i *nfpm.Info) {
				i.EXE.Shortcuts = []nfpm.EXEShortcut{
					{Name: "App", Target: "/app.exe"},
					{Name: "app.lnk", Target: "/app.exe"},
				}
			},
			wantErr: "duplicates another shortcut",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info := exampleInfo(t)
			tt.mutate(info)
			var buf bytes.Buffer
			err := exe.Default.Package(info, &buf)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}
