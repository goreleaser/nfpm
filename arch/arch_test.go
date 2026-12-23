package arch

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goreleaser/nfpm/v2"
	"github.com/goreleaser/nfpm/v2/files"
	"github.com/klauspost/compress/zstd"
	"github.com/klauspost/pgzip"
	"github.com/stretchr/testify/require"
)

var mtime = time.Date(2023, 11, 5, 23, 15, 17, 0, time.UTC)

func exampleInfo() *nfpm.Info {
	return nfpm.WithDefaults(&nfpm.Info{
		Name:        "foo-test",
		Arch:        "amd64",
		Description: "Foo does things",
		Priority:    "extra",
		Maintainer:  "Carlos A Becker <pkg@carlosbecker.com>",
		Version:     "1.0.0",
		Prerelease:  "beta-1",
		Section:     "default",
		Homepage:    "http://carlosbecker.com",
		Vendor:      "nope",
		License:     "MIT",
		Overridables: nfpm.Overridables{
			Depends: []string{
				"bash",
			},
			Recommends: []string{
				"git",
			},
			Suggests: []string{
				"fish",
			},
			Replaces: []string{
				"svn",
			},
			Provides: []string{
				"bzr",
			},
			Conflicts: []string{
				"zsh",
			},
			Contents: []*files.Content{
				{
					Source:      "../testdata/fake",
					Destination: "/usr/bin/fake",
				},
				{
					Source:      "../testdata/whatever.conf",
					Destination: "/etc/fake/fake.conf",
					Type:        files.TypeConfig,
				},
				{
					Destination: "/var/log/whatever",
					Type:        files.TypeDir,
				},
				{
					Destination: "/usr/share/whatever",
					Type:        files.TypeDir,
				},
				{
					Source:      "/etc/fake/fake.conf",
					Destination: "/etc/fake/fake-link.conf",
					Type:        files.TypeSymlink,
				},
				{
					Source:      "../testdata/something",
					Destination: "/etc/something",
				},
			},
			Scripts: nfpm.Scripts{
				PreInstall:  "../testdata/scripts/preinstall.sh",
				PostInstall: "../testdata/scripts/postinstall.sh",
				PreRemove:   "../testdata/scripts/preremove.sh",
				PostRemove:  "../testdata/scripts/postremove.sh",
			},
			ArchLinux: nfpm.ArchLinux{
				Scripts: nfpm.ArchLinuxScripts{
					PreUpgrade:  "../testdata/scripts/preupgrade.sh",
					PostUpgrade: "../testdata/scripts/postupgrade.sh",
				},
			},
		},
	})
}

func TestConventionalExtension(t *testing.T) {
	require.Equal(t, ".pkg.tar.zst", Default.ConventionalExtension())
}

func TestArch(t *testing.T) {
	for _, arch := range []string{"386", "amd64", "arm64", "riscv64", "ppc64", "ppc64le"} {
		t.Run(arch, func(t *testing.T) {
			info := exampleInfo()
			info.Arch = arch
			err := Default.Package(info, io.Discard)
			require.NoError(t, err)
		})
	}
}

func TestWriteKVPairNewlines(t *testing.T) {
	for _, tt := range []struct {
		name  string
		key   string
		value string
	}{
		{"key LF", "key\ninjected", "value"},
		{"key CR", "key\rinjected", "value"},
		{"empty value with invalid key", "key\ninjected", ""},
		{"value LF", "key", "value\ninjected"},
		{"value CR", "key", "value\rinjected"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			require.Error(t, writeKVPair(&buf, tt.key, tt.value))
			require.Empty(t, buf.String())
		})
	}
}

