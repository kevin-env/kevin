package ocisrc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"cuelabs.dev/go/oci/ociregistry"
	"cuelabs.dev/go/oci/ociregistry/ociref"
	digest "github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/kevin-env/kevin/internal/plugins/pkg"
)

// ManifestResult is the image index [CreateManifest] published.
type ManifestResult struct {
	// Digest is the index's digest ("sha256:<hex>").
	Digest string
}

// CreateManifest publishes an OCI image index at ref over already-pushed
// package manifests named by sources. ref must name a tag; sources may name
// tags or digests, in the same registry and repository as ref. Each source
// must be a package manifest, not an index, with a distinct supported
// platform in its OCI config (as written by PushPackage).
//
// Source tags are resolved once to digests. All sources are checked before
// the only write, the destination index. This operation creates no local
// state, downloads no package layers, and leaves signature tags untouched.
func CreateManifest(ctx context.Context, ref string, sources []string) (ManifestResult, error) {
	r, err := taggedReference(ref)
	if err != nil {
		return ManifestResult{}, err
	}
	refs, err := manifestReferences(r, sources)
	if err != nil {
		return ManifestResult{}, err
	}
	reg, err := newRegistry(r.Host, ErrPush)
	if err != nil {
		return ManifestResult{}, err
	}
	return createManifest(ctx, reg, r, refs)
}

// manifestReferences checks references before any registry access. Keeping
// children in the destination repository preserves both blob reachability
// and the tar-digest signature tags without copying artifacts.
func manifestReferences(dest ociref.Reference, sources []string) ([]ociref.Reference, error) {
	if len(sources) == 0 {
		return nil, fmt.Errorf("ocisrc: no sources: %w", ErrManifestSources)
	}
	refs := make([]ociref.Reference, 0, len(sources))
	for _, source := range sources {
		r, err := ociref.Parse(source)
		if err != nil {
			return nil, fmt.Errorf("ocisrc: source %q: %w: %w", source, ErrBadReference, err)
		}
		if r.Tag == "" && r.Digest == "" {
			return nil, fmt.Errorf("ocisrc: source %q: %w: needs a tag or digest", source, ErrBadReference)
		}
		if r.Host != dest.Host || r.Repository != dest.Repository {
			return nil, fmt.Errorf("ocisrc: source %q must be in %s/%s: %w", source, dest.Host, dest.Repository, ErrManifestSources)
		}
		refs = append(refs, r)
	}
	return refs, nil
}

// createManifest resolves and validates every child before writing the index.
func createManifest(ctx context.Context, reg ociregistry.Interface, dest ociref.Reference, sources []ociref.Reference) (ManifestResult, error) {
	manifests := make([]ocispec.Descriptor, 0, len(sources))
	seen := make(map[pkg.Platform]string, len(sources))
	for _, source := range sources {
		desc, err := manifestDescriptor(ctx, reg, source)
		if err != nil {
			return ManifestResult{}, fmt.Errorf("ocisrc: source %s: %w", source, err)
		}
		platform := pkg.Platform{OS: desc.Platform.OS, Arch: desc.Platform.Architecture}
		if other, ok := seen[platform]; ok {
			return ManifestResult{}, fmt.Errorf("ocisrc: %s and %s both declare %s: %w", other, source, platform, ErrManifestSources)
		}
		seen[platform] = source.String()
		manifests = append(manifests, desc)
	}
	idx := ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageIndex,
		Manifests: manifests,
	}
	data, err := json.Marshal(idx)
	if err != nil {
		return ManifestResult{}, fmt.Errorf("ocisrc: encode index: %w", err)
	}
	desc, err := reg.PushManifest(ctx, dest.Repository, dest.Tag, data, ocispec.MediaTypeImageIndex)
	if err != nil {
		return ManifestResult{}, fmt.Errorf("ocisrc: push index: %w: %w", ErrPush, err)
	}
	return ManifestResult{Digest: desc.Digest.String()}, nil
}

// manifestDescriptor reads a single package manifest by immutable digest.
// Unlike fetchManifest it never follows an index or selects a host platform.
func manifestDescriptor(ctx context.Context, reg ociregistry.Interface, r ociref.Reference) (ocispec.Descriptor, error) {
	var desc ocispec.Descriptor
	var err error
	if r.Digest != "" {
		desc, err = reg.ResolveManifest(ctx, r.Repository, r.Digest)
	} else {
		desc, err = reg.ResolveTag(ctx, r.Repository, r.Tag)
	}
	if err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("ocisrc: resolve: %w: %w", ErrFetch, err)
	}
	br, err := reg.GetManifest(ctx, r.Repository, desc.Digest)
	if err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("ocisrc: fetch manifest: %w: %w", ErrFetch, err)
	}
	defer br.Close() //nolint:errcheck // read-only
	data, err := io.ReadAll(br)
	if err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("ocisrc: read manifest: %w: %w", ErrFetch, err)
	}
	var m ocispec.Manifest
	if err = json.Unmarshal(data, &m); err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("ocisrc: decode manifest: %w: %w", ErrMediaType, err)
	}
	if m.SchemaVersion != 2 || m.MediaType != ocispec.MediaTypeImageManifest || m.ArtifactType != MediaType || len(m.Layers) != 1 {
		return ocispec.Descriptor{}, fmt.Errorf("ocisrc: source must be a single package manifest, not an index: %w", ErrMediaType)
	}
	layer, err := packageLayer(m)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	if layer.Digest.Algorithm() != digest.SHA256 {
		return ocispec.Descriptor{}, fmt.Errorf("ocisrc: %s: %w: package layers require sha256", layer.Digest, ErrMediaType)
	}
	platform, err := configPlatform(ctx, reg, r.Repository, m.Config)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	return ocispec.Descriptor{
		MediaType:    m.MediaType,
		ArtifactType: m.ArtifactType,
		Digest:       desc.Digest,
		Size:         int64(len(data)),
		Platform:     &ocispec.Platform{OS: platform.OS, Architecture: platform.Arch},
	}, nil
}

// configPlatform reads the platform from a package manifest's OCI config.
func configPlatform(ctx context.Context, reg ociregistry.Interface, repo string, desc ocispec.Descriptor) (pkg.Platform, error) {
	if desc.MediaType != ocispec.MediaTypeImageConfig {
		return pkg.Platform{}, fmt.Errorf("ocisrc: source has no platform config; pack with --platform and push it again: %w", ErrManifestSources)
	}
	br, err := reg.GetBlob(ctx, repo, desc.Digest)
	if err != nil {
		return pkg.Platform{}, fmt.Errorf("ocisrc: fetch platform config: %w: %w", ErrFetch, err)
	}
	defer br.Close() //nolint:errcheck // read-only
	var config ocispec.Image
	if err = json.NewDecoder(br).Decode(&config); err != nil {
		return pkg.Platform{}, fmt.Errorf("ocisrc: decode platform config: %w: %w", ErrManifestSources, err)
	}
	platform, err := pkg.ParsePlatform(config.OS + "/" + config.Architecture)
	if err != nil {
		return pkg.Platform{}, fmt.Errorf("ocisrc: platform config: %w", err)
	}
	return platform, nil
}
