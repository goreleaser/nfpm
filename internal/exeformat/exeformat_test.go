package exeformat

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsReservedPath(t *testing.T) {
	for _, path := range []string{
		"nfpm-manifest.json",
		"nfpm-manifest.json/child.txt",
		".nfpm-state.json",
		".nfpm-state.json/child.txt",
		"uninstall.exe",
		"uninstall.exe/child.txt",
		".nfpm-scripts",
		".nfpm-scripts/preinstall.ps1",
		"UNINSTALL.EXE/Child.txt",
	} {
		assert.True(t, IsReservedPath(path), path)
	}
	for _, path := range []string{
		"app.exe",
		"docs/uninstall.exe",
		"data/.nfpm-state.json",
		"scripts/preinstall.ps1",
	} {
		assert.False(t, IsReservedPath(path), path)
	}
}

func TestValidateConfigPath(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "absolute", input: `C:\ProgramData\MyApp`, want: `C:\ProgramData\MyApp`},
		{name: "slashes normalized", input: `D:/data/config`, want: `D:\data\config`},
		{name: "env prefix", input: `%APPDATA%\MyApp`, want: `%APPDATA%\MyApp`},
		{name: "env nested", input: `%LOCALAPPDATA%\Vendor\App\config`, want: `%LOCALAPPDATA%\Vendor\App\config`},
		{name: "env with parentheses", input: `%ProgramFiles(x86)%\Vendor\App`, want: `%ProgramFiles(x86)%\Vendor\App`},
		{name: "trailing slash trimmed", input: `C:\MyApp\config\`, want: `C:\MyApp\config`},
		{name: "empty", input: ``, wantErr: true},
		{name: "relative", input: `config\app`, wantErr: true},
		{name: "drive root", input: `C:\`, wantErr: true},
		{name: "drive without path", input: `C:`, wantErr: true},
		{name: "env root only", input: `%APPDATA%`, wantErr: true},
		{name: "env bad reference", input: `%APPDATA`, wantErr: true},
		{name: "env no separator", input: `%APPDATA%foo`, wantErr: true},
		{name: "relative component", input: `C:\MyApp\..\Windows`, wantErr: true},
		{name: "invalid character", input: `C:\MyApp\bad|name`, wantErr: true},
		{name: "reserved device", input: `C:\MyApp\NUL`, wantErr: true},
		{name: "reserved device with extension", input: `C:\MyApp\con.txt`, wantErr: true},
		{name: "trailing space", input: `C:\MyApp\App \data`, wantErr: true},
		{name: "trailing dot", input: `C:\MyApp\App.\data`, wantErr: true},
		{name: "alternate data stream", input: `C:\MyApp\file:stream`, wantErr: true},
		{name: "invalid env name", input: `%BAD NAME%\App`, wantErr: true},
		{name: "reserved env component", input: `%APPDATA%\NUL`, wantErr: true},
		{name: "nested env reference in component", input: `C:\MyApp\%OTHER%`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ValidateConfigPath(tt.input)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