func TestArchPackageNewlines(t *testing.T) {
	for name, char := range map[string]string{"LF": "\n", "CR": "\r"} {
		t.Run(name, func(t *testing.T) {
			t.Run("metadata", func(t *testing.T) {
				info := exampleInfo()
				info.Homepage = "https://example.com/" + char + "injected"
				err := Default.Package(info, io.Discard)
				require.ErrorContains(t, err, "url")
			})
			t.Run("backup", func(t *testing.T) {
				info := exampleInfo()
				destination := "/etc/fake" + char + "injected"
				info.Contents[1].Destination = destination
				err := Default.Package(info, io.Discard)
				require.ErrorContains(t, err, `"backup"`)
				require.ErrorContains(t, err, fmt.Sprintf("%q", files.AsRelativePath(destination)))
			})
		})
	}
}

func TestArchDescriptionNewlines(t *testing.T) {
	for name, newline := range map[string]string{"LF": "\n", "CRLF": "\r\n", "CR": "\r"} {
		t.Run(name, func(t *testing.T) {
			info := exampleInfo()
			info.Description = "first" + newline + "second"
			pkginfoData, err := makeTestPkginfo(t, info)
			require.NoError(t, err)
			require.Equal(t, "first second", extractPkginfoFields(pkginfoData)["pkgdesc"])
		})
	}
}

func TestArchPlatform(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "test*.pkg.tar.zstd")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.Close()) })
	info := exampleInfo()
	info.Platform = "darwin"
	err = Default.Package(info, f)
	require.Error(t, err)
}

func TestArchNoFiles(t *testing.T) {
	info := exampleInfo()
	info.Contents = nil
	info.Scripts = nfpm.Scripts{}
	info.ArchLinux = nfpm.ArchLinux{}
	err := Default.Package(info, io.Discard)
	require.NoError(t, err)
}

func TestArchReservedPaths(t *testing.T) {
	for _, tt := range []struct {
		destination string
		contentType string
	}{
		{"/.PKGINFO", files.TypeFile},
		{"/.BUILDINFO", files.TypeFile},
		{"/.MTREE", files.TypeFile},
		{"/.INSTALL", files.TypeFile},
		{"/.CHANGELOG", files.TypeFile},
		{"/.INSTALL", files.TypeSymlink},
		{"/.INSTALL/", files.TypeDir},
		{"/.INSTALL/payload", files.TypeFile},
		{".INSTALL", files.TypeFile},
		{"./.INSTALL", files.TypeFile},
		{"/usr/../.INSTALL", files.TypeFile},
		{"//.INSTALL", files.TypeFile},
	} {
		t.Run(tt.destination+"/"+tt.contentType, func(t *testing.T) {
			info := exampleInfo()
			info.Contents = files.Contents{{
				Source:      "../testdata/fake",
				Destination: tt.destination,
				Type:        tt.contentType,
			}}
			info.Scripts = nfpm.Scripts{}
			info.ArchLinux = nfpm.ArchLinux{}

			err := Default.Package(info, io.Discard)
			require.ErrorContains(t, err, "reserved archlinux metadata path")
		})
	}
}

func TestArchReservedTreePaths(t *testing.T) {
	for _, name := range []string{".PKGINFO", ".BUILDINFO", ".MTREE", ".INSTALL", ".CHANGELOG"} {
		t.Run(name, func(t *testing.T) {
			source := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(source, name), []byte("payload"), 0o644))

			for _, destination := range []string{"/", "/opt/app"} {
				t.Run(destination, func(t *testing.T) {
					info := exampleInfo()
					info.Contents = files.Contents{{
						Source:      source,
						Destination: destination,
						Type:        files.TypeTree,
					}}
					info.Scripts = nfpm.Scripts{}
					info.ArchLinux = nfpm.ArchLinux{}

					err := Default.Package(info, io.Discard)
					if destination == "/" {
						require.ErrorContains(t, err, "reserved archlinux metadata path")
						return
					}
					require.NoError(t, err)
				})
			}
		})
	}
}

func TestArchNoInfo(t *testing.T) {
	err := Default.Package(nfpm.WithDefaults(&nfpm.Info{}), io.Discard)
	require.Error(t, err)
}

