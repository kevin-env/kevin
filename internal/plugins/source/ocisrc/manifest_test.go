package ocisrc

import (
	"bytes"
	"context"
	_ "crypto/sha512"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"cuelabs.dev/go/oci/ociregistry"
	"cuelabs.dev/go/oci/ociregistry/ocimem"
	"cuelabs.dev/go/oci/ociregistry/ociref"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/plugins/pkg"
)

func TestCreateManifest(t *testing.T) {
	t.Run("composes independent tags and digest references without downloading packages", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		reg := &recordingRegistry{Interface: ocimem.New()}
		hostTar := platformPackage(t, pkg.HostPlatform(), "host sig")
		otherTar := platformPackage(t, otherPlatform(), "other sig")
		host := ociref.Reference{Repository: testRepo, Tag: "host"}
		other := ociref.Reference{Repository: testRepo, Tag: "other"}
		hostPush, err := pushPackage(t.Context(), reg, host, hostTar)
		require.NoError(t, err)
		otherPush, err := pushPackage(t.Context(), reg, other, otherTar)
		require.NoError(t, err)
		other.Digest, other.Tag = digest.Digest(otherPush.Digest), ""
		reg.writes = nil
		dest := ociref.Reference{Repository: testRepo, Tag: "v1"}

		got, err := createManifest(t.Context(), reg, dest, []ociref.Reference{other, host})
		require.NoError(t, err)
		assert.Equal(t, []string{ocispec.MediaTypeImageIndex + " v1"}, reg.writes)
		assert.Equal(t, []string{"host"}, reg.resolves, "source tags are resolved only once")
		require.Len(t, reg.blobGets, 2, "only the two config blobs are downloaded")

		br, err := reg.GetManifest(t.Context(), testRepo, digest.Digest(got.Digest))
		require.NoError(t, err)
		var idx ocispec.Index
		require.NoError(t, json.NewDecoder(br).Decode(&idx))
		require.NoError(t, br.Close())
		assert.Equal(t, ocispec.MediaTypeImageIndex, idx.MediaType)
		require.Len(t, idx.Manifests, 2)
		for i, want := range []struct {
			dig      string
			platform pkg.Platform
		}{{otherPush.Digest, otherPlatform()}, {hostPush.Digest, pkg.HostPlatform()}} {
			desc := idx.Manifests[i]
			assert.Equal(t, want.dig, desc.Digest.String())
			assert.Equal(t, MediaType, desc.ArtifactType)
			assert.Equal(t, ocispec.MediaTypeImageManifest, desc.MediaType)
			assert.Equal(t, &ocispec.Platform{OS: want.platform.OS, Architecture: want.platform.Arch}, desc.Platform)
			manifest, getErr := reg.GetManifest(t.Context(), testRepo, desc.Digest)
			require.NoError(t, getErr)
			data, readErr := io.ReadAll(manifest)
			require.NoError(t, readErr)
			require.NoError(t, manifest.Close())
			assert.Equal(t, int64(len(data)), desc.Size)
		}

		entry, err := fetch(t.Context(), reg, dest)
		require.NoError(t, err)
		data, err := os.ReadFile(hostTar)
		require.NoError(t, err)
		assert.Equal(t, digest.FromBytes(data).String(), entry.Digest)
		sig, err := fetchSignature(t.Context(), reg, dest, digest.Digest(entry.Digest), SignatureMediaType)
		require.NoError(t, err)
		assert.Equal(t, "host sig", string(sig))
		data, err = os.ReadFile(otherTar)
		require.NoError(t, err)
		sig, err = fetchSignature(t.Context(), reg, dest, digest.FromBytes(data), SignatureMediaType)
		require.NoError(t, err)
		assert.Equal(t, "other sig", string(sig))
	})

	t.Run("pins a source even when its tag moves during composition", func(t *testing.T) {
		mem := ocimem.New()
		child := pushPlatform(t, mem, "child", pkg.HostPlatform())
		before, err := mem.ResolveTag(t.Context(), testRepo, "child")
		require.NoError(t, err)
		replacement := pushPlatform(t, mem, "replacement", otherPlatform())
		replaceDesc, err := mem.ResolveTag(t.Context(), testRepo, replacement.Tag)
		require.NoError(t, err)
		br, err := mem.GetManifest(t.Context(), testRepo, replaceDesc.Digest)
		require.NoError(t, err)
		data, err := io.ReadAll(br)
		require.NoError(t, err)
		require.NoError(t, br.Close())

		reg := movingTagRegistry{Interface: mem, replacement: data}
		got, err := createManifest(t.Context(), reg, ociref.Reference{Repository: testRepo, Tag: "v1"}, []ociref.Reference{child})
		require.NoError(t, err)
		br, err = mem.GetManifest(t.Context(), testRepo, digest.Digest(got.Digest))
		require.NoError(t, err)
		var idx ocispec.Index
		require.NoError(t, json.NewDecoder(br).Decode(&idx))
		require.NoError(t, br.Close())
		require.Len(t, idx.Manifests, 1)
		assert.Equal(t, before.Digest, idx.Manifests[0].Digest)
		assert.Equal(t, pkg.HostPlatform().OS, idx.Manifests[0].Platform.OS)
		after, err := mem.ResolveTag(t.Context(), testRepo, "child")
		require.NoError(t, err)
		assert.NotEqual(t, before.Digest, after.Digest)
	})

	t.Run("validates all children before writing the destination", func(t *testing.T) {
		tests := []struct {
			name    string
			setup   func(t *testing.T, reg *recordingRegistry) ociref.Reference
			wantErr error
		}{
			{name: "duplicate platform", setup: func(t *testing.T, reg *recordingRegistry) ociref.Reference {
				t.Helper()
				return pushPlatform(t, reg, "bad", pkg.HostPlatform())
			}, wantErr: ErrManifestSources},
			{name: "untyped package", setup: func(t *testing.T, reg *recordingRegistry) ociref.Reference {
				t.Helper()
				return pushPlatform(t, reg, "bad", pkg.Platform{})
			}, wantErr: ErrManifestSources},
			{name: "index child", setup: func(t *testing.T, reg *recordingRegistry) ociref.Reference {
				t.Helper()
				child := pushPlatform(t, reg, "platform", otherPlatform())
				ref := ociref.Reference{Repository: testRepo, Tag: "bad"}
				_, err := createManifest(t.Context(), reg, ref, []ociref.Reference{child})
				require.NoError(t, err)
				return ref
			}, wantErr: ErrMediaType},
			{name: "missing child", setup: func(t *testing.T, _ *recordingRegistry) ociref.Reference {
				t.Helper()
				return ociref.Reference{Repository: testRepo, Tag: "absent"}
			}, wantErr: ErrFetch},
			{name: "unsupported platform config", setup: func(t *testing.T, reg *recordingRegistry) ociref.Reference {
				t.Helper()
				return pushConfigPackage(t, reg, []byte(`{"os":"windows","architecture":"amd64"}`))
			}, wantErr: pkg.ErrPlatformInvalid},
			{name: "malformed platform config", setup: func(t *testing.T, reg *recordingRegistry) ociref.Reference {
				t.Helper()
				return pushConfigPackage(t, reg, []byte(`{invalid`))
			}, wantErr: ErrManifestSources},
			{name: "signature child", setup: func(t *testing.T, reg *recordingRegistry) ociref.Reference {
				t.Helper()
				layer := manifestLayer(t, reg, []byte("sig"))
				_, err := pushArtifactManifest(t.Context(), reg, testRepo, "bad", layer, ocispec.DescriptorEmptyJSON, SignatureMediaType)
				require.NoError(t, err)
				return ociref.Reference{Repository: testRepo, Tag: "bad"}
			}, wantErr: ErrMediaType},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				reg := &recordingRegistry{Interface: ocimem.New()}
				good := pushPlatform(t, reg, "good", pkg.HostPlatform())
				bad := tt.setup(t, reg)
				dest := ociref.Reference{Repository: testRepo, Tag: "v1"}
				before, err := createManifest(t.Context(), reg, dest, []ociref.Reference{good})
				require.NoError(t, err)
				reg.writes = nil

				_, err = createManifest(t.Context(), reg, dest, []ociref.Reference{good, bad})
				require.ErrorIs(t, err, tt.wantErr)
				assert.Empty(t, reg.writes)
				after, err := reg.ResolveTag(t.Context(), testRepo, "v1")
				require.NoError(t, err)
				assert.Equal(t, before.Digest, after.Digest.String())
			})
		}
	})

	t.Run("rejects a source with a layer digest Fetch cannot use", func(t *testing.T) {
		mem := ocimem.New()
		child := pushPlatform(t, mem, "child", pkg.HostPlatform())
		dest := ociref.Reference{Repository: testRepo, Tag: "v1"}
		before, err := createManifest(t.Context(), mem, dest, []ociref.Reference{child})
		require.NoError(t, err)
		childDesc, err := mem.ResolveTag(t.Context(), testRepo, child.Tag)
		require.NoError(t, err)
		reg := &recordingRegistry{Interface: unsupportedLayerRegistry{Interface: mem, source: childDesc.Digest}}
		_, err = createManifest(t.Context(), reg, dest, []ociref.Reference{child})
		require.ErrorIs(t, err, ErrMediaType)
		assert.Empty(t, reg.writes)
		after, err := mem.ResolveTag(t.Context(), testRepo, "v1")
		require.NoError(t, err)
		assert.Equal(t, before.Digest, after.Digest.String())
	})

	t.Run("failed index write leaves the old tag", func(t *testing.T) {
		reg := ocimem.New()
		child := pushPlatform(t, reg, "host", pkg.HostPlatform())
		dest := ociref.Reference{Repository: testRepo, Tag: "v1"}
		before, err := createManifest(t.Context(), reg, dest, []ociref.Reference{child})
		require.NoError(t, err)
		got, err := createManifest(t.Context(), refusingIndexRegistry{reg}, dest, []ociref.Reference{child})
		require.ErrorIs(t, err, ErrPush)
		assert.Empty(t, got.Digest)
		after, err := reg.ResolveTag(t.Context(), testRepo, "v1")
		require.NoError(t, err)
		assert.Equal(t, before.Digest, after.Digest.String())
	})

	t.Run("validates references before registry access", func(t *testing.T) {
		tests := []struct {
			name    string
			ref     string
			sources []string
			wantErr error
		}{
			{name: "untagged destination", ref: "registry.example.com/acme/plugin", wantErr: ErrBadReference},
			{name: "digest destination", ref: "registry.example.com/acme/plugin@" + digest.FromString("index").String(), wantErr: ErrBadReference},
			{name: "no sources", ref: "registry.example.com/acme/plugin:v1", wantErr: ErrManifestSources},
			{name: "different repository", ref: "registry.example.com/acme/plugin:v1", sources: []string{"registry.example.com/other/plugin:one"}, wantErr: ErrManifestSources},
			{name: "different host", ref: "registry.example.com/acme/plugin:v1", sources: []string{"other.example.com/acme/plugin:one"}, wantErr: ErrManifestSources},
			{name: "invalid source", ref: "registry.example.com/acme/plugin:v1", sources: []string{"bad ref!!"}, wantErr: ErrBadReference},
			{name: "untagged source", ref: "registry.example.com/acme/plugin:v1", sources: []string{"registry.example.com/acme/plugin"}, wantErr: ErrBadReference},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				_, err := CreateManifest(t.Context(), tt.ref, tt.sources)
				require.ErrorIs(t, err, tt.wantErr)
			})
		}
	})
}

