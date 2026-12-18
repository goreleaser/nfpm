// Generate focused native Windows fixtures through nFPM's public packager.
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/goreleaser/nfpm/v2"
	"github.com/goreleaser/nfpm/v2/files"
	"github.com/goreleaser/nfpm/v2/msi"
)

func main() {
	if err := generate(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func generate() error {
	for version, value := range map[string]string{"1.0.0": "old", "2.0.0": "new"} {
		info := nfpm.WithDefaults(&nfpm.Info{
			Name: "NfpmMsiEnvironment", Version: version, Arch: "amd64", Vendor: "nFPM",
			Overridables: nfpm.Overridables{
				Contents: files.Contents{
					// A system file sorting first: its component is permanent,
					// so it must not own the variables.
					{Source: "testdata/whatever.conf", Destination: "/Windows/nfpm-msi-environment.txt"},
					{Source: filepath.Join("dist", "testapp.exe"), Destination: "/zzz/app.exe"},
				},
				MSI: nfpm.MSI{
					FileVersions: map[string]string{"/zzz/app.exe": ""},
					Environment: []nfpm.MSIEnvironment{
						{Name: "PATH", Value: "[INSTALLFOLDER]", Mode: "append"},
						{Name: "NFPM_MSI_SET", Value: value},
						{Name: "NFPM_MSI_APPEND", Value: "added", Mode: "append"},
						{Name: "NFPM_MSI_PREPEND", Value: "added", Mode: "prepend"},
					},
				},
			},
		})
		if err := write("environment-"+value, info); err != nil {
			return err
		}
		// a user cannot write into the system folder
		info.MSI.PerUser = true
		info.Contents = info.Contents[1:]
		if err := write("environment-user-"+value, info); err != nil {
			return err
		}
	}
	for _, fixture := range []struct {
		file, product, version, override, arch, source string
		allowSame                                      bool
	}{
		{"equal-rc", "NfpmMsiEqual", "1.2.3-rc1", "", "x64", "testapp.exe", false},
		{"equal-final-blocked", "NfpmMsiEqual", "1.2.3", "", "x64", "testapp-newer.exe", false},
		{"equal-final-allowed", "NfpmMsiEqual", "1.2.3", "", "x64", "testapp-newer.exe", true},
		{"override-rc", "NfpmMsiOverride", "2024.1.0-rc1", "24.1.0", "x64", "testapp.exe", false},
		{"override-final", "NfpmMsiOverride", "2024.1.0", "24.1.0", "x64", "testapp-newer.exe", true},
		{"arch-intel", "NfpmMsiArch", "1.0.0", "", "intel", "testapp.exe", false},
		{"arch-x86", "NfpmMsiArch", "2.0.0", "", "x86", "testapp-newer.exe", false},
		{"rebuild-old", "NfpmMsiRebuild", "1.2.3+build.1", "", "x64", "testapp.exe", true},
		{"rebuild-new", "NfpmMsiRebuild", "1.2.3+build.2", "", "x64", "testapp-newer.exe", true},
		{"location-old", "NfpmMsiLocation", "1.0.0", "", "x64", "testapp.exe", false},
		{"location-new", "NfpmMsiLocation", "2.0.0", "", "x64", "testapp-newer.exe", false},
	} {
		info := nfpm.WithDefaults(&nfpm.Info{
			Name: fixture.product, Version: fixture.version, Arch: "amd64", Vendor: "nFPM",
			Overridables: nfpm.Overridables{
				Contents: files.Contents{{Source: filepath.Join("dist", fixture.source), Destination: "/app.exe"}},
				MSI: nfpm.MSI{
					Arch: fixture.arch, Version: fixture.override,
					FileVersions: map[string]string{"/app.exe": ""},
					Upgrade:      nfpm.MSIUpgrade{AllowSameVersion: fixture.allowSame},
				},
			},
		})
		if err := write(fixture.file, info); err != nil {
			return err
		}
	}
	return nil
}

func write(name string, info *nfpm.Info) error {
	f, err := os.Create(filepath.Join("dist", name+".msi"))
	if err != nil {
		return err
	}
	err = msi.Default.Package(info, f)
	closeErr := f.Close()
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return closeErr
}