func TestArchConventionalFileName(t *testing.T) {
	for arch, expectedArch := range map[string]string{
		"386":     "i686",
		"amd64":   "x86_64",
		"arm64":   "aarch64",
		"riscv64": "riscv64",
		"ppc64":   "powerpc64",
		"ppc64le": "powerpc64le",
	} {
		t.Run(arch, func(t *testing.T) {
			info := exampleInfo()
			info.Arch = arch
			name := Default.ConventionalFileName(info)
			require.Equal(
				t,
				"foo-test-1.0.0beta_1-1-"+expectedArch+".pkg.tar.zst",
				name,
			)
		})
	}
}

func TestArchPkginfoArch(t *testing.T) {
	for arch, expectedArch := range map[string]string{
		"ppc64":   "powerpc64",
		"ppc64le": "powerpc64le",
	} {
		t.Run(arch, func(t *testing.T) {
			info := exampleInfo()
			info.Arch = arch
			pkginfoData, err := makeTestPkginfo(t, info)
			require.NoError(t, err)
			fields := extractPkginfoFields(pkginfoData)
			require.Equal(t, expectedArch, fields["arch"])
		})
	}
}

func TestArchPkginfo(t *testing.T) {
	info := exampleInfo()
	pkginfoData, err := makeTestPkginfo(t, info)
	require.NoError(t, err)
	fields := extractPkginfoFields(pkginfoData)
	require.Equal(t, "foo-test", fields["pkgname"])
	require.Equal(t, "foo-test", fields["pkgbase"])
	require.Equal(t, "1.0.0beta_1-1", fields["pkgver"])
	require.Equal(t, "Foo does things", fields["pkgdesc"])
	require.Equal(t, "http://carlosbecker.com", fields["url"])
	require.Equal(t, "Unknown Packager", fields["packager"])
	require.Equal(t, "x86_64", fields["arch"])
	require.Equal(t, "MIT", fields["license"])
	require.Equal(t, "1234", fields["size"])
	require.Equal(t, "svn", fields["replaces"])
	require.Equal(t, "zsh", fields["conflict"])
	require.Equal(t, "bzr", fields["provides"])
	require.Equal(t, "bash", fields["depend"])
	require.ElementsMatch(t, []string{"git", "fish"}, extractPkginfoValues(pkginfoData, "optdepend"))
	require.Equal(t, "etc/fake/fake.conf", fields["backup"])
}

func TestArchPkgbase(t *testing.T) {
	info := exampleInfo()
	info.ArchLinux.Pkgbase = "foo"
	pkginfoData, err := makeTestPkginfo(t, info)
	require.NoError(t, err)
	fields := extractPkginfoFields(pkginfoData)
	require.Equal(t, "foo", fields["pkgbase"])
}

func TestArchInvalidName(t *testing.T) {
	info := exampleInfo()
	info.Name = "#"
	_, err := makeTestPkginfo(t, info)
	require.ErrorIs(t, err, ErrInvalidPkgName)
}

func TestArchVersionWithRelease(t *testing.T) {
	info := exampleInfo()
	info.Version = "0.0.1"
	info.Prerelease = ""
	info.Release = "4"
	pkginfoData, err := makeTestPkginfo(t, info)
	require.NoError(t, err)
	fields := extractPkginfoFields(pkginfoData)
	require.Equal(t, "0.0.1-4", fields["pkgver"])
}

func TestArchVersionWithPrerelease(t *testing.T) {
	info := exampleInfo()
	pkginfoData, err := makeTestPkginfo(t, info)
	require.NoError(t, err)
	fields := extractPkginfoFields(pkginfoData)
	require.Equal(t, "1.0.0beta_1-1", fields["pkgver"])
}

