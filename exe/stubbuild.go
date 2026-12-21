package exe

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/goreleaser/nfpm/v2/internal/exeformat"
)

//go:embed stub/*.go
var stubSources embed.FS

const stubBuildVersion = "2"

const stubGoMod = `module github.com/goreleaser/nfpm/v2

go 1.21
`

// nolint: gochecknoglobals
var (
	stubBuildMu    sync.Mutex
	stubBuildCache = map[string][]byte{}
)

// buildStub compiles the Windows installer stub from the embedded source with
// the local Go toolchain and caches the result by source hash. This keeps the
// repository source-only while clean checkouts and `go install` builds work
// without a separate generation step.
func buildStub(arch string) ([]byte, error) {
	switch arch {
	case "amd64", "arm64":
	default:
		return nil, fmt.Errorf("no installer stub for architecture %q", arch)
	}
	stubBuildMu.Lock()
	defer stubBuildMu.Unlock()
	if stub, ok := stubBuildCache[arch]; ok {
		return stub, nil
	}
	files, sum, err := stubSourceFiles(arch)
	if err != nil {
		return nil, err
	}
	cachePath, hasCache := stubCachePath(sum)
	if hasCache {
		if cached, err := os.ReadFile(cachePath); err == nil && hasPEHeader(cached) {
			stubBuildCache[arch] = cached
			return cached, nil
		}
	}
	stub, err := compileStub(arch, files)
	if err != nil {
		return nil, err
	}
	if hasCache {
		writeStubCache(cachePath, stub)
	}
	stubBuildCache[arch] = stub
	return stub, nil
}

func stubSourceFiles(arch string) (map[string][]byte, string, error) {
	names, err := fs.Glob(stubSources, "stub/*.go")
	if err != nil {
		return nil, "", err
	}
	sort.Strings(names)
	files := make(map[string][]byte, len(names)+2)
	h := sha256.New()
	fmt.Fprintf(h, "stub-build=%s arch=%s\n", stubBuildVersion, arch)
	add := func(name string, data []byte) {
		files[name] = data
		fmt.Fprintf(h, "%s %d\n", name, len(data))
		_, _ = h.Write(data)
	}
	for _, name := range names {
		data, err := stubSources.ReadFile(name)
		if err != nil {
			return nil, "", err
		}
		add(name, data)
	}
	add("internal/exeformat/exeformat.go", exeformat.Source())
	add("go.mod", []byte(stubGoMod))
	return files, hex.EncodeToString(h.Sum(nil)), nil
}

func hasPEHeader(data []byte) bool {
	return len(data) >= 2 && data[0] == 'M' && data[1] == 'Z'
}

func stubCachePath(sum string) (string, bool) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", false
	}
	return filepath.Join(dir, "nfpm", "exestub", "exestub-"+sum+".exe"), true
}

func writeStubCache(path string, data []byte) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".exestub-*")
	if err != nil {
		return
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
	}
}

func compileStub(arch string, files map[string][]byte) ([]byte, error) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		return nil, errors.New("building the Windows installer stub requires the Go toolchain in PATH")
	}
	workDir, err := os.MkdirTemp("", "nfpm-exestub-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(workDir)
	for name, data := range files {
		target := filepath.Join(workDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(target, data, 0o600); err != nil {
			return nil, err
		}
	}
	out := filepath.Join(workDir, "exestub.exe")
	cmd := exec.Command(
		goBin, "build", "-trimpath", "-buildvcs=false",
		"-ldflags", "-s -w -H=windowsgui",
		"-o", out, "./stub",
	)
	cmd.Dir = workDir
	cmd.Env = stubBuildEnv(arch)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("building Windows installer stub: %w: %s", err, strings.TrimSpace(string(output)))
	}
	stub, err := os.ReadFile(out)
	if err != nil {
		return nil, err
	}
	if !hasPEHeader(stub) {
		return nil, errors.New("compiled installer stub is not a PE executable")
	}
	return stub, nil
}

func stubBuildEnv(arch string) []string {
	overrides := map[string]string{
		"GOOS":        "windows",
		"GOARCH":      arch,
		"GOAMD64":     "v1",
		"GOARM64":     "v8.0",
		"CGO_ENABLED": "0",
		"GOFLAGS":     "",
		"GOWORK":      "off",
		"GOTOOLCHAIN": "local",
		"GOPROXY":     "off",
		"GO111MODULE": "on",
	}
	env := make([]string, 0, len(os.Environ())+len(overrides))
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if _, ok := overrides[key]; ok {
			continue
		}
		env = append(env, entry)
	}
	keys := make([]string, 0, len(overrides))
	for key := range overrides {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		env = append(env, key+"="+overrides[key])
	}
	return env
}
