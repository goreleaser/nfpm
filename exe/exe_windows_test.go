//go:build windows

package exe_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/goreleaser/nfpm/v2"
	"github.com/goreleaser/nfpm/v2/exe"
	"github.com/goreleaser/nfpm/v2/files"
	"github.com/goreleaser/nfpm/v2/internal/exeformat"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func buildTestInstaller(t *testing.T, perUser bool, contents map[string]string, postInstall string) string {
	t.Helper()
	return buildTestInstallerWith(t, "TestApp", perUser, "TestApp", contents, postInstall, nil)
}

func buildTestInstallerInDir(t *testing.T, perUser bool, installDir string, contents map[string]string, postInstall string) string {
	t.Helper()
	return buildTestInstallerWith(t, "TestApp", perUser, installDir, contents, postInstall, nil)
}

func buildTestInstallerWith(
	t *testing.T,
	name string,
	perUser bool,
	installDir string,
	contents map[string]string,
	postInstall string,
	configure func(*nfpm.Info),
) string {
	t.Helper()
	var entries files.Contents
	for i, fileName := range sortedKeys(contents) {
		src := filepath.Join(t.TempDir(), fmt.Sprintf("src%d", i))
		require.NoError(t, os.WriteFile(src, []byte(contents[fileName]), 0o600))
		entries = append(entries, &files.Content{Source: src, Destination: "/" + fileName})
	}
	info := nfpm.WithDefaults(&nfpm.Info{
		Name:        name,
		Arch:        "amd64",
		Description: "Test application",
		Version:     "1.2.3",
		Overridables: nfpm.Overridables{
			Contents: entries,
			EXE: nfpm.EXE{
				InstallDir: installDir,
				PerUser:    perUser,
			},
		},
	})
	if configure != nil {
		configure(info)
	}
	if postInstall != "" {
		script := filepath.Join(t.TempDir(), "post.ps1")
		require.NoError(t, os.WriteFile(script, []byte(postInstall), 0o600))
		info.Scripts.PostInstall = script
	}
	var buf bytes.Buffer
	require.NoError(t, exe.Default.Package(info, &buf))
	path := filepath.Join(t.TempDir(), "installer.exe")
	require.NoError(t, os.WriteFile(path, buf.Bytes(), 0o700))
	return path
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func withEnv(env map[string]string) []string {
	out := make([]string, 0, len(os.Environ())+len(env))
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		replaced := false
		for name := range env {
			if strings.EqualFold(name, key) {
				replaced = true
				break
			}
		}
		if replaced {
			continue
		}
		out = append(out, entry)
	}
	for key, value := range env {
		out = append(out, key+"="+value)
	}
	return out
}

func runInstaller(t *testing.T, path, dir string, env map[string]string, args ...string) int {
	t.Helper()
	cmd := exec.Command(path, args...)
	cmd.Dir = dir
	cmd.Env = withEnv(env)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	t.Fatalf("running installer %s: %v\n%s", path, err, out)
	return 0
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

func writeTempFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fixture")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func writeTempScript(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hook.ps1")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func cleanupInstall(t *testing.T, root string, env map[string]string) {
	t.Helper()
	t.Cleanup(func() {
		uninstaller := filepath.Join(root, exeformat.UninstallerName)
		if _, err := os.Stat(uninstaller); err != nil {
			return
		}
		cmd := exec.Command(uninstaller, "/uninstall", "/quiet")
		cmd.Env = withEnv(env)
		_ = cmd.Run()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	})
}

func regQuery(t *testing.T, key, value string) (string, bool) {
	t.Helper()
	args := []string{"query", key}
	if value != "" {
		args = append(args, "/v", value)
	}
	out, err := exec.Command("reg.exe", args...).CombinedOutput()
	if err != nil {
		return string(out), false
	}
	return string(out), true
}