func TestArchPrereleaseSortsBelowRelease(t *testing.T) {
	for prerelease, expected := range map[string]string{
		"1":      "1.2.0A1",
		"0.3":    "1.2.0A0.3",
		"-rc1":   "1.2.0A_rc1",
		"A1":     "1.2.0AA1",
		"alpha":  "1.2.0alpha",
		"beta-1": "1.2.0beta_1",
		"rc.2":   "1.2.0rc.2",
	} {
		t.Run(prerelease, func(t *testing.T) {
			info := exampleInfo()
			info.Version = "1.2.0"
			info.Prerelease = prerelease
			require.Equal(t, -1, pacmanVercmp(expected, "1.2.0"))

			pkginfoData, err := makeTestPkginfo(t, info)
			require.NoError(t, err)
			require.Equal(t, expected+"-1", extractPkginfoFields(pkginfoData)["pkgver"])
			require.Equal(t, "foo-test-"+expected+"-1-x86_64.pkg.tar.zst", Default.ConventionalFileName(info))
		})
	}

	// the shape the marker avoids: a bare numeric prerelease sorts above
	require.Equal(t, 1, pacmanVercmp("1.2.01", "1.2.0"))
}

func TestArchNumericPrereleaseIsDistinct(t *testing.T) {
	for _, epoch := range []string{"", "1"} {
		build := func(prerelease string) (name, pkgver string) {
			info := exampleInfo()
			info.Version = "1.2.0"
			info.Prerelease = prerelease
			info.Epoch = epoch
			pkginfoData, err := makeTestPkginfo(t, info)
			require.NoError(t, err)
			return Default.ConventionalFileName(info), extractPkginfoFields(pkginfoData)["pkgver"]
		}

		name, pkgver := build("1")
		for _, prerelease := range []string{"pre1", "pre.1", "pre-1", "pre+1", "A1", "A.1", "AA1", "a1", "alpha.1"} {
			t.Run("epoch "+epoch+" "+prerelease, func(t *testing.T) {
				otherName, otherPkgver := build(prerelease)
				require.NotEqual(t, name, otherName)
				require.NotEqual(t, pkgver, otherPkgver)
				require.Equal(t, -1, pacmanVercmp(strings.TrimPrefix(pkgver, "1:"), strings.TrimPrefix(otherPkgver, "1:")))
			})
		}
	}
}

func TestArchVersionEndingInLetter(t *testing.T) {
	info := exampleInfo()
	info.VersionSchema = "none"
	info.Version = "1.2.0foo"
	info.Prerelease = "rc1"

	// nothing that starts with 1.2.0foo sorts below it
	require.Equal(t, 1, pacmanVercmp("1.2.0foorc1", "1.2.0foo"))

	pkginfoData, err := makeTestPkginfo(t, info)
	require.NoError(t, err)
	require.Equal(t, "1.2.0foo-1", extractPkginfoFields(pkginfoData)["pkgver"])
	require.Equal(t, "foo-test-1.2.0foorc1-1-x86_64.pkg.tar.zst", Default.ConventionalFileName(info))
}

// pacmanVercmp is a port of rpmvercmp from pacman's lib/libalpm/version.c,
// which pacman uses to compare the version part of pkgver.
func pacmanVercmp(a, b string) int {
	if a == b {
		return 0
	}
	isDigit := func(c byte) bool { return '0' <= c && c <= '9' }
	isAlnum := func(c byte) bool { return isDigit(c) || isASCIILetter(c) }
	span := func(s string, f func(byte) bool) int {
		i := 0
		for i < len(s) && f(s[i]) {
			i++
		}
		return i
	}
	one, two := a, b
	for one != "" && two != "" {
		i := span(one, func(c byte) bool { return !isAlnum(c) })
		j := span(two, func(c byte) bool { return !isAlnum(c) })
		one, two = one[i:], two[j:]
		if one == "" || two == "" {
			break
		}
		if i != j {
			if i < j {
				return -1
			}
			return 1
		}
		isNum := isDigit(one[0])
		f := isASCIILetter
		if isNum {
			f = isDigit
		}
		n1, n2 := span(one, f), span(two, f)
		seg1, seg2 := one[:n1], two[:n2]
		one, two = one[n1:], two[n2:]
		if seg2 == "" {
			if isNum {
				return 1
			}
			return -1
		}
		if isNum {
			seg1 = strings.TrimLeft(seg1, "0")
			seg2 = strings.TrimLeft(seg2, "0")
			if len(seg1) != len(seg2) {
				if len(seg1) > len(seg2) {
					return 1
				}
				return -1
			}
		}
		if c := strings.Compare(seg1, seg2); c != 0 {
			return c
		}
	}
	if one == "" && two == "" {
		return 0
	}
	if (one == "" && !(two != "" && isASCIILetter(two[0]))) || (one != "" && isASCIILetter(one[0])) {
		return -1
	}
	return 1
}

