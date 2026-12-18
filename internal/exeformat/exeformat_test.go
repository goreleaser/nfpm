package exeformat

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
