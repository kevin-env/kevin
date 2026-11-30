package pkg

import (
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
)

// Platform is the operating system and architecture a package's entrypoint
// is built for, in Go's GOOS and GOARCH terms. The zero Platform means the
// package declares none.
type Platform struct {
	// OS is the GOOS value, e.g. "linux".
	OS string
	// Arch is the GOARCH value, e.g. "arm64".
	Arch string
}

// supportedPlatforms are the platforms kevin itself is released for, so the
// only ones a plugin package can be built for.
var supportedPlatforms = map[string]bool{
	"linux/amd64":  true,
	"linux/arm64":  true,
	"darwin/amd64": true,
	"darwin/arm64": true,
}

// HostPlatform is the platform of the running binary.
func HostPlatform() Platform {
	return Platform{OS: runtime.GOOS, Arch: runtime.GOARCH}
}

// ParsePlatform parses s as "<os>/<arch>" and rejects a platform kevin is
// not released for.
func ParsePlatform(s string) (Platform, error) {
	goos, goarch, ok := strings.Cut(s, "/")
	if !ok || !supportedPlatforms[s] {
		return Platform{}, fmt.Errorf("pkg: %q: %w", s, ErrPlatformInvalid)
	}
	return Platform{OS: goos, Arch: goarch}, nil
}

// IsZero reports whether p declares no platform.
func (p Platform) IsZero() bool { return p == Platform{} }

// String returns p as "<os>/<arch>", or "" for the zero Platform.
func (p Platform) String() string {
	if p.IsZero() {
		return ""
	}
	return p.OS + "/" + p.Arch
}

// MarshalJSON encodes p as the JSON string "<os>/<arch>".
func (p Platform) MarshalJSON() ([]byte, error) {
	if _, err := ParsePlatform(p.String()); err != nil {
		return nil, err
	}
	return json.Marshal(p.String()) //nolint:wrapcheck // marshaling a plain string cannot fail
}

// UnmarshalJSON decodes the JSON string "<os>/<arch>", rejecting a platform
// kevin is not released for.
func (p *Platform) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return fmt.Errorf("pkg: platform: %w", err)
	}
	parsed, err := ParsePlatform(s)
	if err != nil {
		return err
	}
	*p = parsed
	return nil
}
