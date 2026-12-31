package cmd_test

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	goversion "github.com/caarlos0/go-version"
	"github.com/goreleaser/nfpm/v2"
	"github.com/goreleaser/nfpm/v2/files"
	"github.com/goreleaser/nfpm/v2/internal/cmd"
	"github.com/goreleaser/nfpm/v2/internal/exeformat"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func writeEXEConfig(t *testing.T, config nfpm.Config) string {
	t.Helper()
	data, err := yaml.Marshal(config)
	require.NoError(t, err)
	configFile := filepath.Join(t.TempDir(), "nfpm.yaml")
	require.NoError(t, os.WriteFile(configFile, data, 0o600))
	return configFile
}

func TestEXECLIPackage(t *testing.T) {
	dir := t.TempDir()
	payload := filepath.Join(t.TempDir(), "app.exe")
	require.NoError(t, os.WriteFile(payload, []byte("payload"), 0o600))
	configFile := writeEXEConfig(t, nfpm.Config{Info: nfpm.Info{
		Name: "artifact", Arch: "amd64", Version: "1.2.3",
		Overridables: nfpm.Overridables{
			Contents: files.Contents{{Source: payload, Destination: "/app.exe"}},
			EXE:      nfpm.EXE{InstallDir: "Artifact"},
		},
	}})

	exited := false
	cmd.Execute(goversion.Info{}, func(int) { exited = true },
		[]string{"pkg", "--config", configFile, "--packager", "exe", "--target", dir})
	assert.False(t, exited)

	matches, err := filepath.Glob(filepath.Join(dir, "*.exe"))
	require.NoError(t, err)
	require.Len(t, matches, 1)
	out, err := os.ReadFile(matches[0])
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(out, []byte("MZ")), "output should be a PE executable")
}

func TestEXETargetIsInputPreserved(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "Demo.exe")
	original := []byte("original input bytes")
	require.NoError(t, os.WriteFile(input, original, 0o600))
	configFile := writeEXEConfig(t, nfpm.Config{Info: nfpm.Info{
		Name: "Demo", Arch: "amd64", Version: "1.2.3",
		Overridables: nfpm.Overridables{
			Contents: files.Contents{{Source: input, Destination: "/app.exe"}},
			EXE:      nfpm.EXE{InstallDir: "Demo"},
		},
	}})

	code := 0
	cmd.Execute(goversion.Info{}, func(c int) { code = c },
		[]string{"pkg", "--config", configFile, "--packager", "exe", "--target", input})
	assert.NotZero(t, code)
	after, err := os.ReadFile(input)
	require.NoError(t, err)
	assert.Equal(t, original, after)
}

func TestEXEGlobDoesNotCaptureOutput(t *testing.T) {
	dir := t.TempDir()
	payload := filepath.Join(dir, "payload.exe")
	require.NoError(t, os.WriteFile(payload, []byte("payload"), 0o600))
	configFile := writeEXEConfig(t, nfpm.Config{Info: nfpm.Info{
		Name: "artifact", Arch: "amd64", Version: "1.2.3",
		Overridables: nfpm.Overridables{
			Contents: files.Contents{{Source: filepath.Join(dir, "*.exe"), Destination: "/"}},
			EXE:      nfpm.EXE{InstallDir: "Artifact"},
		},
	}})

	code := 0
	cmd.Execute(goversion.Info{}, func(c int) { code = c },
		[]string{"pkg", "--config", configFile, "--packager", "exe", "--target", dir + string(os.PathSeparator)})
	require.Zero(t, code)

	matches, err := filepath.Glob(filepath.Join(dir, "artifact_*.exe"))
	require.NoError(t, err)
	require.Len(t, matches, 1)
	outputPath := matches[0]
	outputBefore, err := os.ReadFile(outputPath)
	require.NoError(t, err)

	f, err := os.Open(outputPath)
	require.NoError(t, err)
	defer f.Close()
	st, err := f.Stat()
	require.NoError(t, err)
	offset, size, err := exeformat.LocatePayload(f, st.Size())
	require.NoError(t, err)
	data, err := io.ReadAll(io.NewSectionReader(f, offset, size))
	require.NoError(t, err)
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	require.NoError(t, err)
	names := map[string]bool{}
	for _, zf := range zr.File {
		names[zf.Name] = true
	}
	assert.True(t, names["payload.exe"])
	for name := range names {
		if name == exeformat.ManifestName {
			continue
		}
		assert.Equal(t, "payload.exe", name)
	}
	var manifest exeformat.Manifest
	for _, zf := range zr.File {
		if zf.Name != exeformat.ManifestName {
			continue
		}
		rc, err := zf.Open()
		require.NoError(t, err)
		require.NoError(t, json.NewDecoder(rc).Decode(&manifest))
		require.NoError(t, rc.Close())
	}
	assert.Equal(t, "artifact", manifest.Name)

	// A second run finds the existing installer through the glob and must
	// reject the target/input alias without overwriting the existing output.
	cmd.Execute(goversion.Info{}, func(c int) { code = c },
		[]string{"pkg", "--config", configFile, "--packager", "exe", "--target", dir + string(os.PathSeparator)})
	assert.NotZero(t, code)
	outputAfter, err := os.ReadFile(outputPath)
	require.NoError(t, err)
	assert.Equal(t, outputBefore, outputAfter)
}

func TestEXEFailurePreservesExistingTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "out.exe")
	original := []byte("existing output")
	require.NoError(t, os.WriteFile(target, original, 0o600))
	configFile := writeEXEConfig(t, nfpm.Config{Info: nfpm.Info{
		Name: "artifact", Arch: "amd64", Version: "1.2.3",
		Overridables: nfpm.Overridables{
			Contents: files.Contents{{Source: filepath.Join(dir, "missing.exe"), Destination: "/app.exe"}},
			EXE:      nfpm.EXE{InstallDir: "Artifact"},
		},
	}})

	code := 0
	cmd.Execute(goversion.Info{}, func(c int) { code = c },
		[]string{"pkg", "--config", configFile, "--packager", "exe", "--target", target})
	assert.NotZero(t, code)
	after, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, original, after)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "out.exe", entries[0].Name())
}

func TestEXERejectsTargetAsIconOrScriptInput(t *testing.T) {
	dir := t.TempDir()
	payload := filepath.Join(dir, "app.exe")
	require.NoError(t, os.WriteFile(payload, []byte("payload"), 0o600))

	t.Run("icon", func(t *testing.T) {
		icon := filepath.Join(dir, "app.ico")
		original := []byte("original icon bytes")
		require.NoError(t, os.WriteFile(icon, original, 0o600))
		configFile := writeEXEConfig(t, nfpm.Config{Info: nfpm.Info{
			Name: "artifact", Arch: "amd64", Version: "1.2.3",
			Overridables: nfpm.Overridables{
				Contents: files.Contents{{Source: payload, Destination: "/app.exe"}},
				EXE:      nfpm.EXE{InstallDir: "Artifact", Icon: icon},
			},
		}})
		code := 0
		cmd.Execute(goversion.Info{}, func(c int) { code = c },
			[]string{"pkg", "--config", configFile, "--packager", "exe", "--target", icon})
		assert.NotZero(t, code)
		after, err := os.ReadFile(icon)
		require.NoError(t, err)
		assert.Equal(t, original, after)
	})

	t.Run("script", func(t *testing.T) {
		script := filepath.Join(dir, "post.bat")
		original := []byte("@echo off\r\n")
		require.NoError(t, os.WriteFile(script, original, 0o600))
		configFile := writeEXEConfig(t, nfpm.Config{Info: nfpm.Info{
			Name: "artifact", Arch: "amd64", Version: "1.2.3",
			Overridables: nfpm.Overridables{
				Contents: files.Contents{{Source: payload, Destination: "/app.exe"}},
				Scripts:  nfpm.Scripts{PostInstall: script},
				EXE:      nfpm.EXE{InstallDir: "Artifact"},
			},
		}})
		code := 0
		cmd.Execute(goversion.Info{}, func(c int) { code = c },
			[]string{"pkg", "--config", configFile, "--packager", "exe", "--target", script})
		assert.NotZero(t, code)
		after, err := os.ReadFile(script)
		require.NoError(t, err)
		assert.Equal(t, original, after)
	})
}