func TestWindowsInstallerPerUserLifecycle(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestApp")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	cleanupInstall(t, root, env)

	v1 := buildTestInstaller(t, true, map[string]string{
		"app.txt":      "v1",
		"docs/old.txt": "old",
	}, "")
	require.Zero(t, runInstaller(t, v1, t.TempDir(), env, "/quiet"))
	assert.Equal(t, "v1", readFileString(t, filepath.Join(root, "app.txt")))
	assert.Equal(t, "old", readFileString(t, filepath.Join(root, "docs", "old.txt")))
	stateV1 := readFileString(t, filepath.Join(root, exeformat.StateName))
	assert.Contains(t, stateV1, "docs/old.txt")

	failingPost := `Set-Content -Path (Join-Path $env:NFPM_INSTALL_DIR 'marker.txt') -Value 'marker'
exit 3`
	v2Fail := buildTestInstaller(t, true, map[string]string{
		"app.txt": "v2",
	}, failingPost)
	assert.NotZero(t, runInstaller(t, v2Fail, t.TempDir(), env, "/quiet"))
	assert.Equal(t, "v1", readFileString(t, filepath.Join(root, "app.txt")), "failed update must restore the previous version")
	assert.Equal(t, "old", readFileString(t, filepath.Join(root, "docs", "old.txt")), "failed update must restore obsolete files")
	assert.Equal(t, stateV1, readFileString(t, filepath.Join(root, exeformat.StateName)), "failed update must restore install state")

	// Preinstall scripts run before changes; a failing preinstall must leave
	// the existing installation and state untouched.
	preInstallFail := nfpm.WithDefaults(&nfpm.Info{
		Name: "TestApp", Arch: "amd64", Description: "Test application", Version: "1.2.4",
		Overridables: nfpm.Overridables{
			Contents: files.Contents{{Source: writeTempFile(t, "v3"), Destination: "/app.txt"}},
			Scripts:  nfpm.Scripts{PreInstall: writeTempScript(t, "exit 3")},
			EXE:      nfpm.EXE{InstallDir: "TestApp", PerUser: true},
		},
	})
	var preBuf bytes.Buffer
	require.NoError(t, exe.Default.Package(preInstallFail, &preBuf))
	prePath := filepath.Join(t.TempDir(), "pre-fail.exe")
	require.NoError(t, os.WriteFile(prePath, preBuf.Bytes(), 0o700))
	assert.NotZero(t, runInstaller(t, prePath, t.TempDir(), env, "/quiet"))
	assert.Equal(t, "v1", readFileString(t, filepath.Join(root, "app.txt")))
	assert.Equal(t, "old", readFileString(t, filepath.Join(root, "docs", "old.txt")))
	assert.Equal(t, stateV1, readFileString(t, filepath.Join(root, exeformat.StateName)))

	v2 := buildTestInstaller(t, true, map[string]string{
		"app.txt": "v2",
	}, "")
	require.Zero(t, runInstaller(t, v2, t.TempDir(), env, "/quiet"))
	assert.Equal(t, "v2", readFileString(t, filepath.Join(root, "app.txt")))
	_, err := os.Stat(filepath.Join(root, "docs", "old.txt"))
	assert.ErrorIs(t, err, os.ErrNotExist, "successful update must remove obsolete owned files")
	stateV2 := readFileString(t, filepath.Join(root, exeformat.StateName))
	assert.NotContains(t, stateV2, "docs/old.txt")
}

func TestWindowsInstallerMissingLocalAppDataFailsCleanly(t *testing.T) {
	installer := buildTestInstaller(t, true, map[string]string{"app.txt": "v1"}, "")
	workDir := t.TempDir()
	code := runInstaller(t, installer, workDir, map[string]string{"LOCALAPPDATA": ""}, "/quiet")
	assert.NotZero(t, code)
	_, err := os.Stat(filepath.Join(workDir, "Programs"))
	assert.ErrorIs(t, err, os.ErrNotExist, "installer must not install into a relative Programs directory")
}

func requireElevated(t *testing.T) {
	t.Helper()
	shell32 := syscall.NewLazyDLL("shell32.dll")
	r, _, _ := shell32.NewProc("IsUserAnAdmin").Call()
	if r == 0 {
		t.Skip("machine-scope installer test requires an elevated session")
	}
}

func TestWindowsInstallerMachineScope(t *testing.T) {
	requireElevated(t)
	programFiles := t.TempDir()
	root := filepath.Join(programFiles, "TestApp")
	env := map[string]string{"ProgramFiles": programFiles}
	cleanupInstall(t, root, env)
	installer := buildTestInstaller(t, false, map[string]string{"app.txt": "machine"}, "")
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))
	assert.Equal(t, "machine", readFileString(t, filepath.Join(root, "app.txt")))
}

