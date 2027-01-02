package deb

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateVersion(t *testing.T) {
	for _, version := range []string{
		"1.0.0",
		"1:1.0.0",
		"1.0.0-1",
		"1.0.0~rc1",
		"1.0.0+meta",
		"1.0.0~rc1+meta-2",
		"1.0.0-1-2",
		"2",
	} {
		t.Run("valid "+version, func(t *testing.T) {
			require.NoError(t, validateVersion(version))
		})
	}

	for _, version := range []string{
		"",
		"1.0 beta",
		"1.0.0 ",
		"1.0-1-",
		"v1.0.0",
		"1.0:0",
		":1.0.0",
		"x:1.0.0",
		"1.0.0-1 beta",
	} {
		t.Run("invalid "+version, func(t *testing.T) {
			require.Error(t, validateVersion(version))
		})
	}
}

func TestPackageRejectsInvalidVersion(t *testing.T) {
	info := exampleInfo()
	info.Version = "1.0 beta"

	err := Default.Package(info, io.Discard)
	require.Error(t, err)
	require.Contains(t, err.Error(), "must not contain spaces")
}
