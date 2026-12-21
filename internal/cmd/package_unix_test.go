//go:build !windows

package cmd_test

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/goreleaser/nfpm/v2"
	"github.com/goreleaser/nfpm/v2/files"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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

	// A relative symlink containing "alias/.." must be resolved in filesystem
	// order: alias points to store/sub, so the referent is store/result.deb.
	aliasDir := filepath.Join(dir, "aliastest")
	require.NoError(t, os.MkdirAll(filepath.Join(aliasDir, "store", "sub"), 0o755))
	require.NoError(t, os.Symlink(filepath.Join("store", "sub"), filepath.Join(aliasDir, "alias")))
	actualReferent := filepath.Join(aliasDir, "store", "result.deb")
	require.NoError(t, os.WriteFile(actualReferent, []byte("old"), 0o600))
	sibling := filepath.Join(aliasDir, "result.deb")
	targetLink := filepath.Join(aliasDir, "out.deb")
	require.NoError(t, os.Symlink("alias/../result.deb", targetLink))
	require.Zero(t, runCLITest(t, "pkg", "--config", configFile, "--packager", "deb", "--target", targetLink))
	li, err = os.Lstat(targetLink)
	require.NoError(t, err)
	assert.NotZero(t, li.Mode()&os.ModeSymlink, "aliased symlink target must stay a symlink")
	data, err = os.ReadFile(actualReferent)
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(data, []byte("!<arch>\n")), "actual referent must receive package")
	_, err = os.Stat(sibling)
	assert.ErrorIs(t, err, os.ErrNotExist, "lexically collapsed sibling must not be created")
}

func warmEXEStub(t *testing.T, configFile string) {
	t.Helper()
	target := filepath.Join(t.TempDir(), "warm.exe")
	require.Zero(t, runCLITest(t, "pkg", "--config", configFile, "--packager", "exe", "--target", target))
}

func TestCLIOutputModeMatchesUmask(t *testing.T) {
	oldUmask := syscall.Umask(0o022)
	defer syscall.Umask(oldUmask)
	dir := t.TempDir()
	payload := filepath.Join(dir, "app.txt")
	require.NoError(t, os.WriteFile(payload, []byte("payload"), 0o600))
	configFile := writeEXEConfig(t, nfpm.Config{Info: nfpm.Info{
		Name: "modetest", Arch: "amd64", Version: "1.0.0",
		Description: "mode test", Maintainer: "Tester",
		Overridables: nfpm.Overridables{
			Contents: files.Contents{{Source: payload, Destination: "/app.txt"}},
		},
	}})
	outDir := t.TempDir()
	t.Setenv("TMPDIR", outDir)
	out := filepath.Join(outDir, "modetest.deb")
	require.Zero(t, runCLITest(t, "pkg", "--config", configFile, "--packager", "deb", "--target", out))
	info, err := os.Stat(out)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
}

func TestCLIOutputModePreservedOnOverwrite(t *testing.T) {
	oldUmask := syscall.Umask(0o022)
	defer syscall.Umask(oldUmask)
	dir := t.TempDir()
	payload := filepath.Join(dir, "app.txt")
	require.NoError(t, os.WriteFile(payload, []byte("payload"), 0o600))
	configFile := writeEXEConfig(t, nfpm.Config{Info: nfpm.Info{
		Name: "modetest", Arch: "amd64", Version: "1.0.0",
		Description: "mode test", Maintainer: "Tester",
		Overridables: nfpm.Overridables{
			Contents: files.Contents{{Source: payload, Destination: "/app.txt"}},
		},
	}})
	outDir := t.TempDir()
	t.Setenv("TMPDIR", outDir)
	out := filepath.Join(outDir, "modetest.deb")
	require.NoError(t, os.WriteFile(out, []byte("old"), 0o600))
	require.NoError(t, os.Chmod(out, 0o600))
	require.Zero(t, runCLITest(t, "pkg", "--config", configFile, "--packager", "deb", "--target", out))
	info, err := os.Stat(out)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "overwriting must preserve existing mode")
}

