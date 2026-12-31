package exe_test

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/goreleaser/nfpm/v2"
	"github.com/goreleaser/nfpm/v2/exe"
	"github.com/goreleaser/nfpm/v2/internal/exeformat"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeTestICO(t *testing.T) string {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x * 16), G: uint8(y * 16), B: 0x80, A: 0xff})
		}
	}
	var pngData bytes.Buffer
	require.NoError(t, png.Encode(&pngData, img))
	ico := make([]byte, 6+16+pngData.Len())
	binary.LittleEndian.PutUint16(ico[2:], 1)
	binary.LittleEndian.PutUint16(ico[4:], 1)
	entry := ico[6:22]
	entry[0] = 16
	entry[1] = 16
	binary.LittleEndian.PutUint16(entry[4:], 1)
	binary.LittleEndian.PutUint16(entry[6:], 32)
	binary.LittleEndian.PutUint32(entry[8:], uint32(pngData.Len()))
	binary.LittleEndian.PutUint32(entry[12:], 22)
	copy(ico[22:], pngData.Bytes())
	path := filepath.Join(t.TempDir(), "app.ico")
	require.NoError(t, os.WriteFile(path, ico, 0o600))
	return path
}

func resourceDirectory(t *testing.T, raw []byte) pe.DataDirectory {
	t.Helper()
	image, err := pe.NewFile(bytes.NewReader(raw))
	require.NoError(t, err)
	defer image.Close()
	switch header := image.OptionalHeader.(type) {
	case *pe.OptionalHeader32:
		return header.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_RESOURCE]
	case *pe.OptionalHeader64:
		return header.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_RESOURCE]
	default:
		t.Fatalf("unexpected optional header %T", image.OptionalHeader)
		return pe.DataDirectory{}
	}
}

func TestPackageIconResource(t *testing.T) {
	info := exampleInfo(t)
	info.EXE.Icon = writeTestICO(t)
	b := build(t, info)

	var manifest exeformat.Manifest
	require.NoError(t, json.Unmarshal(readZip(t, b.zip, exeformat.ManifestName), &manifest))
	assert.True(t, manifest.Icon)

	res := resourceDirectory(t, b.raw)
	require.NotZero(t, res.VirtualAddress)
	require.NotZero(t, res.Size)
	image, err := pe.NewFile(bytes.NewReader(b.raw))
	require.NoError(t, err)
	defer image.Close()
	section := image.Section(".rsrc")
	require.NotNil(t, section, "icon injection should add a .rsrc section")
	data, err := section.Data()
	require.NoError(t, err)
	assert.True(t, bytes.Contains(data, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}), "icon image bytes should be present in .rsrc")

	// Resource tree must be root(type) -> name/ID -> language -> data entry.
	rootDir := data[int(res.VirtualAddress-section.VirtualAddress):]
	require.GreaterOrEqual(t, len(rootDir), 16+2*8)
	require.Equal(t, uint16(2), binary.LittleEndian.Uint16(rootDir[14:]))
	groupEntry := rootDir[16+8 : 16+2*8]
	require.Equal(t, uint32(14), binary.LittleEndian.Uint32(groupEntry))
	groupDirOffset := binary.LittleEndian.Uint32(groupEntry[4:])
	require.NotZero(t, groupDirOffset&0x80000000)
	groupDir := rootDir[groupDirOffset&0x7fffffff:]
	require.Equal(t, uint16(1), binary.LittleEndian.Uint16(groupDir[14:]))
	nameEntry := groupDir[16:24]
	require.Equal(t, uint32(1), binary.LittleEndian.Uint32(nameEntry))
	nameDirOffset := binary.LittleEndian.Uint32(nameEntry[4:])
	require.NotZero(t, nameDirOffset&0x80000000)
	nameDir := rootDir[nameDirOffset&0x7fffffff:]
	require.Equal(t, uint16(1), binary.LittleEndian.Uint16(nameDir[14:]))
	langEntry := nameDir[16:24]
	require.Equal(t, uint32(0x0409), binary.LittleEndian.Uint32(langEntry))
	dataEntryOffset := binary.LittleEndian.Uint32(langEntry[4:])
	require.Zero(t, dataEntryOffset&0x80000000, "language entry must point directly to a data entry")
	dataEntry := rootDir[dataEntryOffset:]
	require.GreaterOrEqual(t, len(dataEntry), 16)
	groupRVA := binary.LittleEndian.Uint32(dataEntry)
	groupSize := binary.LittleEndian.Uint32(dataEntry[4:])
	require.NotZero(t, groupRVA)
	require.NotZero(t, groupSize)

	// The payload footer must still be found after the executable grows.
	var buf bytes.Buffer
	require.NoError(t, exe.Default.Package(info, &buf))
	assert.Equal(t, b.raw, buf.Bytes(), "icon injection should be reproducible")
}

func TestPackageIconErrors(t *testing.T) {
	t.Run("missing icon", func(t *testing.T) {
		info := exampleInfo(t)
		info.EXE.Icon = filepath.Join(t.TempDir(), "missing.ico")
		var buf bytes.Buffer
		require.ErrorContains(t, exe.Default.Package(info, &buf), "package exe.icon")
	})
	t.Run("invalid ico", func(t *testing.T) {
		info := exampleInfo(t)
		path := filepath.Join(t.TempDir(), "bad.ico")
		require.NoError(t, os.WriteFile(path, []byte("not an icon"), 0o600))
		info.EXE.Icon = path
		var buf bytes.Buffer
		require.ErrorContains(t, exe.Default.Package(info, &buf), "ICO")
	})
}

func TestPackageIconEnvExpansion(t *testing.T) {
	t.Setenv("EXE_ICON", "icon.ico")
	cfg, err := nfpm.Parse(bytes.NewBufferString(`
name: test
arch: amd64
version: 1.0.0
exe:
  icon: ${EXE_ICON}
`))
	require.NoError(t, err)
	assert.Equal(t, "icon.ico", cfg.EXE.Icon)
}
