package exe

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func envWithValues(overrides map[string]string) []string {
	env := make([]string, 0, len(os.Environ())+len(overrides))
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if _, ok := overrides[strings.ToUpper(key)]; ok {
			continue
		}
		env = append(env, entry)
	}
	for key, value := range overrides {
		if value != "" {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func TestStubPinsCPUBaseline(t *testing.T) {
	t.Setenv("GOAMD64", "v3")
	t.Setenv("GOARM64", "v9.0")

	files, _, err := stubSourceFiles("amd64")
	if err != nil {
		t.Fatalf("stubSourceFiles: %v", err)
	}
	stub, err := compileStub("amd64", files)
	if err != nil {
		t.Fatalf("compileStub: %v", err)
	}
	path := filepath.Join(t.TempDir(), "stub.exe")
	if err := os.WriteFile(path, stub, 0o600); err != nil {
		t.Fatalf("writing stub: %v", err)
	}
	out, err := exec.Command("go", "version", "-m", path).CombinedOutput()
	if err != nil {
		t.Fatalf("go version -m: %v: %s", err, out)
	}
	metadata := string(out)
	if !strings.Contains(metadata, "GOAMD64=v1") {
		t.Fatalf("stub build metadata must pin GOAMD64=v1, got:\n%s", metadata)
	}
	if strings.Contains(metadata, "GOAMD64=v3") {
		t.Fatalf("stub build metadata must not inherit host GOAMD64, got:\n%s", metadata)
	}

	env := stubBuildEnv("arm64")
	found := false
	for _, entry := range env {
		if entry == "GOARM64=v9.0" {
			t.Fatalf("stub build environment must drop host GOARM64, got %q", entry)
		}
		if entry == "GOARM64=v8.0" {
			found = true
		}
	}
	if !found {
		t.Fatal("stub build environment must pin GOARM64=v8.0")
	}
}

func TestStubCacheKeyIncludesToolchainSettings(t *testing.T) {
	if os.Getenv("NFPM_STUB_CACHE_HELPER") == "1" {
		if _, err := buildStub("amd64"); err != nil {
			t.Fatalf("buildStub: %v", err)
		}
		return
	}
	cacheRoot := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheRoot)
	t.Setenv("LOCALAPPDATA", cacheRoot)
	if runtime.GOOS == "darwin" {
		t.Setenv("HOME", cacheRoot)
	}
	cachePath, ok := stubCachePath("probe")
	if !ok {
		t.Skip("user cache dir unavailable")
	}
	cacheDir := filepath.Dir(cachePath)
	run := func(extra map[string]string) {
		overrides := map[string]string{"NFPM_STUB_CACHE_HELPER": "1", "GOEXPERIMENT": ""}
		for k, v := range extra {
			overrides[k] = v
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestStubCacheKeyIncludesToolchainSettings$")
		cmd.Env = envWithValues(overrides)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("stub build subprocess failed: %v\n%s", err, out)
		}
	}
	cacheFiles := func() int {
		entries, err := os.ReadDir(cacheDir)
		if os.IsNotExist(err) {
			return 0
		}
		if err != nil {
			t.Fatalf("reading stub cache dir: %v", err)
		}
		count := 0
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "exestub-") && strings.HasSuffix(entry.Name(), ".exe") {
				count++
			}
		}
		return count
	}

	run(nil)
	if got := cacheFiles(); got != 1 {
		t.Fatalf("expected one cache entry after first build, got %d", got)
	}
	run(map[string]string{"GOEXPERIMENT": "fieldtrack"})
	if got := cacheFiles(); got != 2 {
		t.Fatalf("expected a new cache entry for changed build settings, got %d", got)
	}
	run(map[string]string{"GOEXPERIMENT": "fieldtrack"})
	if got := cacheFiles(); got != 2 {
		t.Fatalf("expected cached build to be reused, got %d entries", got)
	}
}
