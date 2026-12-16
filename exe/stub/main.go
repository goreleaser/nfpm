//go:build windows

// Command exestub is the Windows self-extracting installer stub compiled from
// source by the nfpm exe packager. It reads the payload archive appended to
// its own executable, validates it, and installs it transactionally into the
// configured install directory.
package main

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"unsafe"

	"github.com/goreleaser/nfpm/v2/internal/exeformat"
)

const elevatedFlag = "--nfpm-elevated"

func main() {
	quiet := false
	elevatedFlagSeen := false
	uninstallMode := false
	for _, arg := range os.Args[1:] {
		switch strings.ToLower(arg) {
		case "/quiet", "/qn", "/s", "-quiet", "--quiet":
			quiet = true
		case "/uninstall", "-uninstall", "--uninstall":
			uninstallMode = true
		case elevatedFlag:
			elevatedFlagSeen = true
		}
	}
	code, err := run(quiet, elevatedFlagSeen, uninstallMode)
	if err != nil {
		reportError(quiet, err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

func reportError(quiet bool, err error) {
	if quiet {
		fmt.Fprintf(os.Stderr, "nfpm installer error: %v\n", err)
		return
	}
	msgBox("nfpm installer error", err.Error())
}

func msgBox(title, text string) {
	user32 := syscall.NewLazyDLL("user32.dll")
	proc := user32.NewProc("MessageBoxW")
	t, _ := syscall.UTF16PtrFromString(title)
	m, _ := syscall.UTF16PtrFromString(text)
	_, _, _ = proc.Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), 0x10)
}

func run(quiet, elevatedFlagSeen, uninstallMode bool) (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return 1, err
	}
	f, err := os.Open(exe)
	if err != nil {
		return 1, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 1, err
	}
	offset, size, err := exeformat.LocatePayload(f, st.Size())
	if err != nil {
		return 1, err
	}
	zr, err := zip.NewReader(io.NewSectionReader(f, offset, size), size)
	if err != nil {
		return 1, fmt.Errorf("reading payload: %w", err)
	}
	manifest, err := readManifest(zr)
	if err != nil {
		return 1, err
	}
	prepared, err := preparePayload(zr, manifest)
	if err != nil {
		return 1, err
	}
	if !manifest.PerUser && !isElevated() {
		if elevatedFlagSeen {
			return 1, errors.New("installer is not running elevated")
		}
		return relaunchElevated()
	}
	if uninstallMode {
		if err := uninstall(manifest, prepared); err != nil {
			return 1, err
		}
		return 0, nil
	}
	if err := install(manifest, prepared); err != nil {
		return 1, err
	}
	return 0, nil
}

func readManifest(zr *zip.Reader) (*exeformat.Manifest, error) {
	for _, zf := range zr.File {
		if zf.Name != exeformat.ManifestName {
			continue
		}
		rc, err := zf.Open()
		if err != nil {
			return nil, err
		}
		var m exeformat.Manifest
		err = json.NewDecoder(rc).Decode(&m)
		_ = rc.Close()
		if err != nil {
			return nil, fmt.Errorf("reading manifest: %w", err)
		}
		return &m, nil
	}
	return nil, errors.New("installer manifest is missing")
}