func TestArchVersionWithEpoch(t *testing.T) {
	info := exampleInfo()
	info.Version = "0.0.1"
	info.Epoch = "2"
	pkginfoData, err := makeTestPkginfo(t, info)
	require.NoError(t, err)
	fields := extractPkginfoFields(pkginfoData)
	require.Equal(t, "2:0.0.1beta_1-1", fields["pkgver"])
}

func TestArchOverrideArchitecture(t *testing.T) {
	info := exampleInfo()
	info.ArchLinux.Arch = "randomarch"
	pkginfoData, err := makeTestPkginfo(t, info)
	require.NoError(t, err)
	fields := extractPkginfoFields(pkginfoData)
	require.Equal(t, "randomarch", fields["arch"])
}

func makeTestPkginfo(t *testing.T, info *nfpm.Info) ([]byte, error) {
	t.Helper()

	require.NoError(t, nfpm.PrepareForPackager(info, packagerName))

	buf := &bytes.Buffer{}
	tw := tar.NewWriter(buf)

	entry, err := createPkginfo(info, tw, 1234)
	if err != nil {
		return nil, err
	}

	tw.Close()

	tr := tar.NewReader(buf)
	_, err = tr.Next()
	require.NoError(t, err)

	pkginfoData := make([]byte, entry.Size)
	_, err = io.ReadFull(tr, pkginfoData)
	if err != nil {
		return nil, err
	}

	return pkginfoData, nil
}

func extractPkginfoFields(data []byte) map[string]string {
	strData := string(data)
	strData = strings.TrimPrefix(strData, "# Generated by nfpm\n")
	strData = strings.TrimSpace(strData)

	splitData := strings.Split(strData, "\n")
	out := map[string]string{}

	for _, kvPair := range splitData {
		splitPair := strings.Split(kvPair, " = ")
		out[splitPair[0]] = splitPair[1]
	}

	return out
}

func extractPkginfoValues(data []byte, key string) []string {
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if k, v, ok := strings.Cut(line, " = "); ok && k == key {
			out = append(out, v)
		}
	}
	return out
}

const correctMtree = `#mtree
./foo/bar time=1234.0 mode=755 type=dir
./foo/bar/file time=1234.0 mode=600 size=143 type=file md5digest=abcd sha256digest=ef12
./3 time=12345.0 mode=644 size=100 type=file md5digest=abcd sha256digest=ef12
./sh time=123456.0 mode=777 type=link link=/bin/bash
`

func TestArchMtree(t *testing.T) {
	info := exampleInfo()
	require.NoError(t, nfpm.PrepareForPackager(info, packagerName))

	buf := &bytes.Buffer{}
	tw := tar.NewWriter(buf)

	err := createMtree(tw, []MtreeEntry{
		{
			Destination: "foo/bar",
			Time:        1234,
			Type:        files.TypeDir,
			Mode:        0o755,
		},
		{
			Destination: "foo/bar/file",
			Time:        1234,
			Type:        files.TypeFile,
			Mode:        0o600,
			Size:        143,
			MD5:         []byte{0xAB, 0xCD},
			SHA256:      []byte{0xEF, 0x12},
		},
		{
			Destination: "3",
			Time:        12345,
			Mode:        0o644,
			Size:        100,
			Type:        files.TypeFile,
			MD5:         []byte{0xAB, 0xCD},
			SHA256:      []byte{0xEF, 0x12},
		},
		{
			LinkSource:  "/bin/bash",
			Destination: "sh",
			Time:        123456,
			Mode:        0o777,
			Type:        files.TypeSymlink,
		},
	}, mtime)
	require.NoError(t, err)

	tw.Close()

	tr := tar.NewReader(buf)
	_, err = tr.Next()
	require.NoError(t, err)

	gr, err := pgzip.NewReader(tr)
	require.NoError(t, err)
	defer gr.Close()

	mtree, err := io.ReadAll(gr)
	require.NoError(t, err)

	require.Equal(t, correctMtree, string(mtree))
}

