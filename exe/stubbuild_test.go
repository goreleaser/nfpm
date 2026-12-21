package exe

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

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
