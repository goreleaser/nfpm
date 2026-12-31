//go:build !windows

package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeStagingForTest(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte("new"), 0o644))
}

func TestCommitOutputAppliesModeBeforePublish(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "out.deb")
	require.NoError(t, os.WriteFile(target, []byte("old"), 0o600))
	require.NoError(t, os.Chmod(target, 0o600))
	tmpName := filepath.Join(dir, "staged.tmp")
	writeStagingForTest(t, tmpName)

	chmodCalled := false
	err := commitOutputWithChmod(tmpName, target, func(name string, mode os.FileMode) error {
		chmodCalled = true
		assert.Equal(t, tmpName, name)
		assert.Equal(t, os.FileMode(0o600), mode)
		before, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Equal(t, "old", string(before), "target must not be replaced before mode is applied")
		return os.Chmod(name, mode)
	})
	require.NoError(t, err)
	assert.True(t, chmodCalled)

	info, err := os.Stat(target)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "new", string(data))
}

func TestCommitOutputChmodFailureLeavesExistingTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "out.deb")
	require.NoError(t, os.WriteFile(target, []byte("old"), 0o600))
	require.NoError(t, os.Chmod(target, 0o600))
	tmpName := filepath.Join(dir, "staged.tmp")
	writeStagingForTest(t, tmpName)

	chmodErr := errors.New("chmod failed")
	err := commitOutputWithChmod(tmpName, target, func(string, os.FileMode) error {
		return chmodErr
	})
	require.ErrorIs(t, err, chmodErr)

	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "old", string(data), "failed mode change must leave the old output intact")
	info, err := os.Stat(target)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}