func TestGlob(t *testing.T) {
	var pkg bytes.Buffer
	require.NoError(t, Default.Package(nfpm.WithDefaults(&nfpm.Info{
		Name:       "nfpm-repro",
		Version:    "1.0.0",
		Maintainer: "asdfasdf",
		MTime:      mtime,

		Overridables: nfpm.Overridables{
			Contents: files.Contents{
				{
					Destination: "/usr/share/nfpm-repro",
					Source:      "../files/testdata/globtest/different-sizes/*/*.txt",
					FileInfo: &files.ContentFileInfo{
						Mode:  0o644,
						MTime: mtime,
					},
				},
			},
		},
	}), &pkg))

	pkgZstd, err := zstd.NewReader(&pkg)
	require.NoError(t, err)
	t.Cleanup(func() { pkgZstd.Close() })
	pkgTar := tar.NewReader(pkgZstd)
	for {
		f, err := pkgTar.Next()
		if err == io.EOF || f == nil {
			break
		}

		if f.Name == ".MTREE" {
			break
		}
	}

	mtreeTarBts, err := io.ReadAll(pkgTar)
	require.NoError(t, err)

	mtreeGzip, err := pgzip.NewReader(bytes.NewReader(mtreeTarBts))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, mtreeGzip.Close()) })

	mtreeContentBts, err := io.ReadAll(mtreeGzip)
	require.NoError(t, err)

	expectedTime := fmt.Sprintf("time=%d.0", mtime.Unix())
	expected := map[string][]string{
		"./.PKGINFO":                     {expectedTime, "mode=644", "size=185", "type=file", "md5digest=408daafbd01f6622f0bfd6ccdf96735f", "sha256digest=98468a4b87a677958f872662f476b14ff28cc1f8c6bd0029869e21946b4cd8d2"},
		"./usr/":                         {expectedTime, "mode=755", "type=dir"},
		"./usr/share/":                   {expectedTime, "mode=755", "type=dir"},
		"./usr/share/nfpm-repro/":        {expectedTime, "mode=755", "type=dir"},
		"./usr/share/nfpm-repro/a/":      {expectedTime, "mode=755", "type=dir"},
		"./usr/share/nfpm-repro/a/a.txt": {expectedTime, "mode=644", "size=4", "type=file", "md5digest=d3b07384d113edec49eaa6238ad5ff00", "sha256digest=b5bb9d8014a0f9b1d61e21e796d78dccdf1352f23cd32812f4850b878ae4944c"},
		"./usr/share/nfpm-repro/b/":      {expectedTime, "mode=755", "type=dir"},
		"./usr/share/nfpm-repro/b/b.txt": {expectedTime, "mode=644", "size=7", "type=file", "md5digest=551a67cc6e06de1910061fe318d28f72", "sha256digest=73a2c64f9545172c1195efb6616ca5f7afd1df6f245407cafb90de3998a1c97f"},
	}

	for line := range strings.SplitSeq(string(mtreeContentBts), "\n") {
		if line == "#mtree" || line == "" {
			continue
		}
		parts := strings.Fields(line)
		filename := parts[0]
		expect := expected[filename]
		require.Equal(t, expect, strings.Split(line, " ")[1:], filename)
	}
}