func TestWindowsInstallerMachineScopeSigned(t *testing.T) {
	requireElevated(t)
	programFiles := t.TempDir()
	root := filepath.Join(programFiles, "TestApp")
	env := map[string]string{"ProgramFiles": programFiles}
	cleanupInstall(t, root, env)
	installer := buildTestInstaller(t, false, map[string]string{"app.txt": "signed-machine"}, "")
	signInstaller(t, installer)
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))
	assert.Equal(t, "signed-machine", readFileString(t, filepath.Join(root, "app.txt")))
}

func TestWindowsInstallerNonASCIIPowerShellHook(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "Café App")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	cleanupInstall(t, root, env)
	script := `$p = Join-Path $env:NFPM_INSTALL_DIR 'café.txt'
if (-not (Test-Path -LiteralPath $p)) { exit 4 }
$hook = Join-Path $env:NFPM_INSTALL_DIR 'hook-ü.txt'
[System.IO.File]::WriteAllText($hook, 'café', (New-Object System.Text.UTF8Encoding($false)))`
	installer := buildTestInstallerInDir(t, true, "Café App", map[string]string{
		"café.txt": "café",
	}, script)
	// Postinstall must parse the non-ASCII path in the UTF-8 BOM-marked hook.
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))
	assert.Equal(t, "café", readFileString(t, filepath.Join(root, "café.txt")))
	assert.Equal(t, "café", strings.TrimSpace(readFileString(t, filepath.Join(root, "hook-ü.txt"))))

	// The hook created a non-owned file; remove it so the empty folder can go.
	require.NoError(t, os.Remove(filepath.Join(root, "hook-ü.txt")))
	// Uninstall must remove the Unicode install directory, including the
	// running uninstaller, and the uninstall registry entry.
	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	require.Zero(t, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
	const regKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestApp`
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		_, err := os.Stat(root)
		_, regOK := regQuery(t, regKey, "DisplayName")
		if errors.Is(err, os.ErrNotExist) && !regOK {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	_, err := os.Stat(root)
	assert.ErrorIs(t, err, os.ErrNotExist)
	_, regOK := regQuery(t, regKey, "DisplayName")
	assert.False(t, regOK)
}

func findSignTool() string {
	roots := []string{
		filepath.Join(os.Getenv("ProgramFiles(x86)"), "Windows Kits", "10", "bin"),
		filepath.Join(os.Getenv("ProgramFiles"), "Windows Kits", "10", "bin"),
	}
	for _, root := range roots {
		matches, _ := filepath.Glob(filepath.Join(root, "*", "x64", "signtool.exe"))
		if len(matches) > 0 {
			sort.Strings(matches)
			return matches[len(matches)-1]
		}
	}
	if path, err := exec.LookPath("signtool.exe"); err == nil {
		return path
	}
	return ""
}

func signInstaller(t *testing.T, installer string) {
	t.Helper()
	signtool := findSignTool()
	if signtool == "" {
		t.Skip("signtool.exe not available")
	}
	ps, err := exec.LookPath("powershell.exe")
	if err != nil {
		t.Skip("powershell.exe not available")
	}
	dir := t.TempDir()
	pfx := filepath.Join(dir, "test.pfx")
	certScript := fmt.Sprintf(
		"$ErrorActionPreference='Stop'; "+
			"$c = New-SelfSignedCertificate -Type CodeSigningCert -Subject 'CN=nfpm-exe-test' -CertStoreLocation 'Cert:\\CurrentUser\\My'; "+
			"$p = ConvertTo-SecureString -String 'test123' -Force -AsPlainText; "+
			"Export-PfxCertificate -Cert $c -FilePath '%s' -Password $p | Out-Null; "+
			"Remove-Item (\"Cert:\\CurrentUser\\My\\\" + $c.Thumbprint)",
		pfx,
	)
	out, err := exec.Command(ps, "-NoProfile", "-NonInteractive", "-Command", certScript).CombinedOutput()
	require.NoError(t, err, "creating test certificate: %s", out)
	out, err = exec.Command(signtool, "sign", "/fd", "SHA256", "/f", pfx, "/p", "test123", installer).CombinedOutput()
	require.NoError(t, err, "signtool sign: %s", out)
}

func TestWindowsInstallerSigned(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestApp")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	cleanupInstall(t, root, env)
	installer := buildTestInstaller(t, true, map[string]string{"app.txt": "signed"}, "")
	unsignedInfo, err := os.Stat(installer)
	require.NoError(t, err)
	signInstaller(t, installer)
	signedInfo, err := os.Stat(installer)
	require.NoError(t, err)
	assert.Greater(t, signedInfo.Size(), unsignedInfo.Size(), "signing should append the certificate table")

	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))
	assert.Equal(t, "signed", readFileString(t, filepath.Join(root, "app.txt")))
}

func TestWindowsInstallerShortcutsAndUninstall(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppShortcuts")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	cleanupInstall(t, root, env)
	shortcutName := "Nfpm Café"
	installer := buildTestInstallerWith(t, "TestAppShortcuts", true, "TestAppShortcuts",
		map[string]string{"app.txt": "shortcuts"},
		"",
		func(info *nfpm.Info) {
			info.Vendor = "Acme"
			info.EXE.Icon = writeTestICO(t)
			info.EXE.DisplayName = "Test Application"
			info.EXE.Publisher = "Acme Publishing"
			info.EXE.Shortcuts = []nfpm.EXEShortcut{{
				Name:        shortcutName,
				Target:      "/app.txt",
				Description: "Launch Test Application",
				Arguments:   "--run",
			}}
		})
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))

	var state struct {
		Shortcuts []string `json:"shortcuts"`
	}
	require.NoError(t, json.Unmarshal([]byte(readFileString(t, filepath.Join(root, exeformat.StateName))), &state))
	require.Len(t, state.Shortcuts, 1)
	shortcutPath := state.Shortcuts[0]
	t.Cleanup(func() { _ = os.Remove(shortcutPath) })
	assert.True(t, filepath.IsAbs(shortcutPath))
	assert.True(t, strings.EqualFold(filepath.Base(shortcutPath), shortcutName+".lnk"))
	_, err := os.Stat(shortcutPath)
	require.NoError(t, err, "shortcut should exist")

	const key = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppShortcuts`
	out, ok := regQuery(t, key, "DisplayName")
	require.True(t, ok, out)
	assert.Contains(t, out, "Test Application")
	out, ok = regQuery(t, key, "Publisher")
	require.True(t, ok, out)
	assert.Contains(t, out, "Acme Publishing")
	out, ok = regQuery(t, key, "DisplayIcon")
	require.True(t, ok, out)
	assert.Contains(t, out, exeformat.UninstallerName)
	out, ok = regQuery(t, key, "UninstallString")
	require.True(t, ok, out)
	assert.Contains(t, out, exeformat.UninstallerName)
	out, ok = regQuery(t, key, "QuietUninstallString")
	require.True(t, ok, out)
	assert.Contains(t, out, "/uninstall /quiet")

	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	_, err = os.Stat(uninstaller)
	require.NoError(t, err)
	require.Zero(t, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		_, rootErr := os.Stat(root)
		_, shortcutErr := os.Stat(shortcutPath)
		_, regOK := regQuery(t, key, "DisplayName")
		if errors.Is(rootErr, os.ErrNotExist) && errors.Is(shortcutErr, os.ErrNotExist) && !regOK {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	_, err = os.Stat(root)
	assert.ErrorIs(t, err, os.ErrNotExist, "uninstall should remove the install folder")
	_, err = os.Stat(shortcutPath)
	assert.ErrorIs(t, err, os.ErrNotExist, "uninstall should remove the shortcut")
	_, ok = regQuery(t, key, "DisplayName")
	assert.False(t, ok, "uninstall should remove the registry entry")
}

func TestWindowsInstallerIcon(t *testing.T) {
	installer := buildTestInstallerWith(t, "IconApp", true, "IconApp",
		map[string]string{"app.txt": "icon"},
		"",
		func(info *nfpm.Info) {
			info.EXE.Icon = writeTestICO(t)
		})
	name, err := windows.UTF16PtrFromString(installer)
	require.NoError(t, err)
	shell := windows.NewLazySystemDLL("shell32.dll")
	extract := shell.NewProc("ExtractIconExW")
	destroy := windows.NewLazySystemDLL("user32.dll").NewProc("DestroyIcon")
	groups, _, _ := extract.Call(uintptr(unsafe.Pointer(name)), ^uintptr(0), 0, 0, 0)
	require.Equal(t, uintptr(1), groups, "the installer must contain one icon group")
	var large, small windows.Handle
	count, _, _ := extract.Call(uintptr(unsafe.Pointer(name)), 0,
		uintptr(unsafe.Pointer(&large)), uintptr(unsafe.Pointer(&small)), 1)
	defer func() {
		if large != 0 {
			destroy.Call(uintptr(large))
		}
		if small != 0 {
			destroy.Call(uintptr(small))
		}
	}()
	require.Equal(t, uintptr(2), count, "Windows must decode large and small icons from the installer")
	require.NotZero(t, large)
	require.NotZero(t, small)
}

func TestWindowsInstallerRejectsUnownedDestination(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppOwned")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	cleanupInstall(t, root, env)
	v1 := buildTestInstallerWith(t, "TestAppOwned", true, "TestAppOwned", map[string]string{"app.txt": "v1"}, "", nil)
	require.Zero(t, runInstaller(t, v1, t.TempDir(), env, "/quiet"))
	stateV1 := readFileString(t, filepath.Join(root, exeformat.StateName))
	userFile := filepath.Join(root, "settings.json")
	require.NoError(t, os.WriteFile(userFile, []byte("user settings"), 0o600))
	t.Cleanup(func() { _ = os.Remove(userFile) })
	v2 := buildTestInstallerWith(t, "TestAppOwned", true, "TestAppOwned", map[string]string{
		"app.txt":       "v2",
		"settings.json": "package default",
	}, "", nil)
	assert.NotZero(t, runInstaller(t, v2, t.TempDir(), env, "/quiet"))
	assert.Equal(t, "user settings", readFileString(t, userFile))
	assert.Equal(t, "v1", readFileString(t, filepath.Join(root, "app.txt")))
	assert.Equal(t, stateV1, readFileString(t, filepath.Join(root, exeformat.StateName)))
}

func TestWindowsInstallerPreservesFileAtTrackedDirectory(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppDir")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	cleanupInstall(t, root, env)
	installer := buildTestInstallerWith(t, "TestAppDir", true, "TestAppDir", map[string]string{"app.txt": "v1"}, "",
		func(info *nfpm.Info) {
			info.Contents = append(info.Contents, &files.Content{Type: files.TypeDir, Destination: "/emptydir"})
		})
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))
	userPath := filepath.Join(root, "emptydir")
	_, err := os.Stat(userPath)
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(userPath))
	require.NoError(t, os.WriteFile(userPath, []byte("user data"), 0o600))
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	require.Zero(t, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
	assert.Equal(t, "user data", readFileString(t, userPath))
}

