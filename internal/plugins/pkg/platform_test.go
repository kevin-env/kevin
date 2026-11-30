package pkg_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/plugins/pkg"
)

func TestParsePlatform(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    pkg.Platform
		wantErr error
	}{
		{name: "linux on amd64", in: "linux/amd64", want: pkg.Platform{OS: "linux", Arch: "amd64"}},
		{name: "darwin on arm64", in: "darwin/arm64", want: pkg.Platform{OS: "darwin", Arch: "arm64"}},
		{name: "empty", in: "", wantErr: pkg.ErrPlatformInvalid},
		{name: "no architecture", in: "linux", wantErr: pkg.ErrPlatformInvalid},
		{name: "empty architecture", in: "linux/", wantErr: pkg.ErrPlatformInvalid},
		{name: "linux on arm64", in: "linux/arm64", want: pkg.Platform{OS: "linux", Arch: "arm64"}},
		{name: "darwin on amd64", in: "darwin/amd64", want: pkg.Platform{OS: "darwin", Arch: "amd64"}},
		{name: "unsupported os", in: "windows/amd64", wantErr: pkg.ErrPlatformInvalid},
		{name: "unsupported architecture", in: "linux/386", wantErr: pkg.ErrPlatformInvalid},
		{name: "unknown os", in: "macos/arm64", wantErr: pkg.ErrPlatformInvalid},
		{name: "variant", in: "linux/amd64/v2", wantErr: pkg.ErrPlatformInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := pkg.ParsePlatform(tt.in)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.in, got.String())
		})
	}
}

func TestPlatformJSON(t *testing.T) {
	t.Run("round-trips through a manifest", func(t *testing.T) {
		in := pkg.Manifest{Name: "acme", Platform: pkg.Platform{OS: "linux", Arch: "arm64"}}
		data, err := json.Marshal(in)
		require.NoError(t, err)
		assert.Contains(t, string(data), `"platform":"linux/arm64"`)

		var out pkg.Manifest
		require.NoError(t, json.Unmarshal(data, &out))
		assert.Equal(t, in.Platform, out.Platform)
	})

	t.Run("omits an unset platform", func(t *testing.T) {
		data, err := json.Marshal(pkg.Manifest{Name: "acme"})
		require.NoError(t, err)
		assert.NotContains(t, string(data), "platform")
	})

	t.Run("rejects an unknown platform", func(t *testing.T) {
		var m pkg.Manifest
		err := json.Unmarshal([]byte(`{"platform":"linux/z80"}`), &m)
		require.ErrorIs(t, err, pkg.ErrPlatformInvalid)

		_, err = json.Marshal(pkg.Manifest{Platform: pkg.Platform{OS: "linux", Arch: "z80"}})
		require.ErrorIs(t, err, pkg.ErrPlatformInvalid)
	})
}