func TestArchFileModes(t *testing.T) {
	// A type: tree walk records Go's fs.FileMode, which includes type flags
	// (fs.ModeDir) that must not leak into the tar header or the .MTREE.
	// fs.ModeSetuid/Setgid/Sticky flags must become 0o4000/0o2000/0o1000.
	source := t.TempDir()
	require.NoError(t, os.Chmod(source, 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(source, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(source, "plain.txt"), []byte("hello"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(source, "sticky"), 0o755))
	require.NoError(t, os.Chmod(filepath.Join(source, "sticky"), 0o775|os.ModeSticky))

	// Setuid and setgid are set through file_info because some filesystems
	// and sandboxes silently drop them on chmod.
	want := map[string]int64{
		"usr/lib/repro/sub":       0o755,
		"usr/lib/repro/plain.txt": 0o644,
		"usr/lib/repro/sticky":    0o1775,
		"usr/bin/suid":            0o4755,
		"usr/bin/sgid":            0o2755,
		"usr/share/sgid-dir":      0o2775,
		"usr/share/sticky-dir":    0o1777,
	}
	if runtime.GOOS == "windows" {
		// Windows does not keep Unix permission bits on walked files.
		delete(want, "usr/lib/repro/sub")
		delete(want, "usr/lib/repro/plain.txt")
		delete(want, "usr/lib/repro/sticky")
	}

	info := exampleInfo()
	info.Contents = files.Contents{
		{
			Source:      source,
			Destination: "/usr/lib/repro",
			Type:        files.TypeTree,
		},
		{
			Source:      "../testdata/fake",
			Destination: "/usr/bin/suid",
			FileInfo:    &files.ContentFileInfo{Mode: 0o755 | os.ModeSetuid},
		},
		{
			Source:      "../testdata/fake",
			Destination: "/usr/bin/sgid",
			FileInfo:    &files.ContentFileInfo{Mode: 0o755 | os.ModeSetgid},
		},
		{
			Destination: "/usr/share/sgid-dir",
			Type:        files.TypeDir,
			FileInfo:    &files.ContentFileInfo{Mode: 0o775 | os.ModeSetgid},
		},
		{
			Destination: "/usr/share/sticky-dir",
			Type:        files.TypeDir,
			FileInfo:    &files.ContentFileInfo{Mode: 0o777 | os.ModeSticky},
		},
	}
	info.Scripts = nfpm.Scripts{}
	info.ArchLinux = nfpm.ArchLinux{}

	var pkg bytes.Buffer
	require.NoError(t, Default.Package(info, &pkg))

	pkgZstd, err := zstd.NewReader(&pkg)
	require.NoError(t, err)
	t.Cleanup(func() { pkgZstd.Close() })

	var mtreeBts []byte
	gotTar := map[string]int64{}
	pkgTar := tar.NewReader(pkgZstd)
	for {
		h, err := pkgTar.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)

		if h.Name == ".MTREE" {
			mtreeBts, err = io.ReadAll(pkgTar)
			require.NoError(t, err)
			continue
		}

		gotTar[strings.TrimSuffix(h.Name, "/")] = h.Mode
	}

	mtreeGzip, err := pgzip.NewReader(bytes.NewReader(mtreeBts))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, mtreeGzip.Close()) })
	mtreeContent, err := io.ReadAll(mtreeGzip)
	require.NoError(t, err)

	gotMtree := map[string]int64{}
	for _, line := range strings.Split(string(mtreeContent), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		for _, field := range fields[1:] {
			if mode, ok := strings.CutPrefix(field, "mode="); ok {
				parsed, err := strconv.ParseInt(mode, 8, 64)
				require.NoError(t, err)
				gotMtree[strings.TrimSuffix(strings.TrimPrefix(fields[0], "./"), "/")] = parsed
			}
		}
	}

	for name, mode := range want {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, mode, gotTar[name], "tar header: got %#o, want %#o", gotTar[name], mode)
			require.Equal(t, mode, gotMtree[name], ".MTREE: got %#o, want %#o", gotMtree[name], mode)
		})
	}
}