func TestWindowsInstallerUninstallRetriesAfterPostRemoveFailure(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppRetry")
	marker := filepath.Join(t.TempDir(), "postremove-marker")
	env := map[string]string{"LOCALAPPDATA": localAppData, "NFPM_RETRY_MARKER": marker}
	cleanupInstall(t, root, env)
	script := `if (-not (Test-Path -LiteralPath $env:NFPM_RETRY_MARKER)) {
  Set-Content -LiteralPath $env:NFPM_RETRY_MARKER -Value 'first'
  exit 1
}
exit 0`
	installer := buildTestInstallerWith(t, "TestAppRetry", true, "TestAppRetry", map[string]string{"app.txt": "v1"}, "",
		func(info *nfpm.Info) {
			info.Scripts.PostRemove = writeTempScript(t, script)
		})
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))
	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	assert.NotZero(t, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
	const regKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppRetry`
	_, ok := regQuery(t, regKey, "DisplayName")
	assert.True(t, ok, "uninstall entry must remain available for retry")
	_, err := os.Stat(filepath.Join(root, exeformat.StateName))
	assert.NoError(t, err, "install state must remain available for retry")
	require.Zero(t, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	_, err = os.Stat(root)
	assert.ErrorIs(t, err, os.ErrNotExist)
	_, ok = regQuery(t, regKey, "DisplayName")
	assert.False(t, ok)
}

func TestWindowsInstallerRejectsDifferentPackageInInstallDir(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "SharedInstallDir")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	cleanupInstall(t, root, env)
	first := buildTestInstallerWith(t, "FirstPkg", true, "SharedInstallDir", map[string]string{"first.txt": "first"}, "", nil)
	require.Zero(t, runInstaller(t, first, t.TempDir(), env, "/quiet"))
	stateFirst := readFileString(t, filepath.Join(root, exeformat.StateName))
	const firstKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\FirstPkg`
	_, ok := regQuery(t, firstKey, "DisplayName")
	require.True(t, ok, "first package uninstall entry should exist")
	second := buildTestInstallerWith(t, "SecondPkg", true, "SharedInstallDir", map[string]string{"second.txt": "second"}, "", nil)
	assert.NotZero(t, runInstaller(t, second, t.TempDir(), env, "/quiet"))
	assert.Equal(t, "first", readFileString(t, filepath.Join(root, "first.txt")))
	_, err := os.Stat(filepath.Join(root, "second.txt"))
	assert.ErrorIs(t, err, os.ErrNotExist)
	assert.Equal(t, stateFirst, readFileString(t, filepath.Join(root, exeformat.StateName)))
	_, ok = regQuery(t, firstKey, "DisplayName")
	assert.True(t, ok, "first package uninstall entry must remain intact")
}

