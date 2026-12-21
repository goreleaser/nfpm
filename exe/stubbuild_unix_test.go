//go:build unix

package exe

import (
	"os"
	"os/exec"
	"path/filepath"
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
		entries, err := os.ReadDir(filepath.Dir(cachePath))
		if err != nil {
			t.Fatalf("reading stub cache: %v", err)
		}
		found := false
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "exestub-") && strings.HasSuffix(entry.Name(), ".exe") {
				data, err := os.ReadFile(filepath.Join(filepath.Dir(cachePath), entry.Name()))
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
	cacheRoot := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestStubColdBuildUnderWriteOnlyUmask$")
	cmd.Env = envWithValues(map[string]string{
		"NFPM_STUB_COLD_HELPER": "1",
		"XDG_CACHE_HOME":        cacheRoot,
		"LOCALAPPDATA":          cacheRoot,
	})
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("cold stub build under write-only umask failed: %v\n%s", err, out)
	}
}