func pushPlatform(t *testing.T, reg ociregistry.Interface, tag string, platform pkg.Platform) ociref.Reference {
	t.Helper()
	ref := ociref.Reference{Repository: testRepo, Tag: tag}
	_, err := pushPackage(t.Context(), reg, ref, platformPackage(t, platform, ""))
	require.NoError(t, err)
	return ref
}

func pushConfigPackage(t *testing.T, reg ociregistry.Interface, data []byte) ociref.Reference {
	t.Helper()
	config := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageConfig, Digest: digest.FromBytes(data), Size: int64(len(data))}
	_, err := reg.PushBlob(t.Context(), testRepo, config, bytes.NewReader(data))
	require.NoError(t, err)
	layer := manifestLayer(t, reg, []byte("package"))
	_, err = pushArtifactManifest(t.Context(), reg, testRepo, "bad", layer, config, MediaType)
	require.NoError(t, err)
	return ociref.Reference{Repository: testRepo, Tag: "bad"}
}

func manifestLayer(t *testing.T, reg ociregistry.Interface, data []byte) ocispec.Descriptor {
	t.Helper()
	desc := ocispec.Descriptor{MediaType: MediaType, Digest: digest.FromBytes(data), Size: int64(len(data))}
	_, err := reg.PushBlob(t.Context(), testRepo, desc, bytes.NewReader(data))
	require.NoError(t, err)
	return desc
}