func TestWindowsInstallerIgnoresConfigPathOverride(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppNoConfig")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	cleanupInstall(t, root, env)
	installer := buildTestInstallerWith(t, "TestAppNoConfig", true, "TestAppNoConfig", map[string]string{"app.txt": "app"}, "", nil)
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))
	otherDir := filepath.Join(t.TempDir(), "UnrelatedConfig")
	require.NoError(t, os.MkdirAll(otherDir, 0o755))
	otherFile := filepath.Join(otherDir, "keep.txt")
	require.NoError(t, os.WriteFile(otherFile, []byte("keep"), 0o600))
	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	require.Zero(t, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet", "/remove-config", "--nfpm-config-path", otherDir))
	assert.Equal(t, "keep", readFileString(t, otherFile))
}

func TestWindowsInstallerDisablesConfigCleanupForDifferentProfile(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppProfile")
	configDir := filepath.Join(localAppData, "TestAppProfileCfg")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	cleanupInstall(t, root, env)
	t.Cleanup(func() { _ = os.RemoveAll(configDir) })
	installer := buildTestInstallerWith(t, "TestAppProfile", true, "TestAppProfile", map[string]string{"app.txt": "app"}, "",
		func(info *nfpm.Info) {
			info.EXE.ConfigPath = `%LOCALAPPDATA%\TestAppProfileCfg`
		})
	require.NoError(t, os.MkdirAll(configDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "settings.txt"), []byte("settings"), 0o600))
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))
	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	require.Zero(t, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet", "/remove-config", "--nfpm-elevated", "--nfpm-initiating-profile", `C:\Users\OtherUser`))
	assert.Equal(t, "settings", readFileString(t, filepath.Join(configDir, "settings.txt")))
}

func TestWindowsInstallerUninstallKeepsEntryWhenStateLocked(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppLocked")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	cleanupInstall(t, root, env)
	installer := buildTestInstallerWith(t, "TestAppLocked", true, "TestAppLocked", map[string]string{"app.txt": "app"}, "", nil)
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))
	statePath := filepath.Join(root, exeformat.StateName)
	statePtr, err := windows.UTF16PtrFromString(statePath)
	require.NoError(t, err)
	handle, err := windows.CreateFile(statePtr, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	require.NoError(t, err)
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = windows.CloseHandle(handle)
		}
	})
	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	assert.NotZero(t, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
	const regKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppLocked`
	_, ok := regQuery(t, regKey, "DisplayName")
	assert.True(t, ok, "uninstall entry must remain when state deletion fails")
	_, err = os.Stat(statePath)
	assert.NoError(t, err, "state must remain when deletion fails")
	require.NoError(t, windows.CloseHandle(handle))
	closed = true
	require.Zero(t, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	_, err = os.Stat(root)
	assert.ErrorIs(t, err, os.ErrNotExist)
	_, ok = regQuery(t, regKey, "DisplayName")
	assert.False(t, ok)
}
