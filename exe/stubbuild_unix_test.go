//go:build unix

package exe

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func TestStubColdBuildUnderWriteOnlyUmask(t *testing.T) {
	if os.Getenv("NFPM_STUB_COLD_HELPER") == "1" {
		old := syscall.Umask(0o466)
		defer syscall.Umask(old)
		stub, err := buildStub("amd64")
		if err != nil {
			t.Fatalf("buildStub under write-only umask: %v", err)
		}
		if !hasPEHeader(stub) {
			t.Fatal("compiled stub is not a PE executable")
		}
		cachePath, ok := stubCachePath("probe")
		if !ok {
			t.Fatal("stub cache path unavailable")
		}
		cacheDir := filepath.Dir(cachePath)
		entries, err := os.ReadDir(cacheDir)
		if err != nil {
			t.Fatalf("reading stub cache: %v", err)
		}
		found := false
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "exestub-") && strings.HasSuffix(entry.Name(), ".exe") {
				data, err := os.ReadFile(filepath.Join(cacheDir, entry.Name()))
				if err != nil || !hasPEHeader(data) {
					t.Fatalf("cached stub %s unreadable: %v", entry.Name(), err)
				}
				found = true
			}
		}
		if !found {
			t.Fatal("stub cache entry was not written")
		}
		return
	}
	home := t.TempDir()
	cacheRoot := t.TempDir()
	if runtime.GOOS == "darwin" {
		cacheRoot = filepath.Join(home, "Library", "Caches")
		if err := os.MkdirAll(cacheRoot, 0o700); err != nil {
			t.Fatalf("creating disposable macOS cache directory: %v", err)
		}
	}
	stubCacheDir := filepath.Join(cacheRoot, "nfpm", "exestub")
	if entries, err := os.ReadDir(stubCacheDir); err == nil {
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "exestub-") {
				t.Fatalf("cold-cache test must start without a cached stub, found %s", entry.Name())
			}
		}
	} else if !os.IsNotExist(err) {
		t.Fatalf("checking cold stub cache: %v", err)
	}
	goHome := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestStubColdBuildUnderWriteOnlyUmask$")
	cmd.Env = envWithValues(map[string]string{
		"NFPM_STUB_COLD_HELPER": "1",
		"HOME":                  home,
		"XDG_CACHE_HOME":        cacheRoot,
		"LOCALAPPDATA":          cacheRoot,
		"GOCACHE":               filepath.Join(goHome, "gocache"),
		"GOMODCACHE":            filepath.Join(goHome, "gomodcache"),
		"GOPATH":                filepath.Join(goHome, "gopath"),
	})
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("cold stub build under write-only umask failed: %v\n%s", err, out)
	}
	entries, err := os.ReadDir(stubCacheDir)
	if err != nil {
		t.Fatalf("reading isolated stub cache after cold build: %v", err)
	}
	found := false
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "exestub-") && strings.HasSuffix(entry.Name(), ".exe") {
			found = true
		}
	}
	if !found {
		t.Fatal("cold stub build did not write to the isolated cache directory")
	}
}
