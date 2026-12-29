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

	// Installed as a standard user by verify-msi-nested.ps1.
	for file, version := range map[string]string{
		"foo-user-nested":     "1.0.0",
		"foo-user-nested-new": "2.0.0",
	} {
		info := nfpm.WithDefaults(&nfpm.Info{
			Name: "NfpmMsiNested", Version: version, Arch: "amd64", Vendor: "nFPM",
			Overridables: nfpm.Overridables{
				Contents: files.Contents{
					{Source: filepath.Join("dist", "testapp.exe"), Destination: "/app.exe"},
					{Source: filepath.Join("dist", "testapp.exe"), Destination: "/tools/bin/app.exe"},
				},
				MSI: nfpm.MSI{
					PerUser: true, InstallDir: `NfpmMsiVendor\Suite\NfpmMsiNested`,
					FileVersions: map[string]string{"/app.exe": "", "/tools/bin/app.exe": ""},
				},
			},
		})
		if err := write(file, info); err != nil {
			return err
		}
	}
	return nil
}

func write(file string, info *nfpm.Info) error {
	f, err := os.Create(filepath.Join("dist", file+".msi"))
	if err != nil {
		return err
	}
	err = msi.Default.Package(info, f)
	closeErr := f.Close()
	if err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	return closeErr
}