// platformPackage packs a package in its own directory. A non-empty sig
// becomes the tar's minisign sibling.
func platformPackage(t *testing.T, platform pkg.Platform, sig string) string {
	t.Helper()
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "acme"), []byte("acme for "+platform.String()), 0o755))
	out := filepath.Join(t.TempDir(), "acme.tar.gz")
	_, err := pkg.Pack(src, out, pkg.Manifest{Name: "acme", Version: "1.0.0", Entrypoint: "acme", Platform: platform})
	require.NoError(t, err)
	if sig != "" {
		require.NoError(t, os.WriteFile(out+".minisig", []byte(sig), 0o600))
	}
	return out
}

func otherPlatform() pkg.Platform {
	if pkg.HostPlatform() == (pkg.Platform{OS: "linux", Arch: "amd64"}) {
		return pkg.Platform{OS: "darwin", Arch: "arm64"}
	}
	return pkg.Platform{OS: "linux", Arch: "amd64"}
}

type recordingRegistry struct {
	ociregistry.Interface

	writes   []string
	resolves []string
	blobGets []digest.Digest
}

func (r *recordingRegistry) PushBlob(ctx context.Context, repo string, desc ociregistry.Descriptor, rd io.Reader) (ociregistry.Descriptor, error) {
	r.writes = append(r.writes, "blob")
	return r.Interface.PushBlob(ctx, repo, desc, rd)
}

