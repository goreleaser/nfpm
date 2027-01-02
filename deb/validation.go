package deb

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"

	"github.com/goreleaser/nfpm/v2"
)

// packageVersion is the version as written to the control file and used in the
// conventional file name.
func packageVersion(info *nfpm.Info) string {
	version := info.Version
	if info.Prerelease != "" {
		version += "~" + info.Prerelease
	}
	if info.VersionMetadata != "" {
		version += "+" + info.VersionMetadata
	}
	if info.Release != "" {
		version += "-" + info.Release
	}
	if info.Epoch != "" {
		version = info.Epoch + ":" + version
	}
	return version
}

func isAlnum(r rune) bool {
	return (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

// validateVersion checks the version against the syntax dpkg accepts (Debian
// Policy 5.6.12). Without it nfpm happily writes a control file that dpkg
// refuses to read at all.
func validateVersion(version string) error {
	if version == "" {
		return fmt.Errorf("version must not be empty")
	}
	if strings.IndexFunc(version, unicode.IsSpace) >= 0 {
		return fmt.Errorf("version %q must not contain spaces", version)
	}

	rest := version
	hasEpoch := false
	if i := strings.Index(rest, ":"); i >= 0 {
		epoch := rest[:i]
		if epoch == "" || strings.IndexFunc(epoch, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
			return fmt.Errorf("version %q has an invalid epoch %q", version, epoch)
		}
		// dpkg parses the epoch with a signed 32-bit bound and rejects anything
		// above it with "epoch in version is too big".
		value, err := strconv.ParseUint(epoch, 10, 32)
		if err != nil || value > math.MaxInt32 {
			return fmt.Errorf("version %q has an epoch %q that is too big", version, epoch)
		}
		hasEpoch = true
		rest = rest[i+1:]
	}

	upstream := rest
	if i := strings.LastIndex(rest, "-"); i >= 0 {
		revision := rest[i+1:]
		if revision == "" {
			return fmt.Errorf("version %q has an empty revision", version)
		}
		if strings.IndexFunc(revision, func(r rune) bool {
			return !isAlnum(r) && r != '.' && r != '+' && r != '~'
		}) >= 0 {
			return fmt.Errorf("version %q has an invalid revision %q", version, revision)
		}
		upstream = rest[:i]
	}

	if upstream == "" {
		return fmt.Errorf("version %q has an empty upstream version", version)
	}
	if upstream[0] < '0' || upstream[0] > '9' {
		return fmt.Errorf("version %q must start with a digit", version)
	}
	// colons are only allowed in the upstream version when an epoch is present,
	// since dpkg then splits on the first one.
	upstreamChars := ".+-~"
	if hasEpoch {
		upstreamChars += ":"
	}
	if strings.IndexFunc(upstream, func(r rune) bool {
		return !isAlnum(r) && !strings.ContainsRune(upstreamChars, r)
	}) >= 0 {
		return fmt.Errorf("version %q contains characters dpkg does not allow", version)
	}
	return nil
}
