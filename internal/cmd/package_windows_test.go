//go:build windows

package cmd_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/goreleaser/nfpm/v2"
	"github.com/goreleaser/nfpm/v2/files"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCLIOutputOverwriteLeavesNoStagingFile(t *testing.T) {
	for _, packager := range []struct {
		name  string
		ext   string
		magic string
		exe   bool
	}{
		{name: "deb", ext: ".deb", magic: "!<arch>\n"},
		{name: "exe", ext: ".exe", magic: "MZ", exe: true},
	} {
		t.Run(packager.name, func(t *testing.T) {
			for _, tt := range []struct {
				name        string
				destination string
				glob        bool
			}{
				{name: "literal", destination: "/app.txt"},
				{name: "glob", destination: "/app/", glob: true},
			} {
				t.Run(tt.name, func(t *testing.T) {
					dir := t.TempDir()
					payload := filepath.Join(dir, "app.txt")
					require.NoError(t, os.WriteFile(payload, []byte("payload"), 0o600))
					source := payload
					if tt.glob {
						source = filepath.Join(dir, "*.txt")
					}
					overridables := nfpm.Overridables{
						Contents: files.Contents{{Source: source, Destination: tt.destination}},
					}
					if packager.exe {
						overridables.EXE = nfpm.EXE{InstallDir: "modetest"}
					}
					configFile := writeEXEConfig(t, nfpm.Config{Info: nfpm.Info{
						Name: "modetest", Arch: "amd64", Version: "1.0.0",
						Description: "mode test", Maintainer: "Tester",
						Overridables: overridables,
					}})
					outDir := t.TempDir()
					t.Setenv("TMP", outDir)
					t.Setenv("TEMP", outDir)
					t.Setenv("TMPDIR", outDir)
					out := filepath.Join(outDir, "modetest"+packager.ext)
					require.NoError(t, os.WriteFile(out, []byte("old"), 0o600))
					require.NoError(t, os.Chmod(out, 0o600))
					require.Zero(t, runCLITest(t, "pkg", "--config", configFile, "--packager", packager.name, "--target", out))
					data, err := os.ReadFile(out)
					require.NoError(t, err)
					assert.True(t, bytes.HasPrefix(data, []byte(packager.magic)))
					entries, err := os.ReadDir(outDir)
					require.NoError(t, err)
					require.Len(t, entries, 1, "original staging file must be removed after overwrite")
					assert.Equal(t, filepath.Base(out), entries[0].Name())
				})
			}
		})
	}
}
