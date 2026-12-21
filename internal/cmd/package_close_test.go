package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDoPackageCloseFailure(t *testing.T) {
	for _, tc := range []struct {
		name         string
		packager     string
		ext          string
		preserveOld  bool
		newPackageAt string
		extraConfig  string
	}{
		{name: "deb", packager: "deb", ext: ".deb", newPackageAt: "!<arch>\n"},
		{name: "apk", packager: "apk", ext: ".apk", newPackageAt: "\x1f\x8b"},
		{name: "archlinux", packager: "archlinux", ext: ".pkg.tar.zst", newPackageAt: "\x28\xb5\x2f\xfd"},
		{name: "ipk", packager: "ipk", ext: ".ipk", newPackageAt: "\x1f\x8b"},
		{name: "msi", packager: "msi", ext: ".msi", newPackageAt: "\xd0\xcf\x11\xe0"},
		{name: "msix", packager: "msix", ext: ".msix", newPackageAt: "PK", extraConfig: "msix:\n  publisher: CN=TestCompany\n  properties:\n    logo: Assets/logo.png\n  applications:\n    - id: App\n      executable: app.txt\n"},
		{name: "rpm", packager: "rpm", ext: ".rpm", newPackageAt: "\xed\xab\xee\xdb"},
		{name: "srpm", packager: "srpm", ext: ".src.rpm", newPackageAt: "\xed\xab\xee\xdb"},
		{name: "exe", packager: "exe", ext: ".exe", preserveOld: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			payload := filepath.Join(dir, "app.txt")
			require.NoError(t, os.WriteFile(payload, []byte("payload"), 0o600))
			configFile := filepath.Join(dir, "nfpm.yaml")
			require.NoError(t, os.WriteFile(configFile, []byte(fmt.Sprintf(
				"name: modetest\narch: amd64\nversion: 1.0.0\ndescription: test\nmaintainer: Tester\ncontents:\n  - src: %q\n    dst: /app.txt\nexe:\n  install_dir: modetest\n%s",
				filepath.ToSlash(payload), tc.extraConfig,
			)), 0o600))
			target := filepath.Join(dir, "modetest"+tc.ext)
			require.NoError(t, os.WriteFile(target, []byte("old"), 0o600))
			require.NoError(t, os.Chmod(target, 0o600))
			before, err := os.Stat(target)
			require.NoError(t, err)

			oldClose := closeStagingFile
			closeStagingFile = func(f *os.File) error {
				_ = f.Close()
				return errors.New("close failed")
			}
			defer func() { closeStagingFile = oldClose }()

			err = doPackage(configFile, target, tc.packager)
			require.ErrorContains(t, err, "close failed")

			data, err := os.ReadFile(target)
			require.NoError(t, err)
			if tc.preserveOld {
				assert.Equal(t, "old", string(data), "staging close failure must leave the existing target intact")
			} else {
				assert.True(t, bytes.HasPrefix(data, []byte(tc.newPackageAt)), "in-place close failure must report the error after writing")
			}
			info, err := os.Stat(target)
			require.NoError(t, err)
			assert.Equal(t, before.Mode().Perm(), info.Mode().Perm())
		})
	}
}