func TestCLIOutputModePreservedOnOverwriteWithWriteOnlyStaging(t *testing.T) {
	dir := t.TempDir()
	payload := filepath.Join(dir, "app.txt")
	require.NoError(t, os.WriteFile(payload, []byte("payload"), 0o600))
	configFile := writeEXEConfig(t, nfpm.Config{Info: nfpm.Info{
		Name: "modetest", Arch: "amd64", Version: "1.0.0",
		Description: "mode test", Maintainer: "Tester",
		Overridables: nfpm.Overridables{
			Contents: files.Contents{{Source: payload, Destination: "/app.txt"}},
		},
	}})
	outDir := t.TempDir()
	t.Setenv("TMPDIR", outDir)
	out := filepath.Join(outDir, "modetest.deb")
	require.NoError(t, os.WriteFile(out, []byte("old"), 0o600))
	require.NoError(t, os.Chmod(out, 0o600))
	oldUmask := syscall.Umask(0o466)
	code := runCLITest(t, "pkg", "--config", configFile, "--packager", "deb", "--target", out)
	syscall.Umask(oldUmask)
	require.Zero(t, code)
	info, err := os.Stat(out)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "overwriting must preserve existing mode")
	data, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(data, []byte("!<arch>\n")))
	entries, err := os.ReadDir(outDir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "staging file must not remain after overwrite")
}

func TestCLIOutputModePreservedOnCrossVolumeOverwrite(t *testing.T) {
	if _, err := os.Stat("/dev/shm"); err != nil {
		t.Skip("/dev/shm not available")
	}
	for _, tc := range []struct {
		name  string
		mode  os.FileMode
		umask int
	}{
		{name: "readable", mode: 0o600, umask: 0o022},
		{name: "write-only", mode: 0o200, umask: 0o022},
		{name: "write-only staging", mode: 0o600, umask: 0o466},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			var dirStat, shmStat syscall.Stat_t
			require.NoError(t, syscall.Stat(dir, &dirStat))
			require.NoError(t, syscall.Stat("/dev/shm", &shmStat))
			if dirStat.Dev == shmStat.Dev {
				t.Skip("/dev/shm shares filesystem with temp dir")
			}
			shmDir, err := os.MkdirTemp("/dev/shm", "nfpm-test-")
			require.NoError(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(shmDir) })
			t.Setenv("TMPDIR", shmDir)
			payload := filepath.Join(dir, "app.txt")
			require.NoError(t, os.WriteFile(payload, []byte("payload"), 0o600))
			configFile := writeEXEConfig(t, nfpm.Config{Info: nfpm.Info{
				Name: "modetest", Arch: "amd64", Version: "1.0.0",
				Description: "mode test", Maintainer: "Tester",
				Overridables: nfpm.Overridables{
					Contents: files.Contents{{Source: payload, Destination: "/app.txt"}},
				},
			}})
			out := filepath.Join(dir, "modetest.deb")
			require.NoError(t, os.WriteFile(out, []byte("old"), 0o600))
			require.NoError(t, os.Chmod(out, tc.mode))
			oldUmask := syscall.Umask(tc.umask)
			code := runCLITest(t, "pkg", "--config", configFile, "--packager", "deb", "--target", out)
			syscall.Umask(oldUmask)
			require.Zero(t, code)
			info, err := os.Stat(out)
			require.NoError(t, err)
			assert.Equal(t, tc.mode, info.Mode().Perm(), "cross-volume overwrite must preserve existing mode")
			require.NoError(t, os.Chmod(out, 0o600))
			data, err := os.ReadFile(out)
			require.NoError(t, err)
			assert.True(t, bytes.HasPrefix(data, []byte("!<arch>\n")))
		})
	}
}

