//go:build windows

package exe_test

import (
	"bytes"
	"context"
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

// exitCodeCleanupPending mirrors the stub's exit code when the installed
// uninstaller hands the remaining cleanup to a detached helper (see
// exitCleanupPending in exe/stub/main.go): the removal has not completed
// yet, so it is neither success nor a plain failure.
const exitCodeCleanupPending = 2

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

func writeTempCmdScript(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hook.cmd")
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

func withCleanupTempEnv(env map[string]string) (map[string]string, string) {
	dir := os.TempDir()
	if temp := env["NFPM_TEST_TEMP"]; temp != "" {
		dir = temp
	}
	out := make(map[string]string, len(env)+3)
	for k, v := range env {
		if k == "NFPM_TEST_TEMP" {
			continue
		}
		out[k] = v
	}
	if _, ok := env["NFPM_TEST_TEMP"]; ok {
		out["TEMP"] = dir
		out["TMP"] = dir
		out["TMPDIR"] = dir
	}
	return out, dir
}

func cleanupHelperDirs(t *testing.T, parent string) []string {
	t.Helper()
	entries, err := os.ReadDir(parent)
	if err != nil {
		return nil
	}
	var dirs []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "nfpm-cleanup-") {
			dirs = append(dirs, entry.Name())
		}
	}
	return dirs
}

func waitForNoCleanupHelperDirs(t *testing.T, parent string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if len(cleanupHelperDirs(t, parent)) == 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("cleanup helper temporary directories were not removed: %v", cleanupHelperDirs(t, parent))
}

func waitForPath(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}