func (r *recordingRegistry) PushBlobChunked(ctx context.Context, repo string, chunkSize int) (ociregistry.BlobWriter, error) { //nolint:ireturn // implementing ociregistry.Interface's fixed method signature
	r.writes = append(r.writes, "blob")
	return r.Interface.PushBlobChunked(ctx, repo, chunkSize)
}

func (r *recordingRegistry) PushManifest(ctx context.Context, repo, tag string, contents []byte, mediaType string) (ociregistry.Descriptor, error) {
	r.writes = append(r.writes, mediaType+" "+tag)
	return r.Interface.PushManifest(ctx, repo, tag, contents, mediaType)
}

func (r *recordingRegistry) ResolveTag(ctx context.Context, repo, tag string) (ociregistry.Descriptor, error) {
	r.resolves = append(r.resolves, tag)
	return r.Interface.ResolveTag(ctx, repo, tag)
}

func (r *recordingRegistry) GetBlob(ctx context.Context, repo string, dig digest.Digest) (ociregistry.BlobReader, error) { //nolint:ireturn // implementing ociregistry.Interface's fixed method signature
	r.blobGets = append(r.blobGets, dig)
	return r.Interface.GetBlob(ctx, repo, dig)
}

type refusingIndexRegistry struct{ ociregistry.Interface }

func (r refusingIndexRegistry) PushManifest(ctx context.Context, repo, tag string, contents []byte, mediaType string) (ociregistry.Descriptor, error) {
	if mediaType == ocispec.MediaTypeImageIndex {
		return ociregistry.Descriptor{}, errors.New("push refused")
	}
	return r.Interface.PushManifest(ctx, repo, tag, contents, mediaType)
}

// movingTagRegistry changes a source tag immediately after resolving it.
type movingTagRegistry struct {
	ociregistry.Interface

	replacement []byte
}

func (r movingTagRegistry) ResolveTag(ctx context.Context, repo, tag string) (ociregistry.Descriptor, error) {
	desc, err := r.Interface.ResolveTag(ctx, repo, tag)
	if err != nil {
		return ociregistry.Descriptor{}, err
	}
	if _, err = r.PushManifest(ctx, repo, tag, r.replacement, ocispec.MediaTypeImageManifest); err != nil {
		return ociregistry.Descriptor{}, err
	}
	return desc, nil
}

// unsupportedLayerRegistry injects a sha512 layer at the manifest read seam:
// ocimem only accepts sha256 blobs, unlike a general OCI registry.
type unsupportedLayerRegistry struct {
	ociregistry.Interface

	source digest.Digest
}

func (r unsupportedLayerRegistry) GetManifest(ctx context.Context, repo string, dig digest.Digest) (ociregistry.BlobReader, error) { //nolint:ireturn // implementing ociregistry.Interface's fixed method signature
	br, err := r.Interface.GetManifest(ctx, repo, dig)
	if err != nil || dig != r.source {
		return br, err
	}
	var m ocispec.Manifest
	if err = json.NewDecoder(br).Decode(&m); err != nil {
		br.Close() //nolint:errcheck // report decode error
		return nil, err
	}
	m.Layers[0].Digest = digest.SHA512.FromString("package")
	data, err := json.Marshal(m)
	if err != nil {
		br.Close() //nolint:errcheck // report marshal error
		return nil, err
	}
	return tamperedBlobReader{BlobReader: br, content: bytes.NewReader(data)}, nil
}