func TestCLIEXEOutputModePreservedOnOverwriteWithWriteOnlyStaging(t *testing.T) {
	dir := t.TempDir()
	payload := filepath.Join(dir, "app.txt")
	require.NoError(t, os.WriteFile(payload, []byte("payload"), 0o600))
	configFile := writeEXEConfig(t, nfpm.Config{Info: nfpm.Info{
		Name: "modetest", Arch: "amd64", Version: "1.0.0",
		Description: "mode test", Maintainer: "Tester",
		Overridables: nfpm.Overridables{
			Contents: files.Contents{{Source: payload, Destination: "/app.txt"}},
			EXE:      nfpm.EXE{InstallDir: "modetest"},
		},
	}})
	warmEXEStub(t, configFile)
	outDir := t.TempDir()
	t.Setenv("TMPDIR", outDir)
	out := filepath.Join(outDir, "modetest.exe")
	require.NoError(t, os.WriteFile(out, []byte("old"), 0o600))
	require.NoError(t, os.Chmod(out, 0o600))
	oldUmask := syscall.Umask(0o466)
	code := runCLITest(t, "pkg", "--config", configFile, "--packager", "exe", "--target", out)
	syscall.Umask(oldUmask)
	require.Zero(t, code)
	info, err := os.Stat(out)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "overwriting must preserve existing mode")
	data, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(data, []byte("MZ")))
	entries, err := os.ReadDir(outDir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "staging file must not remain after overwrite")
}

func TestCLIEXEOutputModePreservedOnCrossVolumeOverwrite(t *testing.T) {
	if _, err := os.Stat("/dev/shm"); err != nil {
		t.Skip("/dev/shm not available")
	}
	for _, tc := range []struct {
		name  string
		mode  os.FileMode
		umask int
	}{
		{name: "readable", mode: 0o600, umask: 0o022},
		{name: "write-only", mode: 0o200, umask: 0o022},
		{name: "write-only staging", mode: 0o600, umask: 0o466},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			var dirStat, shmStat syscall.Stat_t
			require.NoError(t, syscall.Stat(dir, &dirStat))
			require.NoError(t, syscall.Stat("/dev/shm", &shmStat))
			if dirStat.Dev == shmStat.Dev {
				t.Skip("/dev/shm shares filesystem with temp dir")
			}
			shmDir, err := os.MkdirTemp("/dev/shm", "nfpm-test-")
			require.NoError(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(shmDir) })
			t.Setenv("TMPDIR", shmDir)
			payload := filepath.Join(dir, "app.txt")
			require.NoError(t, os.WriteFile(payload, []byte("payload"), 0o600))
			configFile := writeEXEConfig(t, nfpm.Config{Info: nfpm.Info{
				Name: "modetest", Arch: "amd64", Version: "1.0.0",
				Description: "mode test", Maintainer: "Tester",
				Overridables: nfpm.Overridables{
					Contents: files.Contents{{Source: payload, Destination: "/app.txt"}},
					EXE:      nfpm.EXE{InstallDir: "modetest"},
				},
			}})
			warmEXEStub(t, configFile)
			out := filepath.Join(dir, "modetest.exe")
			require.NoError(t, os.WriteFile(out, []byte("old"), 0o600))
			require.NoError(t, os.Chmod(out, tc.mode))
			oldUmask := syscall.Umask(tc.umask)
			code := runCLITest(t, "pkg", "--config", configFile, "--packager", "exe", "--target", out)
			syscall.Umask(oldUmask)
			require.Zero(t, code)
			info, err := os.Stat(out)
			require.NoError(t, err)
			assert.Equal(t, tc.mode, info.Mode().Perm(), "cross-volume overwrite must preserve existing mode")
			require.NoError(t, os.Chmod(out, 0o600))
			data, err := os.ReadFile(out)
			require.NoError(t, err)
			assert.True(t, bytes.HasPrefix(data, []byte("MZ")))
		})
	}
}

func TestCLIOverwriteDebPreservesHardLink(t *testing.T) {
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
	outDir := t.TempDir()
	out := filepath.Join(outDir, "linktest.deb")
	mirror := filepath.Join(outDir, "mirror.deb")
	require.NoError(t, os.WriteFile(out, []byte("old"), 0o600))
	require.NoError(t, os.Link(out, mirror))
	require.Zero(t, runCLITest(t, "pkg", "--config", configFile, "--packager", "deb", "--target", out))
	outInfo, err := os.Stat(out)
	require.NoError(t, err)
	mirrorInfo, err := os.Stat(mirror)
	require.NoError(t, err)
	assert.True(t, os.SameFile(outInfo, mirrorInfo), "overwriting must keep the existing hard link")
	for _, name := range []string{out, mirror} {
		data, err := os.ReadFile(name)
		require.NoError(t, err)
		assert.True(t, bytes.HasPrefix(data, []byte("!<arch>\n")), "%s must contain the new package", name)
	}
}