func waitForPathGone(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s to be removed", path)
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

func sendMessageTimeout(hwnd, msg uintptr, timeout time.Duration) (uintptr, error) {
	user32 := syscall.NewLazyDLL("user32.dll")
	sendMessageTimeoutProc := user32.NewProc("SendMessageTimeoutW")
	const smtoAbortIfHung = 0x0002
	var result uintptr
	ok, _, callErr := sendMessageTimeoutProc.Call(
		hwnd, msg, 0, 0, smtoAbortIfHung,
		uintptr(timeout/time.Millisecond), uintptr(unsafe.Pointer(&result)),
	)
	if ok == 0 {
		return 0, fmt.Errorf("SendMessageTimeoutW failed: %v", callErr)
	}
	return result, nil
}

func runInteractiveUninstaller(uninstaller, workDir string, env map[string]string, title string, clearCheckbox bool, exitTimeout time.Duration) error {
	cmd := exec.Command(uninstaller, "/uninstall", "/remove-config")
	cmd.Dir = workDir
	cmd.Env = withEnv(env)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting interactive uninstaller: %w", err)
	}
	var waitErr error
	done := make(chan struct{})
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()
	waited := false
	defer func() {
		if waited {
			return
		}
		_ = cmd.Process.Kill()
		<-done
	}()

	user32 := syscall.NewLazyDLL("user32.dll")
	findWindow := user32.NewProc("FindWindowW")
	getDlgItem := user32.NewProc("GetDlgItem")
	className, err := syscall.UTF16PtrFromString("nfpmProgressWindow")
	if err != nil {
		return err
	}
	titlePtr, err := syscall.UTF16PtrFromString(title)
	if err != nil {
		return err
	}
	var hwnd, checkbox, button uintptr
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			waited = true
			return fmt.Errorf("interactive uninstaller exited before opening UI: %v", waitErr)
		default:
		}
		hwnd, _, _ = findWindow.Call(uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(titlePtr)))
		if hwnd != 0 {
			checkbox, _, _ = getDlgItem.Call(hwnd, 103)
			button, _, _ = getDlgItem.Call(hwnd, 101)
			if checkbox != 0 && button != 0 {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if hwnd == 0 || checkbox == 0 || button == 0 {
		return errors.New("interactive uninstaller window did not open")
	}
	const (
		bmGetCheck     = 0x00F0
		bmClick        = 0x00F5
		bstChecked     = 1
		messageTimeout = 5 * time.Second
	)
	checked, err := sendMessageTimeout(checkbox, bmGetCheck, messageTimeout)
	if err != nil {
		return err
	}
	if checked != bstChecked {
		return fmt.Errorf("/remove-config must precheck the checkbox, got %d", checked)
	}
	if clearCheckbox {
		if _, err := sendMessageTimeout(checkbox, bmClick, messageTimeout); err != nil {
			return err
		}
		checked, err = sendMessageTimeout(checkbox, bmGetCheck, messageTimeout)
		if err != nil {
			return err
		}
		if checked != 0 {
			return fmt.Errorf("checkbox click did not clear the selection, got %d", checked)
		}
	}
	if _, err := sendMessageTimeout(button, bmClick, messageTimeout); err != nil {
		return err
	}
	timer := time.NewTimer(exitTimeout)
	defer timer.Stop()
	select {
	case <-done:
		waited = true
		if waitErr != nil {
			var exitErr *exec.ExitError
			if errors.As(waitErr, &exitErr) && exitErr.ExitCode() == exitCodeCleanupPending {
				// The installed uninstaller handed removal to the detached helper.
				// Callers verify completion by waiting for the install root to disappear.
				return nil
			}
			return fmt.Errorf("interactive uninstaller exited with error: %w", waitErr)
		}
		return nil
	case <-timer.C:
		_ = cmd.Process.Kill()
		<-done
		waited = true
		return fmt.Errorf("interactive uninstaller did not exit within %s", exitTimeout)
	}
}

func TestWindowsInstallerPerUserLifecycle(t *testing.T) {
	requirePowerShellHooks(t)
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

func runningUnderWine() bool {
	return exec.Command("reg.exe", "query", `HKLM\Software\Wine`).Run() == nil
}

func requirePowerShellHooks(t *testing.T) {
	t.Helper()
	if !runningUnderWine() {
		return
	}

	probeDir := t.TempDir()
	marker := filepath.Join(probeDir, "ran.txt")
	script := filepath.Join(probeDir, "probe.ps1")
	require.NoError(t, os.WriteFile(script, []byte("Set-Content -LiteralPath (Join-Path $env:NFPM_PROBE_DIR 'ran.txt') -Value 'ran'\r\nexit 7\r\n"), 0o600))
	systemRoot := os.Getenv("SystemRoot")
	if systemRoot == "" {
		systemRoot = os.Getenv("WINDIR")
	}
	powerShell := filepath.Join(systemRoot, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, powerShell, "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", script)
	cmd.Env = withEnv(map[string]string{"NFPM_PROBE_DIR": probeDir})
	out, err := cmd.CombinedOutput()
	data, readErr := os.ReadFile(marker)
	var exitErr *exec.ExitError
	if readErr == nil && strings.TrimSpace(string(data)) == "ran" && errors.As(err, &exitErr) && exitErr.ExitCode() == 7 {
		return
	}
	t.Skipf("PowerShell hooks are not functional under Wine (probe error: %v, output: %s); run on native Windows", err, strings.TrimSpace(string(out)))
}

func requireElevated(t *testing.T) {
	t.Helper()
	if runningUnderWine() {
		t.Skip("machine-scope installer tests require native Windows UAC and registry behavior; run on Windows")
	}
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
	requirePowerShellHooks(t)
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
	require.Equal(t, exitCodeCleanupPending, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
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
	require.Equal(t, exitCodeCleanupPending, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))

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
	helperTemp := t.TempDir()
	env := map[string]string{
		"LOCALAPPDATA":   localAppData,
		"NFPM_TEST_TEMP": helperTemp,
	}
	env, _ = withCleanupTempEnv(env)
	const regKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppDir`
	_ = exec.Command("reg.exe", "delete", regKey, "/f").Run()
	t.Cleanup(func() {
		_ = exec.Command("reg.exe", "delete", regKey, "/f").Run()
	})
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
	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	require.Equal(t, exitCodeCleanupPending, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
	waitForNoCleanupHelperDirs(t, helperTemp)
	assert.Equal(t, "user data", readFileString(t, userPath))
	_, ok := regQuery(t, regKey, "DisplayName")
	assert.False(t, ok, "completed cleanup must remove the uninstall registration")
}

func TestWindowsInstallerUninstallRetriesAfterPostRemoveFailure(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppRetry")
	marker := filepath.Join(t.TempDir(), "postremove-marker")
	env := map[string]string{"LOCALAPPDATA": localAppData, "NFPM_RETRY_MARKER": marker}
	cleanupInstall(t, root, env)
	installer := buildTestInstallerWith(t, "TestAppRetry", true, "TestAppRetry", map[string]string{"app.txt": "v1"}, "",
		func(info *nfpm.Info) {
			info.Scripts.PostRemove = writeTempCmdScript(t, "@echo off\r\nif exist \"%NFPM_RETRY_MARKER%\" exit /b 0\r\necho first> \"%NFPM_RETRY_MARKER%\"\r\nexit /b 1\r\n")
		})
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))
	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	assert.NotZero(t, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
	const regKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppRetry`
	_, ok := regQuery(t, regKey, "DisplayName")
	assert.True(t, ok, "uninstall entry must remain available for retry")
	_, err := os.Stat(filepath.Join(root, exeformat.StateName))
	assert.NoError(t, err, "install state must remain available for retry")
	require.Equal(t, exitCodeCleanupPending, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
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
	require.Equal(t, exitCodeCleanupPending, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet", "/remove-config", "--nfpm-config-path", otherDir))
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
	require.Equal(t, exitCodeCleanupPending, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet", "/remove-config", "--nfpm-elevated", "--nfpm-initiating-profile", `C:\Users\OtherUser`))
	assert.Equal(t, "settings", readFileString(t, filepath.Join(configDir, "settings.txt")))
}

func TestWindowsInstallerUninstallKeepsEntryWhenStateLocked(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppLocked")
	marker := filepath.Join(t.TempDir(), "hook-runs.txt")
	env := map[string]string{"LOCALAPPDATA": localAppData, "NFPM_HOOK_MARKER": marker}
	cleanupInstall(t, root, env)
	installer := buildTestInstallerWith(t, "TestAppLocked", true, "TestAppLocked", map[string]string{"app.txt": "app"}, "",
		func(info *nfpm.Info) {
			info.Scripts.PostRemove = writeTempCmdScript(t, "@echo off\r\necho run>> \"%NFPM_HOOK_MARKER%\"\r\n")
		})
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
	_, err = os.Stat(marker)
	assert.ErrorIs(t, err, os.ErrNotExist, "hooks must not run while state cannot be written")
	require.NoError(t, windows.CloseHandle(handle))
	closed = true
	require.Equal(t, exitCodeCleanupPending, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
	assert.Len(t, strings.Split(strings.TrimSpace(readFileString(t, marker)), "\n"), 1, "hook must run exactly once")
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

func TestWindowsInstallerRejectsDifferentInstallDirForSamePackage(t *testing.T) {
	localAppData := t.TempDir()
	rootA := filepath.Join(localAppData, "Programs", "MoveDirA")
	rootB := filepath.Join(localAppData, "Programs", "MoveDirB")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	cleanupInstall(t, rootA, env)
	cleanupInstall(t, rootB, env)
	first := buildTestInstallerWith(t, "TestAppMove", true, "MoveDirA", map[string]string{"app.txt": "v1"}, "", nil)
	require.Zero(t, runInstaller(t, first, t.TempDir(), env, "/quiet"))
	stateFirst := readFileString(t, filepath.Join(rootA, exeformat.StateName))
	const regKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppMove`
	out, ok := regQuery(t, regKey, "InstallLocation")
	require.True(t, ok, out)
	assert.Contains(t, out, "MoveDirA")
	second := buildTestInstallerWith(t, "TestAppMove", true, "MoveDirB", map[string]string{"app.txt": "v2"}, "", nil)
	assert.NotZero(t, runInstaller(t, second, t.TempDir(), env, "/quiet"))
	assert.Equal(t, "v1", readFileString(t, filepath.Join(rootA, "app.txt")))
	assert.Equal(t, stateFirst, readFileString(t, filepath.Join(rootA, exeformat.StateName)))
	_, err := os.Stat(rootB)
	assert.ErrorIs(t, err, os.ErrNotExist)
	out, ok = regQuery(t, regKey, "InstallLocation")
	require.True(t, ok, out)
	assert.Contains(t, out, "MoveDirA")
}

func TestWindowsInstallerRegistryDeleteFailureSkipsCompletedHooks(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppRegRetry")
	marker := filepath.Join(t.TempDir(), "hook-runs.txt")
	helperTemp := t.TempDir()
	env := map[string]string{
		"LOCALAPPDATA":     localAppData,
		"NFPM_HOOK_MARKER": marker,
		"NFPM_TEST_TEMP":   helperTemp,
	}
	env, _ = withCleanupTempEnv(env)
	cleanupInstall(t, root, env)
	installer := buildTestInstallerWith(t, "TestAppRegRetry", true, "TestAppRegRetry", map[string]string{"app.txt": "app"}, "",
		func(info *nfpm.Info) {
			info.Scripts.PostRemove = writeTempCmdScript(t, "@echo off\r\necho run>> \"%NFPM_HOOK_MARKER%\"\r\n")
		})
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))
	const regKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppRegRetry`
	require.NoError(t, exec.Command("reg.exe", "add", regKey+`\blocker`, "/f").Run())
	t.Cleanup(func() {
		_ = exec.Command("reg.exe", "delete", regKey, "/f").Run()
	})
	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	// The installed uninstaller hands cleanup to a helper and returns a
	// distinct pending exit code while the helper tries to commit. The
	// blocked registry deletion makes the helper fail before it can remove
	// the installed uninstaller, so the caller must not see success.
	require.Equal(t, exitCodeCleanupPending, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
	waitForNoCleanupHelperDirs(t, helperTemp)
	assert.Len(t, strings.Split(strings.TrimSpace(readFileString(t, marker)), "\n"), 1, "postremove should have run once")
	_, err := os.Stat(uninstaller)
	require.NoError(t, err, "helper failure before os.Remove must keep the installed uninstaller")
	var state struct {
		Name         string `json:"name"`
		ManifestHash string `json:"manifest_hash"`
		Finalizing   bool   `json:"finalizing"`
	}
	require.NoError(t, json.Unmarshal([]byte(readFileString(t, filepath.Join(root, exeformat.StateName))), &state))
	assert.Equal(t, "TestAppRegRetry", state.Name)
	assert.NotEmpty(t, state.ManifestHash)
	assert.True(t, state.Finalizing)
	out, ok := regQuery(t, regKey, "DisplayName")
	require.True(t, ok, "retry entry must remain when helper fails before cleanup: %s", out)
	require.NoError(t, exec.Command("reg.exe", "delete", regKey+`\blocker`, "/f").Run())
	require.Equal(t, exitCodeCleanupPending, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
	waitForPathGone(t, root, 10*time.Second)
	waitForNoCleanupHelperDirs(t, helperTemp)
	assert.Len(t, strings.Split(strings.TrimSpace(readFileString(t, marker)), "\n"), 1, "completed hook must not run again")
	_, ok = regQuery(t, regKey, "DisplayName")
	assert.False(t, ok)
}

func TestWindowsInstallerCleanupHelperPreservesReinstallRecords(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppHandoffRace")
	holdFile := filepath.Join(t.TempDir(), "helper-hold")
	helperTemp := t.TempDir()
	env := map[string]string{
		"LOCALAPPDATA":           localAppData,
		"NFPM_TEST_TEMP":         helperTemp,
		"NFPM_TEST_CLEANUP_HOLD": holdFile,
	}
	env, _ = withCleanupTempEnv(env)
	cleanupInstall(t, root, env)
	const name = "TestAppHandoffRace"
	const regKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppHandoffRace`
	t.Cleanup(func() {
		_ = exec.Command("reg.exe", "delete", regKey, "/f").Run()
	})
	v1 := buildTestInstallerWith(t, name, true, name, map[string]string{"app.txt": "v1"}, "", nil)
	require.Zero(t, runInstaller(t, v1, t.TempDir(), env, "/quiet"))
	uninstaller := filepath.Join(root, exeformat.UninstallerName)

	// Start the uninstall; the detached helper pauses before lock
	// acquisition via the test hook.
	require.Equal(t, exitCodeCleanupPending, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
	waitForPath(t, holdFile+".ready", 15*time.Second)

	// A same-root reinstall wins the locks while the old helper is paused
	// and writes new state, registration, and uninstaller records.
	v2 := buildTestInstallerWith(t, name, true, name, map[string]string{"app.txt": "v2"}, "", nil)
	require.Zero(t, runInstaller(t, v2, t.TempDir(), env, "/quiet"))
	stateV2 := readFileString(t, filepath.Join(root, exeformat.StateName))
	out, ok := regQuery(t, regKey, "InstallLocation")
	require.True(t, ok, out)
	_, statErr := os.Stat(uninstaller)
	require.NoError(t, statErr)

	// Release the helper: it must recognize the stale handoff and leave all
	// three new records untouched.
	require.NoError(t, os.WriteFile(holdFile, []byte("release"), 0o600))
	waitForNoCleanupHelperDirs(t, helperTemp)
	assert.Equal(t, "v2", readFileString(t, filepath.Join(root, "app.txt")))
	assert.Equal(t, stateV2, readFileString(t, filepath.Join(root, exeformat.StateName)), "reinstall state must survive the stale cleanup helper")
	_, statErr = os.Stat(uninstaller)
	assert.NoError(t, statErr, "reinstall uninstaller must survive the stale cleanup helper")
	out, ok = regQuery(t, regKey, "InstallLocation")
	require.True(t, ok, "reinstall registration must survive the stale cleanup helper: %s", out)
	assert.Contains(t, out, name)
}

func TestWindowsInstallerOwnsFileAndDirectoryTransitions(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppTransitions")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	cleanupInstall(t, root, env)
	v1 := buildTestInstallerWith(t, "TestAppTransitions", true, "TestAppTransitions", map[string]string{"data": "file-v1"}, "", nil)
	require.Zero(t, runInstaller(t, v1, t.TempDir(), env, "/quiet"))
	v2 := buildTestInstallerWith(t, "TestAppTransitions", true, "TestAppTransitions", map[string]string{"data/config.txt": "nested-v2"}, "", nil)
	require.Zero(t, runInstaller(t, v2, t.TempDir(), env, "/quiet"))
	assert.Equal(t, "nested-v2", readFileString(t, filepath.Join(root, "data", "config.txt")))
	info, err := os.Stat(filepath.Join(root, "data"))
	require.NoError(t, err)
	assert.True(t, info.IsDir())
	v3 := buildTestInstallerWith(t, "TestAppTransitions", true, "TestAppTransitions", map[string]string{"data": "file-v3"}, "", nil)
	require.Zero(t, runInstaller(t, v3, t.TempDir(), env, "/quiet"))
	assert.Equal(t, "file-v3", readFileString(t, filepath.Join(root, "data")))
	info, err = os.Stat(filepath.Join(root, "data"))
	require.NoError(t, err)
	assert.False(t, info.IsDir())
}

func TestWindowsInstallerRollbackRestoresFileMode(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppRollbackMode")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	cleanupInstall(t, root, env)
	v1 := buildTestInstallerWith(t, "TestAppRollbackMode", true, "TestAppRollbackMode", map[string]string{"app.txt": "v1"}, "", nil)
	require.Zero(t, runInstaller(t, v1, t.TempDir(), env, "/quiet"))
	appPath := filepath.Join(root, "app.txt")
	require.NoError(t, os.Chmod(appPath, 0o444))
	before, err := os.Stat(appPath)
	require.NoError(t, err)
	v2 := buildTestInstallerWith(t, "TestAppRollbackMode", true, "TestAppRollbackMode", map[string]string{"app.txt": "v2"}, "",
		func(info *nfpm.Info) {
			script := filepath.Join(t.TempDir(), "readonly.cmd")
			require.NoError(t, os.WriteFile(script, []byte("@echo off\r\nattrib +R \"%NFPM_INSTALL_DIR%\\app.txt\"\r\nexit /b 3\r\n"), 0o600))
			info.Scripts.PostInstall = script
		})
	assert.NotZero(t, runInstaller(t, v2, t.TempDir(), env, "/quiet"))
	assert.Equal(t, "v1", readFileString(t, appPath))
	after, err := os.Stat(appPath)
	require.NoError(t, err)
	assert.Equal(t, before.Mode().Perm(), after.Mode().Perm())
}

func TestWindowsInstallerPreinstallFailureRollsBackRoot(t *testing.T) {
	requirePowerShellHooks(t)
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppPreRollback")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	cleanupInstall(t, root, env)
	t.Cleanup(func() { _ = os.Remove(filepath.Join(root, "user.txt")) })
	plannedDir := filepath.Join(root, "data")
	t.Cleanup(func() { _ = os.Remove(plannedDir) })
	v1 := buildTestInstallerWith(t, "TestAppPreRollback", true, "TestAppPreRollback", map[string]string{"app.txt": "v1"}, "", nil)
	require.Zero(t, runInstaller(t, v1, t.TempDir(), env, "/quiet"))
	userFile := filepath.Join(root, "user.txt")
	require.NoError(t, os.WriteFile(userFile, []byte("user"), 0o600))
	require.NoError(t, os.Mkdir(plannedDir, 0o755))
	stateV1 := readFileString(t, filepath.Join(root, exeformat.StateName))
	script := `Set-Content -LiteralPath (Join-Path $env:NFPM_INSTALL_DIR 'app.txt') -Value 'corrupt'
exit 3`
	v2 := buildTestInstallerWith(t, "TestAppPreRollback", true, "TestAppPreRollback", map[string]string{
		"app.txt":         "v2",
		"data/config.txt": "nested",
	}, "",
		func(info *nfpm.Info) {
			info.Scripts.PreInstall = writeTempScript(t, script)
		})
	assert.NotZero(t, runInstaller(t, v2, t.TempDir(), env, "/quiet"))
	assert.Equal(t, "v1", readFileString(t, filepath.Join(root, "app.txt")))
	assert.Equal(t, "user", readFileString(t, userFile))
	info, err := os.Stat(plannedDir)
	require.NoError(t, err, "pre-existing unowned directory must survive rollback")
	assert.True(t, info.IsDir())
	entries, err := os.ReadDir(plannedDir)
	require.NoError(t, err)
	assert.Empty(t, entries)
	assert.Equal(t, stateV1, readFileString(t, filepath.Join(root, exeformat.StateName)))

	newRoot := filepath.Join(localAppData, "Programs", "TestAppPreNew")
	cleanupInstall(t, newRoot, env)
	newInstall := buildTestInstallerWith(t, "TestAppPreNew", true, "TestAppPreNew", map[string]string{"app.txt": "v1"}, "",
		func(info *nfpm.Info) {
			info.Scripts.PreInstall = writeTempScript(t, "exit 3")
		})
	assert.NotZero(t, runInstaller(t, newInstall, t.TempDir(), env, "/quiet"))
	_, err = os.Stat(newRoot)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestWindowsInstallerUninstallFromOriginalCopyLeavesUserFiles(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppOrigUninst")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	cleanupInstall(t, root, env)
	installer := buildTestInstallerWith(t, "TestAppOrigUninst", true, "TestAppOrigUninst", map[string]string{"app.txt": "app"}, "", nil)
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))
	userFile := filepath.Join(root, "user.txt")
	require.NoError(t, os.WriteFile(userFile, []byte("keep"), 0o600))
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/uninstall", "/quiet"))
	assert.Equal(t, "keep", readFileString(t, userFile))
	_, err := os.Stat(filepath.Join(root, "app.txt"))
	assert.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(filepath.Join(root, exeformat.UninstallerName))
	assert.ErrorIs(t, err, os.ErrNotExist)
	const regKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppOrigUninst`
	_, ok := regQuery(t, regKey, "DisplayName")
	assert.False(t, ok)
}

func TestWindowsInstallerExpandsConfigPathRecursively(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppCfgChain")
	env := map[string]string{
		"LOCALAPPDATA":  localAppData,
		"NFPM_CFG_BASE": "%LOCALAPPDATA%",
	}
	configDir := filepath.Join(localAppData, "TestAppCfgChainData")
	cleanupInstall(t, root, env)
	t.Cleanup(func() { _ = os.RemoveAll(configDir) })
	installer := buildTestInstallerWith(t, "TestAppCfgChain", true, "TestAppCfgChain", map[string]string{"app.txt": "app"}, "",
		func(info *nfpm.Info) {
			info.EXE.ConfigPath = `%NFPM_CFG_BASE%\TestAppCfgChainData`
		})
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))
	require.NoError(t, os.MkdirAll(configDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "settings.txt"), []byte("settings"), 0o600))
	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	require.Equal(t, exitCodeCleanupPending, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet", "/remove-config"))
	_, err := os.Stat(configDir)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestWindowsInstallerRejectsConfigPathAliasingInstallDir(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppAlias")
	programsDir := filepath.Join(localAppData, "Programs")
	require.NoError(t, os.MkdirAll(programsDir, 0o755))
	aliasPath := filepath.Join(t.TempDir(), "ProgramsLink")
	if out, err := exec.Command("cmd.exe", "/c", "mklink", "/J", aliasPath, programsDir).CombinedOutput(); err != nil {
		t.Skipf("junctions unavailable: %v: %s", err, out)
	}
	env := map[string]string{"LOCALAPPDATA": localAppData, "NFPM_ALIAS": aliasPath}
	cleanupInstall(t, root, env)
	t.Cleanup(func() { _ = os.Remove(aliasPath) })
	installer := buildTestInstallerWith(t, "TestAppAlias", true, "TestAppAlias", map[string]string{"app.txt": "app"}, "",
		func(info *nfpm.Info) {
			info.EXE.ConfigPath = `%NFPM_ALIAS%\TestAppAlias`
		})
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))
	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	assert.NotZero(t, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet", "/remove-config"))
	assert.Equal(t, "app", readFileString(t, filepath.Join(root, "app.txt")))
	const regKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppAlias`
	_, ok := regQuery(t, regKey, "DisplayName")
	assert.True(t, ok)
}

func TestWindowsInstallerIgnoresPathHijack(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppPathSafe")
	evilDir := t.TempDir()
	for _, name := range []string{"cmd.exe", "powershell.exe", "taskkill.exe", "ping.exe"} {
		require.NoError(t, os.WriteFile(filepath.Join(evilDir, name), []byte("not an executable"), 0o600))
	}
	preMarker := filepath.Join(t.TempDir(), "pre.txt")
	postMarker := filepath.Join(t.TempDir(), "post.txt")
	env := map[string]string{
		"LOCALAPPDATA":     localAppData,
		"PATH":             evilDir,
		"NFPM_PRE_MARKER":  preMarker,
		"NFPM_POST_MARKER": postMarker,
	}
	cleanupInstall(t, root, env)
	preScript := filepath.Join(t.TempDir(), "pre.bat")
	require.NoError(t, os.WriteFile(preScript, []byte("@echo off\r\necho run> \"%NFPM_PRE_MARKER%\"\r\n"), 0o600))
	postScript := filepath.Join(t.TempDir(), "post.bat")
	require.NoError(t, os.WriteFile(postScript, []byte("@echo off\r\necho run> \"%NFPM_POST_MARKER%\"\r\n"), 0o600))
	installer := buildTestInstallerWith(t, "TestAppPathSafe", true, "TestAppPathSafe", map[string]string{"app.txt": "app"}, "",
		func(info *nfpm.Info) {
			info.Scripts.PreInstall = preScript
			info.Scripts.PostRemove = postScript
		})
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))
	assert.Equal(t, "run", strings.TrimSpace(readFileString(t, preMarker)))
	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	require.Equal(t, exitCodeCleanupPending, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
	assert.Equal(t, "run", strings.TrimSpace(readFileString(t, postMarker)))
}

func TestWindowsInstallerRejectsCrossScopeRegistration(t *testing.T) {
	requireElevated(t)
	localAppData := t.TempDir()
	programFiles := t.TempDir()
	rootMachine := filepath.Join(programFiles, "TestAppScope")
	rootUser := filepath.Join(localAppData, "Programs", "TestAppScope")
	env := map[string]string{"LOCALAPPDATA": localAppData, "ProgramFiles": programFiles}
	cleanupInstall(t, rootMachine, env)
	cleanupInstall(t, rootUser, env)
	t.Cleanup(func() {
		_ = exec.Command("reg.exe", "delete", `HKLM\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppScope`, "/f").Run()
		_ = exec.Command("reg.exe", "delete", `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppScope`, "/f").Run()
		_ = os.RemoveAll(rootMachine)
		_ = os.RemoveAll(rootUser)
	})
	machine := buildTestInstallerWith(t, "TestAppScope", false, "TestAppScope", map[string]string{"app.txt": "machine"}, "", nil)
	require.Zero(t, runInstaller(t, machine, t.TempDir(), env, "/quiet"))
	user := buildTestInstallerWith(t, "TestAppScope", true, "TestAppScope", map[string]string{"app.txt": "user"}, "", nil)
	assert.NotZero(t, runInstaller(t, user, t.TempDir(), env, "/quiet"))
	assert.Equal(t, "machine", readFileString(t, filepath.Join(rootMachine, "app.txt")))
	_, err := os.Stat(rootUser)
	assert.ErrorIs(t, err, os.ErrNotExist)
	out, ok := regQuery(t, `HKLM\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppScope`, "DisplayName")
	assert.True(t, ok, out)
}

func TestWindowsInstallerRejectsConcurrentCrossScopeInstall(t *testing.T) {
	requireElevated(t)
	localAppData := t.TempDir()
	// Windows can reset ProgramFiles in a child process environment (notably
	// in Win Boat), so use a unique, cleaned folder under the real machine
	// root rather than assuming a temporary override will be honored.
	programFiles := os.Getenv("ProgramFiles")
	if programFiles == "" {
		t.Skip("machine-scope test requires ProgramFiles")
	}
	const name = "TestAppConcurrentScope"
	rootMachine := filepath.Join(programFiles, name+"Machine")
	rootUser := filepath.Join(localAppData, "Programs", name+"User")
	machineKey := `HKLM\Software\Microsoft\Windows\CurrentVersion\Uninstall\` + name
	userKey := `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\` + name
	t.Cleanup(func() {
		_ = exec.Command("reg.exe", "delete", machineKey, "/f").Run()
		_ = exec.Command("reg.exe", "delete", userKey, "/f").Run()
		_ = os.RemoveAll(rootMachine)
		_ = os.RemoveAll(rootUser)
	})

	release := filepath.Join(t.TempDir(), "release")
	machineReady := filepath.Join(t.TempDir(), "machine-ready")
	userReady := filepath.Join(t.TempDir(), "user-ready")
	script := filepath.Join(t.TempDir(), "barrier.cmd")
	require.NoError(t, os.WriteFile(script, []byte("@echo off\r\ntype nul > \"%NFPM_SCOPE_READY%\"\r\n:wait\r\nif exist \"%NFPM_SCOPE_RELEASE%\" goto done\r\n%SystemRoot%\\System32\\ping.exe -n 1 127.0.0.1 >NUL\r\ngoto wait\r\n:done\r\n"), 0o600))
	machine := buildTestInstallerWith(t, name, false, name+"Machine", map[string]string{"app.txt": "machine"}, "",
		func(info *nfpm.Info) { info.Scripts.PreInstall = script })
	user := buildTestInstallerWith(t, name, true, name+"User", map[string]string{"app.txt": "user"}, "",
		func(info *nfpm.Info) { info.Scripts.PreInstall = script })

	type installResult struct {
		scope  string
		err    error
		output string
	}
	done := make(chan installResult, 2)
	var commands []*exec.Cmd
	remaining := 0
	finished := false
	t.Cleanup(func() {
		_ = os.WriteFile(release, []byte("release"), 0o600)
		if finished {
			return
		}
		for _, cmd := range commands {
			if cmd != nil && cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		}
		for remaining > 0 {
			select {
			case <-done:
				remaining--
			case <-time.After(5 * time.Second):
				return
			}
		}
	})
	start := func(scope, installer, ready string) {
		cmd := exec.Command(installer, "/quiet")
		cmd.Dir = t.TempDir()
		cmd.Env = withEnv(map[string]string{
			"LOCALAPPDATA":       localAppData,
			"NFPM_SCOPE_READY":   ready,
			"NFPM_SCOPE_RELEASE": release,
		})
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		require.NoError(t, cmd.Start())
		commands = append(commands, cmd)
		remaining++
		go func() {
			err := cmd.Wait()
			done <- installResult{scope: scope, err: err, output: stdout.String() + stderr.String()}
		}()
	}
	start("per-machine", machine, machineReady)
	start("per-user", user, userReady)

	// Both markers are written by pre-install hooks, after the early registry
	// check. Thus both operations have observed an empty opposite scope before
	// either is allowed to register.
	waitForPath(t, machineReady, 15*time.Second)
	waitForPath(t, userReady, 15*time.Second)
	require.NoError(t, os.WriteFile(release, []byte("release"), 0o600))

	results := make([]installResult, 0, 2)
	for len(results) < 2 {
		select {
		case result := <-done:
			remaining--
			results = append(results, result)
		case <-time.After(20 * time.Second):
			t.Fatal("concurrent cross-scope installers did not finish")
		}
	}
	finished = true
	successes := 0
	for _, result := range results {
		if result.err == nil {
			successes++
			continue
		}
		assert.Contains(t, result.output, "already installed", "%s installer failed for an unexpected reason: %v", result.scope, result.err)
	}
	assert.Equal(t, 1, successes, "exactly one opposite-scope install must commit: %+v", results)

	machineReg, machineRegistered := regQuery(t, machineKey, "DisplayName")
	userReg, userRegistered := regQuery(t, userKey, "DisplayName")
	assert.True(t, machineRegistered != userRegistered, "exactly one registry scope must remain: HKLM=%q HKCU=%q", machineReg, userReg)
	_, machineFileErr := os.Stat(filepath.Join(rootMachine, "app.txt"))
	_, userFileErr := os.Stat(filepath.Join(rootUser, "app.txt"))
	assert.True(t, (machineFileErr == nil) != (userFileErr == nil), "the losing install must roll back its files: machine=%v user=%v", machineFileErr, userFileErr)
}

func TestWindowsInstallerDisplayIconFallback(t *testing.T) {
	t.Run("icon-capable shortcut target", func(t *testing.T) {
		localAppData := t.TempDir()
		root := filepath.Join(localAppData, "Programs", "TestAppIconFallback")
		env := map[string]string{"LOCALAPPDATA": localAppData}
		cleanupInstall(t, root, env)
		installer := buildTestInstallerWith(t, "TestAppIconFallback", true, "TestAppIconFallback",
			map[string]string{"app.exe": "binary"}, "", func(info *nfpm.Info) {
				info.EXE.Shortcuts = []nfpm.EXEShortcut{{
					Name: "Test App", Target: "/app.exe",
				}}
			})
		require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))
		const key = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppIconFallback`
		out, ok := regQuery(t, key, "DisplayIcon")
		require.True(t, ok, out)
		assert.Contains(t, out, "app.exe")
	})

	t.Run("non-icon shortcut target", func(t *testing.T) {
		localAppData := t.TempDir()
		root := filepath.Join(localAppData, "Programs", "TestAppTxtShortcut")
		env := map[string]string{"LOCALAPPDATA": localAppData}
		cleanupInstall(t, root, env)
		installer := buildTestInstallerWith(t, "TestAppTxtShortcut", true, "TestAppTxtShortcut",
			map[string]string{"app.txt": "text"}, "", func(info *nfpm.Info) {
				info.EXE.Shortcuts = []nfpm.EXEShortcut{{
					Name: "Test App", Target: "/app.txt",
				}}
			})
		require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))
		const key = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppTxtShortcut`
		out, ok := regQuery(t, key, "DisplayIcon")
		require.True(t, ok, out)
		assert.Contains(t, out, exeformat.UninstallerName)
	})
}

func TestWindowsInstallerRollbackAcrossFileAndDirectoryTransitions(t *testing.T) {
	requirePowerShellHooks(t)
	for _, tt := range []struct {
		name          string
		v1            map[string]string
		v2            map[string]string
		expectPath    string
		expectContent string
		assertV1      func(*testing.T, string)
	}{
		{
			name:          "file to directory",
			v1:            map[string]string{"data": "file-v1"},
			v2:            map[string]string{"data/config.txt": "nested-v2"},
			expectPath:    "data/config.txt",
			expectContent: "nested-v2",
			assertV1: func(t *testing.T, root string) {
				assert.Equal(t, "file-v1", readFileString(t, filepath.Join(root, "data")))
			},
		},
		{
			name:          "directory to file",
			v1:            map[string]string{"data/config.txt": "nested-v1"},
			v2:            map[string]string{"data": "file-v2"},
			expectPath:    "data",
			expectContent: "file-v2",
			assertV1: func(t *testing.T, root string) {
				assert.Equal(t, "nested-v1", readFileString(t, filepath.Join(root, "data", "config.txt")))
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			localAppData := t.TempDir()
			const name = "TestAppRollbackTransition"
			root := filepath.Join(localAppData, "Programs", name)
			marker := filepath.Join(t.TempDir(), "hook-reached.txt")
			env := map[string]string{
				"LOCALAPPDATA":         localAppData,
				"NFPM_ROLLBACK_MARKER": marker,
				"NFPM_EXPECT_PATH":     tt.expectPath,
				"NFPM_EXPECT_CONTENT":  tt.expectContent,
			}
			cleanupInstall(t, root, env)
			v1 := buildTestInstallerWith(t, name, true, name, tt.v1, "", nil)
			require.Zero(t, runInstaller(t, v1, t.TempDir(), env, "/quiet"))
			stateV1 := readFileString(t, filepath.Join(root, exeformat.StateName))
			script := `$p = Join-Path $env:NFPM_INSTALL_DIR $env:NFPM_EXPECT_PATH
if (-not (Test-Path -LiteralPath $p -PathType Leaf)) { exit 9 }
if ((Get-Content -LiteralPath $p -Raw).Trim() -ne $env:NFPM_EXPECT_CONTENT) { exit 9 }
Set-Content -LiteralPath $env:NFPM_ROLLBACK_MARKER -Value 'reached'
exit 3`
			v2 := buildTestInstallerWith(t, name, true, name, tt.v2, script, nil)
			assert.NotZero(t, runInstaller(t, v2, t.TempDir(), env, "/quiet"))
			assert.Equal(t, "reached", strings.TrimSpace(readFileString(t, marker)),
				"post-install hook must observe the v2 layout before failing")
			tt.assertV1(t, root)
			assert.Equal(t, stateV1, readFileString(t, filepath.Join(root, exeformat.StateName)))
		})
	}
}

func TestWindowsInstallerRollbackPreservesUnownedFile(t *testing.T) {
	requirePowerShellHooks(t)
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppKeepUnowned")
	ready := filepath.Join(t.TempDir(), "ready")
	release := filepath.Join(t.TempDir(), "release")
	env := map[string]string{
		"LOCALAPPDATA": localAppData,
		"NFPM_READY":   ready,
		"NFPM_RELEASE": release,
	}
	cleanupInstall(t, root, env)
	unowned := filepath.Join(root, "unowned.txt")
	t.Cleanup(func() { _ = os.Remove(unowned) })
	v1 := buildTestInstallerWith(t, "TestAppKeepUnowned", true, "TestAppKeepUnowned", map[string]string{"app.txt": "v1"}, "", nil)
	require.Zero(t, runInstaller(t, v1, t.TempDir(), env, "/quiet"))
	stateV1 := readFileString(t, filepath.Join(root, exeformat.StateName))
	script := `Set-Content -LiteralPath $env:NFPM_READY -Value 'ready'
while (-not (Test-Path -LiteralPath $env:NFPM_RELEASE)) { Start-Sleep -Milliseconds 50 }
exit 3`
	v2 := buildTestInstallerWith(t, "TestAppKeepUnowned", true, "TestAppKeepUnowned", map[string]string{"app.txt": "v2"}, "",
		func(info *nfpm.Info) {
			info.Scripts.PostInstall = writeTempScript(t, script)
		})
	cmd := exec.Command(v2, "/quiet")
	cmd.Dir = t.TempDir()
	cmd.Env = withEnv(env)
	require.NoError(t, cmd.Start())
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			require.FailNow(t, "installer hook did not reach pause marker")
		}
		time.Sleep(50 * time.Millisecond)
	}
	require.NoError(t, os.WriteFile(unowned, []byte("keep"), 0o600))
	require.NoError(t, os.WriteFile(release, []byte("go"), 0o600))
	require.Error(t, cmd.Wait(), "upgrade with failing post-install hook must fail")
	assert.Equal(t, "keep", readFileString(t, unowned))
	assert.Equal(t, "v1", readFileString(t, filepath.Join(root, "app.txt")))
	assert.Equal(t, stateV1, readFileString(t, filepath.Join(root, exeformat.StateName)))
}

func TestWindowsInstallerReplacesNestedOwnedDirectory(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppNestedDir")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	cleanupInstall(t, root, env)
	v1 := buildTestInstallerWith(t, "TestAppNestedDir", true, "TestAppNestedDir", map[string]string{"data/sub/config.txt": "nested"}, "", nil)
	require.Zero(t, runInstaller(t, v1, t.TempDir(), env, "/quiet"))
	v2 := buildTestInstallerWith(t, "TestAppNestedDir", true, "TestAppNestedDir", map[string]string{"data": "file"}, "", nil)
	require.Zero(t, runInstaller(t, v2, t.TempDir(), env, "/quiet"))
	assert.Equal(t, "file", readFileString(t, filepath.Join(root, "data")))
	info, err := os.Stat(filepath.Join(root, "data"))
	require.NoError(t, err)
	assert.False(t, info.IsDir())
	state := readFileString(t, filepath.Join(root, exeformat.StateName))
	assert.NotContains(t, state, "data/sub")
}

func TestWindowsInstallerUpgradePreservesRequiredDirectoryOnCaseChange(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppCaseDir")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	cleanupInstall(t, root, env)
	v1 := buildTestInstallerWith(t, "TestAppCaseDir", true, "TestAppCaseDir", map[string]string{"app.txt": "v1"}, "",
		func(info *nfpm.Info) {
			info.Contents = append(info.Contents, &files.Content{Type: files.TypeDir, Destination: "/Cache"})
		})
	require.Zero(t, runInstaller(t, v1, t.TempDir(), env, "/quiet"))
	info, err := os.Stat(filepath.Join(root, "Cache"))
	require.NoError(t, err)
	require.True(t, info.IsDir())

	v2 := buildTestInstallerWith(t, "TestAppCaseDir", true, "TestAppCaseDir", map[string]string{"app.txt": "v2"}, "",
		func(info *nfpm.Info) {
			info.Contents = append(info.Contents, &files.Content{Type: files.TypeDir, Destination: "/cache"})
		})
	require.Zero(t, runInstaller(t, v2, t.TempDir(), env, "/quiet"))
	info, err = os.Stat(filepath.Join(root, "cache"))
	require.NoError(t, err, "required directory must survive a case-only upgrade")
	assert.True(t, info.IsDir())

	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	require.Equal(t, exitCodeCleanupPending, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
	_, err = os.Stat(filepath.Join(root, "Cache"))
	assert.ErrorIs(t, err, os.ErrNotExist, "required directory must be removed on uninstall")
}

func TestWindowsInstallerUninstallPreservesPreexistingDirectory(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppPreexistingDir")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	cleanupInstall(t, root, env)
	pluginsDir := filepath.Join(root, "plugins")
	require.NoError(t, os.MkdirAll(pluginsDir, 0o755))
	installer := buildTestInstallerWith(t, "TestAppPreexistingDir", true, "TestAppPreexistingDir",
		map[string]string{
			"plugins/plugin.dll":      "plugin",
			"created/nested/info.txt": "created",
		}, "", nil)
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))
	assert.Equal(t, "plugin", readFileString(t, filepath.Join(root, "plugins", "plugin.dll")))
	var state struct {
		Dirs []string `json:"dirs"`
	}
	require.NoError(t, json.Unmarshal([]byte(readFileString(t, filepath.Join(root, exeformat.StateName))), &state))
	assert.NotContains(t, state.Dirs, "plugins", "pre-existing directory must not become package-owned")
	assert.Contains(t, state.Dirs, "created", "installer-created parent directory must be owned")

	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	require.Equal(t, exitCodeCleanupPending, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
	_, err := os.Stat(filepath.Join(root, "plugins", "plugin.dll"))
	assert.ErrorIs(t, err, os.ErrNotExist)
	info, err := os.Stat(pluginsDir)
	require.NoError(t, err, "pre-existing empty parent directory must survive uninstall")
	assert.True(t, info.IsDir())
	entries, err := os.ReadDir(pluginsDir)
	require.NoError(t, err)
	assert.Empty(t, entries)
	_, err = os.Stat(filepath.Join(root, "created"))
	assert.ErrorIs(t, err, os.ErrNotExist, "installer-created sibling directory must be removed")
}

func TestWindowsInstallerInteractiveUninstallHonorsClearedConfigCheckbox(t *testing.T) {
	localAppData := t.TempDir()
	const name = "TestAppConfigCheckbox"
	root := filepath.Join(localAppData, "Programs", name)
	configDir := filepath.Join(localAppData, name+"Cfg")
	configFile := filepath.Join(configDir, "settings.txt")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	cleanupInstall(t, root, env)
	t.Cleanup(func() { _ = os.RemoveAll(configDir) })
	installer := buildTestInstallerWith(t, name, true, name, map[string]string{"app.txt": "app"}, "",
		func(info *nfpm.Info) {
			info.EXE.DisplayName = "Test App Config"
			info.EXE.ConfigPath = `%LOCALAPPDATA%\` + name + `Cfg`
		})
	require.NoError(t, os.MkdirAll(configDir, 0o755))
	require.NoError(t, os.WriteFile(configFile, []byte("settings"), 0o600))
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))

	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	require.NoError(t, runInteractiveUninstaller(uninstaller, t.TempDir(), env, "Test App Config Uninstall", true, 10*time.Second),
		"interactive uninstall must succeed")

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	_, err := os.Stat(root)
	assert.ErrorIs(t, err, os.ErrNotExist)
	assert.Equal(t, "settings", readFileString(t, configFile),
		"clearing the prechecked checkbox must keep configuration data")
}

func TestWindowsInstallerInteractiveUninstallFailureIsBounded(t *testing.T) {
	localAppData := t.TempDir()
	const name = "TestAppInteractiveFail"
	root := filepath.Join(localAppData, "Programs", name)
	configDir := filepath.Join(localAppData, name+"Cfg")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	const regKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\` + name
	t.Cleanup(func() {
		_ = os.RemoveAll(root)
		_ = os.RemoveAll(configDir)
		_ = exec.Command("reg.exe", "delete", regKey, "/f").Run()
	})
	installer := buildTestInstallerWith(t, name, true, name, map[string]string{"app.txt": "app"}, "",
		func(info *nfpm.Info) {
			info.EXE.DisplayName = "Test App Fail"
			info.EXE.ConfigPath = `%LOCALAPPDATA%\` + name + `Cfg`
			script := filepath.Join(t.TempDir(), "fail.cmd")
			require.NoError(t, os.WriteFile(script, []byte("@echo off\r\nexit /b 1\r\n"), 0o600))
			info.Scripts.PreRemove = script
		})
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))

	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	const exitDeadline = time.Second
	start := time.Now()
	err := runInteractiveUninstaller(uninstaller, t.TempDir(), env, "Test App Fail Uninstall", true, exitDeadline)
	elapsed := time.Since(start)
	require.Error(t, err, "failing interactive uninstall must be reported")
	assert.Less(t, elapsed, exitDeadline+5*time.Second, "failure must be reported within the exit deadline")
	assert.Equal(t, "app", readFileString(t, filepath.Join(root, "app.txt")),
		"failing uninstall hook must not remove installed files")
}

func TestWindowsInstallerRejectsDirectoryReplacementWithUnownedChild(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppUnownedChild")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	cleanupInstall(t, root, env)
	v1 := buildTestInstallerWith(t, "TestAppUnownedChild", true, "TestAppUnownedChild", map[string]string{"data/sub/config.txt": "nested"}, "", nil)
	require.Zero(t, runInstaller(t, v1, t.TempDir(), env, "/quiet"))
	stateV1 := readFileString(t, filepath.Join(root, exeformat.StateName))
	userFile := filepath.Join(root, "data", "sub", "user.txt")
	require.NoError(t, os.WriteFile(userFile, []byte("keep"), 0o600))
	t.Cleanup(func() { _ = os.Remove(userFile) })
	v2 := buildTestInstallerWith(t, "TestAppUnownedChild", true, "TestAppUnownedChild", map[string]string{"data": "file"}, "", nil)
	assert.NotZero(t, runInstaller(t, v2, t.TempDir(), env, "/quiet"))
	assert.Equal(t, "nested", readFileString(t, filepath.Join(root, "data", "sub", "config.txt")))
	assert.Equal(t, "keep", readFileString(t, userFile))
	assert.Equal(t, stateV1, readFileString(t, filepath.Join(root, exeformat.StateName)))
}

func TestWindowsInstallerUninstallRejectsWrongInstallDir(t *testing.T) {
	localAppData := t.TempDir()
	const name = "TestAppUninstOwnership"
	rootA := filepath.Join(localAppData, "Programs", "UninstOwnA")
	rootB := filepath.Join(localAppData, "Programs", "UninstOwnB")
	marker := filepath.Join(t.TempDir(), "wrong-hook-runs.txt")
	env := map[string]string{"LOCALAPPDATA": localAppData, "NFPM_HOOK_MARKER": marker}
	cleanupInstall(t, rootA, env)
	t.Cleanup(func() { _ = os.RemoveAll(rootB) })
	first := buildTestInstallerWith(t, name, true, "UninstOwnA", map[string]string{"app.txt": "installed"}, "", nil)
	require.Zero(t, runInstaller(t, first, t.TempDir(), env, "/quiet"))
	stateA := readFileString(t, filepath.Join(rootA, exeformat.StateName))
	require.NoError(t, os.MkdirAll(rootB, 0o755))
	unrelatedUninstaller := filepath.Join(rootB, exeformat.UninstallerName)
	require.NoError(t, os.WriteFile(unrelatedUninstaller, []byte("unrelated uninstaller"), 0o600))
	keep := filepath.Join(rootB, "keep.txt")
	require.NoError(t, os.WriteFile(keep, []byte("keep"), 0o600))
	wrong := buildTestInstallerWith(t, name, true, "UninstOwnB", map[string]string{"app.txt": "wrong"}, "",
		func(info *nfpm.Info) {
			info.Scripts.PostRemove = writeTempScript(t, `Set-Content -LiteralPath $env:NFPM_HOOK_MARKER -Value 'run'`)
		})
	assert.NotZero(t, runInstaller(t, wrong, t.TempDir(), env, "/uninstall", "/quiet"))
	const regKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppUninstOwnership`
	out, ok := regQuery(t, regKey, "InstallLocation")
	require.True(t, ok, out)
	assert.Contains(t, out, "UninstOwnA")
	assert.Equal(t, "installed", readFileString(t, filepath.Join(rootA, "app.txt")))
	assert.Equal(t, stateA, readFileString(t, filepath.Join(rootA, exeformat.StateName)))
	assert.Equal(t, "unrelated uninstaller", readFileString(t, unrelatedUninstaller))
	assert.Equal(t, "keep", readFileString(t, keep))
	_, err := os.Stat(marker)
	assert.ErrorIs(t, err, os.ErrNotExist, "hooks must not run for an installer targeting another location")
}

func TestWindowsInstallerUninstallKeepsEntryWhenInstalledUninstallerLocked(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppLockedUninst")
	marker := filepath.Join(t.TempDir(), "hook-runs.txt")
	env := map[string]string{"LOCALAPPDATA": localAppData, "NFPM_HOOK_MARKER": marker}
	cleanupInstall(t, root, env)
	v1 := buildTestInstallerWith(t, "TestAppLockedUninst", true, "TestAppLockedUninst", map[string]string{"app.txt": "v1"}, "",
		func(info *nfpm.Info) {
			info.Version = "1.2.3"
			info.EXE.DisplayName = "TestApp v1"
			info.EXE.Publisher = "Publisher v1"
			info.Scripts.PostRemove = writeTempCmdScript(t, "@echo off\r\necho run>> \"%NFPM_HOOK_MARKER%\"\r\n")
		})
	v2 := buildTestInstallerWith(t, "TestAppLockedUninst", true, "TestAppLockedUninst", map[string]string{"app.txt": "v2"}, "",
		func(info *nfpm.Info) {
			info.Version = "1.2.4"
			info.EXE.DisplayName = "TestApp v2"
			info.EXE.Publisher = "Publisher v2"
			info.Scripts.PostRemove = writeTempCmdScript(t, "@echo off\r\necho run>> \"%NFPM_HOOK_MARKER%\"\r\n")
		})
	require.Zero(t, runInstaller(t, v1, t.TempDir(), env, "/quiet"))
	require.Zero(t, runInstaller(t, v2, t.TempDir(), env, "/quiet"))
	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	uninstallerPtr, err := windows.UTF16PtrFromString(uninstaller)
	require.NoError(t, err)
	handle, err := windows.CreateFile(uninstallerPtr, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	require.NoError(t, err)
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = windows.CloseHandle(handle)
		}
	})
	assert.NotZero(t, runInstaller(t, v2, t.TempDir(), env, "/uninstall", "/quiet"))
	const regKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppLockedUninst`
	out, ok := regQuery(t, regKey, "DisplayName")
	assert.True(t, ok, "uninstall entry must be restored when the installed uninstaller cannot be removed: %s", out)
	assert.Contains(t, out, "TestApp v2", "restored entry must keep the installed version's metadata")
	out, ok = regQuery(t, regKey, "DisplayVersion")
	require.True(t, ok, out)
	assert.Contains(t, out, "1.2.4")
	out, ok = regQuery(t, regKey, "Publisher")
	require.True(t, ok, out)
	assert.Contains(t, out, "Publisher v2")
	_, err = os.Stat(filepath.Join(root, exeformat.StateName))
	assert.NoError(t, err, "finalization state must be restored for retry")
	assert.Len(t, strings.Split(strings.TrimSpace(readFileString(t, marker)), "\n"), 1, "postremove should have run once")
	require.NoError(t, windows.CloseHandle(handle))
	closed = true
	require.Zero(t, runInstaller(t, v2, t.TempDir(), env, "/uninstall", "/quiet"))
	assert.Len(t, strings.Split(strings.TrimSpace(readFileString(t, marker)), "\n"), 1, "completed hook must not run again")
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

func TestWindowsInstallerUninstallFromInstalledCopyWithoutRegistryEntry(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppNoRegistry")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	cleanupInstall(t, root, env)
	installer := buildTestInstallerWith(t, "TestAppNoRegistry", true, "TestAppNoRegistry", map[string]string{"app.txt": "app"}, "", nil)
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))
	const regKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppNoRegistry`
	require.NoError(t, exec.Command("reg.exe", "delete", regKey, "/f").Run())
	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	require.Equal(t, exitCodeCleanupPending, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	_, err := os.Stat(root)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestWindowsInstallerRejectsConcurrentInstall(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppConcurrent")
	marker := filepath.Join(t.TempDir(), "lock-ready")
	release := filepath.Join(t.TempDir(), "lock-release")
	env := map[string]string{
		"LOCALAPPDATA":      localAppData,
		"NFPM_LOCK_READY":   marker,
		"NFPM_LOCK_RELEASE": release,
	}
	cleanupInstall(t, root, env)
	script := filepath.Join(t.TempDir(), "barrier.cmd")
	require.NoError(t, os.WriteFile(script, []byte("@echo off\r\ntype nul > \"%NFPM_LOCK_READY%\"\r\n:wait\r\nif exist \"%NFPM_LOCK_RELEASE%\" goto done\r\n%SystemRoot%\\System32\\ping.exe -n 1 127.0.0.1 >NUL\r\ngoto wait\r\n:done\r\n"), 0o600))
	v1 := buildTestInstallerWith(t, "TestAppConcurrent", true, "TestAppConcurrent", map[string]string{"first.txt": "first"}, "",
		func(info *nfpm.Info) {
			info.Scripts.PreInstall = script
		})
	v2 := buildTestInstallerWith(t, "TestAppConcurrent", true, "TestAppConcurrent", map[string]string{"second.txt": "second"}, "", nil)
	first := exec.Command(v1, "/quiet")
	first.Dir = t.TempDir()
	first.Env = withEnv(env)
	require.NoError(t, first.Start())
	done := make(chan error, 1)
	go func() { done <- first.Wait() }()
	finished := false
	t.Cleanup(func() {
		_ = os.WriteFile(release, []byte("release"), 0o600)
		if !finished {
			_ = first.Process.Kill()
			<-done
		}
	})
	waitForPath(t, marker, 10*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	second := exec.CommandContext(ctx, v2, "/quiet")
	second.Dir = t.TempDir()
	second.Env = withEnv(env)
	out, err := second.CombinedOutput()
	require.NoError(t, ctx.Err(), "second installer must not block on the active lock")
	require.Error(t, err, "second installer must reject the busy install: %s", out)
	assert.Contains(t, string(out), "in progress")

	require.NoError(t, os.WriteFile(release, []byte("release"), 0o600))
	select {
	case err := <-done:
		finished = true
		require.NoError(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("first installer did not finish after releasing the hook")
	}
	assert.Equal(t, "first", readFileString(t, filepath.Join(root, "first.txt")))
	_, err = os.Stat(filepath.Join(root, "second.txt"))
	assert.ErrorIs(t, err, os.ErrNotExist)

	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	require.Equal(t, exitCodeCleanupPending, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
	waitForPathGone(t, root, 10*time.Second)
}

func TestWindowsInstallerRejectsConcurrentInstallAcrossRoots(t *testing.T) {
	localAppData := t.TempDir()
	rootA := filepath.Join(localAppData, "Programs", "TestAppCrossRootA")
	rootB := filepath.Join(localAppData, "Programs", "TestAppCrossRootB")
	marker := filepath.Join(t.TempDir(), "lock-ready")
	release := filepath.Join(t.TempDir(), "lock-release")
	env := map[string]string{
		"LOCALAPPDATA":      localAppData,
		"NFPM_LOCK_READY":   marker,
		"NFPM_LOCK_RELEASE": release,
	}
	cleanupInstall(t, rootA, env)
	t.Cleanup(func() { _ = os.RemoveAll(rootB) })
	script := filepath.Join(t.TempDir(), "barrier.cmd")
	require.NoError(t, os.WriteFile(script, []byte("@echo off\r\ntype nul > \"%NFPM_LOCK_READY%\"\r\n:wait\r\nif exist \"%NFPM_LOCK_RELEASE%\" goto done\r\n%SystemRoot%\\System32\\ping.exe -n 1 127.0.0.1 >NUL\r\ngoto wait\r\n:done\r\n"), 0o600))
	first := buildTestInstallerWith(t, "TestAppCrossRoot", true, "TestAppCrossRootA", map[string]string{"first.txt": "first"}, "",
		func(info *nfpm.Info) {
			info.Scripts.PreInstall = script
		})
	second := buildTestInstallerWith(t, "TestAppCrossRoot", true, "TestAppCrossRootB", map[string]string{"second.txt": "second"}, "", nil)
	cmd := exec.Command(first, "/quiet")
	cmd.Dir = t.TempDir()
	cmd.Env = withEnv(env)
	require.NoError(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	finished := false
	t.Cleanup(func() {
		_ = os.WriteFile(release, []byte("release"), 0o600)
		if !finished {
			_ = cmd.Process.Kill()
			<-done
		}
	})
	waitForPath(t, marker, 10*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	other := exec.CommandContext(ctx, second, "/quiet")
	other.Dir = t.TempDir()
	other.Env = withEnv(env)
	out, err := other.CombinedOutput()
	require.NoError(t, ctx.Err(), "second root install must not block on the active registration lock")
	require.Error(t, err, "second root install must reject the busy registration: %s", out)
	assert.Contains(t, string(out), "in progress")
	_, statErr := os.Stat(rootB)
	assert.ErrorIs(t, statErr, os.ErrNotExist, "second root must not be created")

	require.NoError(t, os.WriteFile(release, []byte("release"), 0o600))
	select {
	case err := <-done:
		finished = true
		require.NoError(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("first installer did not finish after releasing the hook")
	}
	const regKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppCrossRoot`
	regOut, ok := regQuery(t, regKey, "InstallLocation")
	require.True(t, ok, regOut)
	assert.Contains(t, regOut, "TestAppCrossRootA")
	uninstaller := filepath.Join(rootA, exeformat.UninstallerName)
	require.Equal(t, exitCodeCleanupPending, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
	waitForPathGone(t, rootA, 10*time.Second)
}

func TestWindowsInstallerRejectsConcurrentUninstall(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppConcurrentUninst")
	marker := filepath.Join(t.TempDir(), "unlock-ready")
	release := filepath.Join(t.TempDir(), "unlock-release")
	env := map[string]string{
		"LOCALAPPDATA":        localAppData,
		"NFPM_UNLOCK_READY":   marker,
		"NFPM_UNLOCK_RELEASE": release,
	}
	cleanupInstall(t, root, env)
	script := filepath.Join(t.TempDir(), "barrier.cmd")
	require.NoError(t, os.WriteFile(script, []byte("@echo off\r\ntype nul > \"%NFPM_UNLOCK_READY%\"\r\n:wait\r\nif exist \"%NFPM_UNLOCK_RELEASE%\" goto done\r\n%SystemRoot%\\System32\\ping.exe -n 1 127.0.0.1 >NUL\r\ngoto wait\r\n:done\r\n"), 0o600))
	installer := buildTestInstallerWith(t, "TestAppConcurrentUninst", true, "TestAppConcurrentUninst", map[string]string{"app.txt": "app"}, "",
		func(info *nfpm.Info) {
			info.Scripts.PreRemove = script
		})
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))
	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	first := exec.Command(uninstaller, "/uninstall", "/quiet")
	first.Dir = t.TempDir()
	first.Env = withEnv(env)
	require.NoError(t, first.Start())
	done := make(chan error, 1)
	go func() { done <- first.Wait() }()
	finished := false
	t.Cleanup(func() {
		_ = os.WriteFile(release, []byte("release"), 0o600)
		if !finished {
			_ = first.Process.Kill()
			<-done
		}
	})
	waitForPath(t, marker, 10*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	second := exec.CommandContext(ctx, uninstaller, "/uninstall", "/quiet")
	second.Dir = t.TempDir()
	second.Env = withEnv(env)
	out, err := second.CombinedOutput()
	require.NoError(t, ctx.Err(), "second uninstall must not block on the active lock")
	require.Error(t, err, "second uninstall must reject the busy install: %s", out)
	assert.Contains(t, string(out), "in progress")

	require.NoError(t, os.WriteFile(release, []byte("release"), 0o600))
	select {
	case err := <-done:
		finished = true
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr)
		assert.Equal(t, exitCodeCleanupPending, exitErr.ExitCode())
	case <-time.After(15 * time.Second):
		t.Fatal("first uninstall did not finish after releasing the hook")
	}
	waitForPathGone(t, root, 10*time.Second)
	const regKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppConcurrentUninst`
	_, ok := regQuery(t, regKey, "DisplayName")
	assert.False(t, ok)
}

func TestWindowsInstallerRejectsStaleUninstallerCopy(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppUpgradeHooks")
	marker := filepath.Join(t.TempDir(), "upgrade-hooks.txt")
	v1Config := filepath.Join(localAppData, "TestAppUpgradeHooksV1")
	v2Config := filepath.Join(localAppData, "TestAppUpgradeHooksV2")
	env := map[string]string{
		"LOCALAPPDATA":     localAppData,
		"NFPM_HOOK_MARKER": marker,
	}
	cleanupInstall(t, root, env)
	t.Cleanup(func() {
		_ = os.RemoveAll(v1Config)
		_ = os.RemoveAll(v2Config)
	})
	require.NoError(t, os.MkdirAll(v1Config, 0o755))
	require.NoError(t, os.MkdirAll(v2Config, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(v1Config, "settings.txt"), []byte("v1"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(v2Config, "settings.txt"), []byte("v2"), 0o600))
	makeHook := func(version string) string {
		script := filepath.Join(t.TempDir(), version+".cmd")
		require.NoError(t, os.WriteFile(script, []byte("@echo off\r\necho "+version+">> \"%NFPM_HOOK_MARKER%\"\r\n"), 0o600))
		return script
	}
	v1 := buildTestInstallerWith(t, "TestAppUpgradeHooks", true, "TestAppUpgradeHooks", map[string]string{"app.txt": "v1"}, "",
		func(info *nfpm.Info) {
			info.Version = "1.0.0"
			info.EXE.ConfigPath = `%LOCALAPPDATA%\TestAppUpgradeHooksV1`
			info.Scripts.PreRemove = makeHook("v1")
		})
	v2 := buildTestInstallerWith(t, "TestAppUpgradeHooks", true, "TestAppUpgradeHooks", map[string]string{"app.txt": "v2"}, "",
		func(info *nfpm.Info) {
			info.Version = "2.0.0"
			info.EXE.ConfigPath = `%LOCALAPPDATA%\TestAppUpgradeHooksV2`
			info.Scripts.PreRemove = makeHook("v2")
		})
	require.Zero(t, runInstaller(t, v1, t.TempDir(), env, "/quiet"))
	require.Zero(t, runInstaller(t, v2, t.TempDir(), env, "/quiet"))
	stateV2 := readFileString(t, filepath.Join(root, exeformat.StateName))

	assert.NotZero(t, runInstaller(t, v1, t.TempDir(), env, "/uninstall", "/quiet", "/remove-config"))
	assert.Equal(t, "v2", readFileString(t, filepath.Join(root, "app.txt")))
	assert.Equal(t, stateV2, readFileString(t, filepath.Join(root, exeformat.StateName)))
	_, err := os.Stat(marker)
	assert.ErrorIs(t, err, os.ErrNotExist, "stale uninstaller must not run hooks")
	_, err = os.Stat(v1Config)
	assert.NoError(t, err)
	_, err = os.Stat(v2Config)
	assert.NoError(t, err)
	const regKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppUpgradeHooks`
	out, ok := regQuery(t, regKey, "DisplayVersion")
	require.True(t, ok, out)
	assert.Contains(t, out, "2.0.0")

	require.Zero(t, runInstaller(t, v2, t.TempDir(), env, "/uninstall", "/quiet", "/remove-config"))
	waitForPathGone(t, root, 10*time.Second)
	assert.Equal(t, "v2", strings.TrimSpace(readFileString(t, marker)))
	_, err = os.Stat(v2Config)
	assert.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(v1Config)
	assert.NoError(t, err)
	_, ok = regQuery(t, regKey, "DisplayName")
	assert.False(t, ok)
}

func TestWindowsInstallerInstalledCopyCleanupRetriesWhenLocked(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppInstalledLocked")
	marker := filepath.Join(t.TempDir(), "locked-hook.txt")
	helperTemp := t.TempDir()
	env := map[string]string{
		"LOCALAPPDATA":     localAppData,
		"NFPM_HOOK_MARKER": marker,
		"NFPM_TEST_TEMP":   helperTemp,
	}
	env, _ = withCleanupTempEnv(env)
	cleanupInstall(t, root, env)
	script := filepath.Join(t.TempDir(), "hook.cmd")
	require.NoError(t, os.WriteFile(script, []byte("@echo off\r\necho run>> \"%NFPM_HOOK_MARKER%\"\r\n"), 0o600))
	installer := buildTestInstallerWith(t, "TestAppInstalledLocked", true, "TestAppInstalledLocked", map[string]string{"app.txt": "app"}, "",
		func(info *nfpm.Info) {
			info.Scripts.PostRemove = script
		})
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))
	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	uninstallerPtr, err := windows.UTF16PtrFromString(uninstaller)
	require.NoError(t, err)
	handle, err := windows.CreateFile(uninstallerPtr, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	require.NoError(t, err)
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = windows.CloseHandle(handle)
		}
	})
	require.Equal(t, exitCodeCleanupPending, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
	statePath := filepath.Join(root, exeformat.StateName)
	const regKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppInstalledLocked`
	waitForNoCleanupHelperDirs(t, helperTemp)
	_, err = os.Stat(statePath)
	require.NoError(t, err, "cleanup failure must restore the finalization state for retry")
	out, ok := regQuery(t, regKey, "DisplayName")
	require.True(t, ok, "cleanup failure must restore the uninstall entry for retry: %s", out)
	assert.Len(t, strings.Split(strings.TrimSpace(readFileString(t, marker)), "\n"), 1, "hook must run once")
	require.NoError(t, windows.CloseHandle(handle))
	closed = true
	require.Equal(t, exitCodeCleanupPending, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
	waitForPathGone(t, root, 10*time.Second)
	waitForNoCleanupHelperDirs(t, helperTemp)
	assert.Len(t, strings.Split(strings.TrimSpace(readFileString(t, marker)), "\n"), 1, "retry must not rerun completed hooks")
	_, ok = regQuery(t, regKey, "DisplayName")
	assert.False(t, ok)
}

func TestWindowsInstallerInstalledCopyCleanupRetriesWithoutState(t *testing.T) {
	localAppData := t.TempDir()
	root := filepath.Join(localAppData, "Programs", "TestAppInstalledNoState")
	helperTemp := t.TempDir()
	env := map[string]string{
		"LOCALAPPDATA":   localAppData,
		"NFPM_TEST_TEMP": helperTemp,
	}
	env, _ = withCleanupTempEnv(env)
	cleanupInstall(t, root, env)
	installer := buildTestInstallerWith(t, "TestAppInstalledNoState", true, "TestAppInstalledNoState", map[string]string{"app.txt": "app"}, "", nil)
	require.Zero(t, runInstaller(t, installer, t.TempDir(), env, "/quiet"))
	// Simulate an installed copy whose state file was removed while the
	// package files were already cleaned up, leaving just the uninstaller.
	require.NoError(t, os.Remove(filepath.Join(root, exeformat.StateName)))
	require.NoError(t, os.Remove(filepath.Join(root, "app.txt")))
	uninstaller := filepath.Join(root, exeformat.UninstallerName)
	uninstallerPtr, err := windows.UTF16PtrFromString(uninstaller)
	require.NoError(t, err)
	handle, err := windows.CreateFile(uninstallerPtr, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	require.NoError(t, err)
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = windows.CloseHandle(handle)
		}
	})
	require.Equal(t, exitCodeCleanupPending, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
	waitForNoCleanupHelperDirs(t, helperTemp)
	statePath := filepath.Join(root, exeformat.StateName)
	var state struct {
		ManifestHash string `json:"manifest_hash"`
		Finalizing   bool   `json:"finalizing"`
	}
	require.NoError(t, json.Unmarshal([]byte(readFileString(t, statePath)), &state))
	assert.NotEmpty(t, state.ManifestHash, "new finalization state must record the release fingerprint")
	assert.True(t, state.Finalizing)
	const regKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TestAppInstalledNoState`
	out, ok := regQuery(t, regKey, "DisplayName")
	require.True(t, ok, "cleanup failure must restore the uninstall entry: %s", out)
	require.NoError(t, windows.CloseHandle(handle))
	closed = true
	// The retry must accept its own restored record instead of rejecting the
	// empty fingerprint from the first finalization attempt.
	require.Equal(t, exitCodeCleanupPending, runInstaller(t, uninstaller, t.TempDir(), env, "/uninstall", "/quiet"))
	waitForPathGone(t, root, 10*time.Second)
	waitForNoCleanupHelperDirs(t, helperTemp)
	_, ok = regQuery(t, regKey, "DisplayName")
	assert.False(t, ok)
}
