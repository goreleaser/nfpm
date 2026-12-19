//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"

	"github.com/goreleaser/nfpm/v2/internal/exeformat"
)

type comGUID struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

// nolint: gochecknoglobals
var (
	clsidShellLink = comGUID{Data1: 0x00021401, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	iidShellLinkW  = comGUID{Data1: 0x000214F9, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	iidPersistFile = comGUID{Data1: 0x0000010B, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}

	folderPrograms       = comGUID{Data1: 0xA77F5D77, Data2: 0x2E2B, Data3: 0x44C3, Data4: [8]byte{0xA6, 0xA2, 0xAB, 0xA6, 0x01, 0x05, 0x4A, 0x51}}
	folderCommonPrograms = comGUID{Data1: 0x0139D44E, Data2: 0x6AFE, Data3: 0x49F2, Data4: [8]byte{0x86, 0x90, 0x3D, 0xAF, 0xCA, 0xE6, 0xFF, 0xB8}}
	folderDesktop        = comGUID{Data1: 0xB4BFCC3A, Data2: 0xDB2C, Data3: 0x424C, Data4: [8]byte{0xB0, 0x29, 0x7F, 0xE9, 0x9A, 0x87, 0xC6, 0x41}}
	folderPublicDesktop  = comGUID{Data1: 0xC4AA340D, Data2: 0xF20F, Data3: 0x4863, Data4: [8]byte{0xAF, 0xEF, 0xF8, 0x7E, 0xF2, 0xE6, 0xBA, 0x25}}
)

func resolveShortcutDirectory(perUser bool, directory string) (string, error) {
	var folder comGUID
	var fallback string
	switch directory {
	case exeformat.ShortcutDesktop:
		if perUser {
			folder = folderDesktop
			profile := os.Getenv("USERPROFILE")
			if profile != "" {
				fallback = filepath.Join(profile, "Desktop")
			}
		} else {
			folder = folderPublicDesktop
			public := os.Getenv("PUBLIC")
			if public != "" {
				fallback = filepath.Join(public, "Desktop")
			}
		}
	default:
		if perUser {
			folder = folderPrograms
			if appData := os.Getenv("APPDATA"); appData != "" {
				fallback = filepath.Join(appData, "Microsoft", "Windows", "Start Menu", "Programs")
			}
		} else {
			folder = folderCommonPrograms
			if programData := os.Getenv("ProgramData"); programData != "" {
				fallback = filepath.Join(programData, "Microsoft", "Windows", "Start Menu", "Programs")
			}
		}
	}
	dir, err := knownFolderPath(folder)
	if err != nil || dir == "" {
		dir = fallback
	}
	if dir == "" || !filepath.IsAbs(dir) {
		return "", fmt.Errorf("cannot resolve shortcut directory for %q", directory)
	}
	return filepath.Clean(dir), nil
}

func knownFolderPath(folder comGUID) (string, error) {
	shell32 := syscall.NewLazyDLL("shell32.dll")
	proc := shell32.NewProc("SHGetKnownFolderPath")
	var p *uint16
	r, _, _ := proc.Call(
		uintptr(unsafe.Pointer(&folder)), 0, 0,
		uintptr(unsafe.Pointer(&p)),
	)
	if uint32(r) != 0 || p == nil {
		return "", fmt.Errorf("SHGetKnownFolderPath failed: 0x%08x", uint32(r))
	}
	defer ole32DLL.NewProc("CoTaskMemFree").Call(uintptr(unsafe.Pointer(p)))
	return utf16PtrToString(p), nil
}

// nolint: gochecknoglobals
var (
	ole32DLL = syscall.NewLazyDLL("ole32.dll")
)

const (
	shellLinkSetDescription  = 7
	shellLinkSetWorkingDir   = 9
	shellLinkSetArguments    = 11
	shellLinkSetIconLocation = 17
	shellLinkSetPath         = 20
	iunknownQueryInterface   = 0
	persistFileSave          = 6
)

func comMethod(obj unsafe.Pointer, index int, args ...uintptr) uintptr {
	vtbl := *(*unsafe.Pointer)(obj)
	fn := *(*uintptr)(unsafe.Add(vtbl, uintptr(index)*unsafe.Sizeof(uintptr(0))))
	all := make([]uintptr, 0, len(args)+1)
	all = append(all, uintptr(obj))
	all = append(all, args...)
	r, _, _ := syscall.SyscallN(fn, all...)
	return r
}

func comRelease(obj unsafe.Pointer) {
	if obj != nil {
		_ = comMethod(obj, 2)
	}
}

func createShortcut(lnkPath, target, workingDir, args, description, iconLocation string) error {
	if err := os.MkdirAll(filepath.Dir(lnkPath), 0o755); err != nil {
		return err
	}
	// COM apartments are per OS thread; keep this goroutine on one thread
	// between CoInitializeEx and CoCreateInstance/Release.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	coInit := ole32DLL.NewProc("CoInitializeEx")
	r, _, _ := coInit.Call(0, 2) // COINIT_APARTMENTTHREADED
	if r != 0 && r != 1 && uint32(r) != 0x80010106 {
		return fmt.Errorf("CoInitializeEx failed: 0x%08x", uint32(r))
	}
	if r == 0 || r == 1 {
		defer ole32DLL.NewProc("CoUninitialize").Call()
	}
	var link unsafe.Pointer
	coCreate := ole32DLL.NewProc("CoCreateInstance")
	r, _, _ = coCreate.Call(
		uintptr(unsafe.Pointer(&clsidShellLink)), 0, 1,
		uintptr(unsafe.Pointer(&iidShellLinkW)),
		uintptr(unsafe.Pointer(&link)),
	)
	if uint32(r) != 0 || link == nil {
		return fmt.Errorf("creating ShellLink object: 0x%08x", uint32(r))
	}
	defer comRelease(link)

	targetPtr, err := syscall.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	if r := comMethod(link, shellLinkSetPath, uintptr(unsafe.Pointer(targetPtr))); uint32(r) != 0 {
		return fmt.Errorf("setting shortcut target: 0x%08x", uint32(r))
	}
	if workingDir != "" {
		dirPtr, err := syscall.UTF16PtrFromString(workingDir)
		if err != nil {
			return err
		}
		if r := comMethod(link, shellLinkSetWorkingDir, uintptr(unsafe.Pointer(dirPtr))); uint32(r) != 0 {
			return fmt.Errorf("setting shortcut working directory: 0x%08x", uint32(r))
		}
	}
	if args != "" {
		argsPtr, err := syscall.UTF16PtrFromString(args)
		if err != nil {
			return err
		}
		if r := comMethod(link, shellLinkSetArguments, uintptr(unsafe.Pointer(argsPtr))); uint32(r) != 0 {
			return fmt.Errorf("setting shortcut arguments: 0x%08x", uint32(r))
		}
	}
	if description != "" {
		descPtr, err := syscall.UTF16PtrFromString(description)
		if err != nil {
			return err
		}
		if r := comMethod(link, shellLinkSetDescription, uintptr(unsafe.Pointer(descPtr))); uint32(r) != 0 {
			return fmt.Errorf("setting shortcut description: 0x%08x", uint32(r))
		}
	}
	if iconLocation != "" {
		iconPtr, err := syscall.UTF16PtrFromString(iconLocation)
		if err != nil {
			return err
		}
		if r := comMethod(link, shellLinkSetIconLocation, uintptr(unsafe.Pointer(iconPtr)), 0); uint32(r) != 0 {
			return fmt.Errorf("setting shortcut icon: 0x%08x", uint32(r))
		}
	}
	var persist unsafe.Pointer
	if r := comMethod(link, iunknownQueryInterface, uintptr(unsafe.Pointer(&iidPersistFile)), uintptr(unsafe.Pointer(&persist))); uint32(r) != 0 || persist == nil {
		return fmt.Errorf("querying IPersistFile: 0x%08x", uint32(r))
	}
	defer comRelease(persist)
	lnkPtr, err := syscall.UTF16PtrFromString(lnkPath)
	if err != nil {
		return err
	}
	if r := comMethod(persist, persistFileSave, uintptr(unsafe.Pointer(lnkPtr)), 1); uint32(r) != 0 {
		return fmt.Errorf("saving shortcut %q: 0x%08x", lnkPath, uint32(r))
	}
	return nil
}

func utf16PtrToString(p *uint16) string {
	if p == nil {
		return ""
	}
	var chars []uint16
	for i := 0; ; i++ {
		v := *(*uint16)(unsafe.Add(unsafe.Pointer(p), uintptr(i)*2))
		if v == 0 {
			break
		}
		chars = append(chars, v)
	}
	return syscall.UTF16ToString(chars)
}
