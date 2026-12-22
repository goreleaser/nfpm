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

const (
	elevatedFlag                  = "--nfpm-elevated"
	elevatedInitiatingProfileFlag = "--nfpm-initiating-profile"
)

// exitCleanupPending is returned when the installed uninstaller hands the
// remaining cleanup to a detached helper. The removal has not completed yet,
// so callers must treat this as a distinct pending result: neither success
// nor a plain failure.
const exitCleanupPending = 2

func main() {
	quiet := false
	elevatedFlagSeen := false
	uninstallMode := false
	removeConfig := false
	initiatingProfile := ""
	for i := 1; i < len(os.Args); i++ {
		arg := os.Args[i]
		if strings.EqualFold(arg, cleanupAfterExitFlag) {
			os.Exit(runCleanupAfterExit())
		}
		switch strings.ToLower(arg) {
		case "/quiet", "/qn", "/s":
			quiet = true
		case "/uninstall":
			uninstallMode = true
		case "/remove-config":
			removeConfig = true
		case elevatedFlag:
			elevatedFlagSeen = true
		case elevatedInitiatingProfileFlag:
			if i+1 < len(os.Args) {
				i++
				initiatingProfile = os.Args[i]
			}
		}
	}
	code, err := run(quiet, elevatedFlagSeen, uninstallMode, removeConfig, initiatingProfile)
	if err != nil {
		if errors.Is(err, errCancelled) {
			if !quiet {
				msgBox("Installation cancelled", "The installation was cancelled and all changes were rolled back.", 0x40)
			}
		} else {
			reportError(quiet, err)
		}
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
	msgBox("nfpm installer error", err.Error(), 0x10)
}

func msgBox(title, text string, flags uintptr) {
	user32 := syscall.NewLazyDLL("user32.dll")
	proc := user32.NewProc("MessageBoxW")
	t, _ := syscall.UTF16PtrFromString(title)
	m, _ := syscall.UTF16PtrFromString(text)
	_, _, _ = proc.Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), flags)
}

type progressStarter func(title, welcome, actionLabel, checkboxText string, checkboxChecked, progressCancel bool) (*progressUI, error)

func run(quiet, elevatedFlagSeen, uninstallMode, removeConfigFlag bool, initiatingProfile string) (int, error) {
	manifest, prepared, payloadFile, err := loadPayload()
	if err != nil {
		return 1, err
	}
	defer payloadFile.Close()
	return runPrepared(quiet, elevatedFlagSeen, uninstallMode, removeConfigFlag, initiatingProfile, manifest, prepared, startProgress)
}

func loadPayload() (manifest *exeformat.Manifest, prepared *preparedPayload, file *os.File, err error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, nil, nil, err
	}
	f, err := os.Open(exe)
	if err != nil {
		return nil, nil, nil, err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
		}
	}()
	st, err := f.Stat()
	if err != nil {
		return nil, nil, nil, err
	}
	offset, size, err := exeformat.LocatePayload(f, st.Size())
	if err != nil {
		return nil, nil, nil, err
	}
	zr, err := zip.NewReader(io.NewSectionReader(f, offset, size), size)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("reading payload: %w", err)
	}
	manifest, err = readManifest(zr)
	if err != nil {
		return nil, nil, nil, err
	}
	prepared, err = preparePayload(zr, manifest)
	if err != nil {
		return nil, nil, nil, err
	}
	return manifest, prepared, f, nil
}

func runPrepared(
	quiet, elevatedFlagSeen, uninstallMode, removeConfigFlag bool,
	initiatingProfile string,
	manifest *exeformat.Manifest,
	prepared *preparedPayload,
	startUI progressStarter,
) (int, error) {
	// Profile-relative cleanup must run against the initiating account's
	// profile. When UAC elevated into a different account, disable the
	// manifest's config cleanup instead of expanding it in the admin profile.
	// The path itself always comes from the signed package manifest.
	if elevatedFlagSeen && uninstallMode && prepared.configPath != "" {
		currentProfile := os.Getenv("USERPROFILE")
		if initiatingProfile == "" || currentProfile == "" || !samePath(initiatingProfile, currentProfile) {
			prepared.configPath = ""
		}
	}
	if !manifest.PerUser && !isElevated() {
		if elevatedFlagSeen {
			return 1, errors.New("installer is not running elevated")
		}
		var extra []string
		if uninstallMode && prepared.configPath != "" {
			extra = append(extra, elevatedInitiatingProfileFlag, os.Getenv("USERPROFILE"))
		}
		return relaunchElevated(extra...)
	}
	var prog *progressUI
	var uiErr error
	if !quiet {
		displayName := manifest.DisplayName
		if displayName == "" {
			displayName = manifest.Name
		}
		title := displayName
		if uninstallMode {
			title += " Uninstall"
		} else {
			title += " Setup"
		}
		target, rootErr := resolveRoot(manifest, prepared.installDir)
		if rootErr != nil {
			target = prepared.installDir
		}
		if uninstallMode {
			welcome := fmt.Sprintf(
				"This will uninstall %s %s from:\n\n%s",
				displayName, manifest.Version, target,
			)
			checkboxText := ""
			if prepared.configPath != "" {
				display := prepared.configPath
				if expanded, err := expandConfigPath(prepared.configPath); err == nil {
					display = expanded
				}
				welcome += fmt.Sprintf("\n\nConfiguration data is stored at:\n%s", display)
				checkboxText = "Remove configuration data"
			}
			prog, uiErr = startUI(title, welcome, "Uninstall", checkboxText, removeConfigFlag, false)
		} else {
			welcome := fmt.Sprintf(
				"This will install %s %s into:\n\n%s\n\nClick Install to continue, or Cancel to exit.",
				displayName, manifest.Version, target,
			)
			prog, uiErr = startUI(title, welcome, "Install", "", false, true)
		}
		if uiErr != nil {
			return 1, fmt.Errorf("starting installer UI: %w", uiErr)
		}
		defer prog.close()
	}
	if !prog.waitStart() {
		return 0, nil
	}
	if uninstallMode {
		removeConfig := removeConfigFlag
		if prog != nil {
			removeConfig = prog.removeConfigRequested()
		}
		err := uninstall(manifest, prepared, prog, removeConfig)
		if errors.Is(err, errCleanupPending) {
			if quiet {
				fmt.Fprintf(os.Stderr, "nfpm installer: uninstall cleanup continues in a detached helper; exit code %d means pending, not success\n", exitCleanupPending)
			}
			return exitCleanupPending, nil
		}
		if err != nil {
			return 1, err
		}
		return 0, nil
	}
	if err := install(manifest, prepared, prog); err != nil {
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
