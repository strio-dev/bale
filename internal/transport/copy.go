package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	digest "github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/strio-dev/bale/internal/bundle"
	"github.com/strio-dev/bale/internal/upload"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry"
)

// copyGraph walks children even when a destination already has its parent.
// Registry existence alone is not evidence of a complete graph.
func copyGraph(ctx context.Context, src content.Fetcher, dst content.Storage, root v1.Descriptor, stats *Stats, mountSource map[digest.Digest]string) error {
	blobs, registryDestination := registryBlobs(dst)
	sizes := map[digest.Digest]int64{}
	seen := map[string]bool{}
	var walk func(v1.Descriptor, bool) error
	walk = func(d v1.Descriptor, isEnvelope bool) error {
		if err := recordGraphSize(sizes, d); err != nil {
			return err
		}
		key := visitKey(d, isEnvelope)
		if seen[key] {
			return nil
		}
		seen[key] = true
		var raw []byte
		if isEnvelope {
			var err error
			raw, err = fetchEnvelopeBytes(ctx, src, d)
			if err != nil {
				return err
			}
			e, err := bundle.ParseEnvelope(d, raw)
			if err != nil {
				return fmt.Errorf("%w: %w", ErrIntegrity, err)
			}
			for i, child := range e.Children {
				if err := walk(child, bundle.IsEnvelopeChild(d, i, child)); err != nil {
					return err
				}
				// Some registries validate layers through their blob service,
				// independently of an existing manifest registration. Preserve both
				// views before publishing (or reusing) the containing manifest.
				if (d.MediaType == v1.MediaTypeImageManifest || d.MediaType == bundle.DockerManifest) && i > 0 && bundle.IsEnvelope(child.MediaType) {
					if registryDestination {
						if err := registerEnvelopeLayerBlob(ctx, src, dst, child, stats); err != nil {
							return err
						}
					}
				}
			}
		}
		destination := dst
		var exists bool
		var err error
		if registryDestination && !isEnvelope {
			destination = blobs
			exists, err = remoteBlobExists(ctx, dst, d)
		} else {
			exists, err = destination.Exists(ctx, d)
		}
		if err != nil {
			return err
		}
		if exists {
			stats.ObjectsSkipped++
			return nil
		}
		if isEnvelope {
			if err := destination.Push(ctx, d, bytes.NewReader(raw)); err != nil && !errors.Is(err, errdef.ErrAlreadyExists) {
				return err
			}
			stats.ManifestBytesUploaded += int64(len(raw))
			return nil
		}
		fetch := func(fetchCtx context.Context) (io.ReadCloser, error) {
			if d.Data != nil {
				return io.NopCloser(bytes.NewReader(d.Data)), nil
			}
			if blobs, ok := registryBlobs(src); ok {
				return blobs.Fetch(fetchCtx, d)
			}
			return src.Fetch(fetchCtx, d)
		}
		if mounter, destinationRef, ok := registryMount(dst); ok && mountSource != nil {
			if name := mountSource[d.Digest]; name != "" {
				ref, err := registry.ParseReference(name)
				if err != nil {
					return err
				}
				if ref.Registry == destinationRef.Registry && ref.Repository != destinationRef.Repository {
					var reader *upload.Reader
					err = mounter.Mount(ctx, d, ref.Repository, func() (io.ReadCloser, error) {
						var fetchErr error
						reader, fetchErr = upload.Open(ctx, d, fetch)
						if fetchErr != nil {
							return nil, fetchErr
						}
						// ORAS closes this callback reader before Mount returns. The
						// source must remain open for post-upload verification.
						return io.NopCloser(reader), nil
					})
					if reader != nil {
						if err := reader.Finish(ctx, err, false); err != nil {
							return err
						}
						stats.BlobBytesUploaded += d.Size
					} else {
						if err != nil {
							return err
						}
						if exists, err := remoteBlobExists(ctx, dst, d); err != nil {
							return err
						} else if !exists {
							return fmt.Errorf("mounted blob %s is unavailable", d.Digest)
						}
						stats.BlobsMounted++
					}
					return nil
				}
			}
		}
		reader, err := upload.Open(ctx, d, fetch)
		if err != nil {
			return err
		}
		pushErr := destination.Push(ctx, d, reader)
		alreadyExists := errors.Is(pushErr, errdef.ErrAlreadyExists)
		if err := reader.Finish(ctx, pushErr, alreadyExists); err != nil {
			return err
		}
		if alreadyExists {
			stats.ObjectsSkipped++
		} else {
			stats.BlobBytesUploaded += d.Size
		}
		return nil
	}
	if err := walk(root, true); err != nil {
		return fmt.Errorf("copy %s: %w", root.Digest, err)
	}
	return nil
}

func registerEnvelopeLayerBlob(ctx context.Context, src content.Fetcher, dst content.Storage, d v1.Descriptor, stats *Stats) error {
	exists, err := remoteBlobExists(ctx, dst, d)
	if err != nil {
		return err
	}
	if exists {
		stats.ObjectsSkipped++
		return nil
	}
	// Envelope content may exist only at the source manifest endpoint (or be
	// inline). Fetch and verify that exact content rather than treating its
	// additional destination blob registration as a source payload edge.
	raw, err := fetchEnvelopeBytes(ctx, src, d)
	if err != nil {
		return err
	}
	blobs, ok := registryBlobs(dst)
	if !ok {
		return fmt.Errorf("%w: destination cannot store layer blobs", ErrUnsupported)
	}
	if err := blobs.Push(ctx, d, bytes.NewReader(raw)); err != nil {
		if errors.Is(err, errdef.ErrAlreadyExists) {
			stats.ObjectsSkipped++
			return nil
		}
		return err
	}
	stats.BlobBytesUploaded += d.Size
	return nil
}

// verifyRemoteClosure verifies original envelope bytes and checks payload
// availability without downloading reused payloads. Full offline verification
// reads payload bytes in openLayout and Pull.
func verifyRemoteClosure(ctx context.Context, repo content.ReadOnlyStorage, root v1.Descriptor) error {
	sizes := map[digest.Digest]int64{}
	seen := map[string]bool{}
	var walk func(v1.Descriptor, bool) error
	walk = func(d v1.Descriptor, isEnvelope bool) error {
		if err := recordGraphSize(sizes, d); err != nil {
			return err
		}
		key := visitKey(d, isEnvelope)
		if seen[key] {
			return nil
		}
		seen[key] = true
		if !isEnvelope {
			exists, err := remoteBlobExists(ctx, repo, d)
			if err != nil {
				return err
			}
			if !exists {
				return fmt.Errorf("%w: missing destination payload %s", ErrNotFound, d.Digest)
			}
			return nil
		}
		raw, err := content.FetchAll(ctx, repo, d)
		if err != nil {
			return err
		}
		env, err := bundle.ParseEnvelope(d, raw)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrIntegrity, err)
		}
		for i, child := range env.Children {
			if err := walk(child, bundle.IsEnvelopeChild(d, i, child)); err != nil {
				return err
			}
			// Check the incoming layer role independently of envelope traversal:
			// the same digest may already have been visited as an index member.
			if (d.MediaType == v1.MediaTypeImageManifest || d.MediaType == bundle.DockerManifest) && i > 0 && bundle.IsEnvelope(child.MediaType) {
				exists, err := remoteBlobExists(ctx, repo, child)
				if err != nil {
					return err
				}
				if !exists {
					return fmt.Errorf("%w: missing destination envelope layer blob %s", ErrNotFound, child.Digest)
				}
			}
		}
		return nil
	}
	return walk(root, true)
}

// Blob existence is insufficient: ORAS Exists only resolves the digest and does
// not compare the expected size. HEAD validates reused bytes without fetching
// them. Payload media types remain opaque and are not part of blob identity.
func remoteBlobExists(ctx context.Context, repo any, expected v1.Descriptor) (bool, error) {
	blobs, ok := registryBlobs(repo)
	if !ok {
		return false, fmt.Errorf("%w: registry has no blob store", ErrUnsupported)
	}
	actual, err := blobs.Resolve(ctx, expected.Digest.String())
	if errors.Is(err, errdef.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if actual.Digest != expected.Digest || actual.Size != expected.Size {
		return false, fmt.Errorf("%w: blob descriptor digest/size mismatch for %s: expected size %d, registry reports %s size %d", ErrIntegrity, expected.Digest, expected.Size, actual.Digest, actual.Size)
	}
	return true, nil
}

func recordGraphSize(sizes map[digest.Digest]int64, d v1.Descriptor) error {
	if size, ok := sizes[d.Digest]; ok && size != d.Size {
		return fmt.Errorf("%w: conflicting size for %s", ErrIntegrity, d.Digest)
	}
	sizes[d.Digest] = d.Size
	return nil
}

func visitKey(d v1.Descriptor, isEnvelope bool) string {
	key := d.Digest.String()
	if isEnvelope {
		key += ":envelope:" + d.MediaType + ":" + d.ArtifactType
	}
	return key
}

// Inline envelope bytes carry the same graph semantics as fetched envelopes.
// Validate them before use without requiring a redundant source registry object.
func fetchEnvelopeBytes(ctx context.Context, src content.Fetcher, d v1.Descriptor) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d.Data != nil {
		return content.ReadAll(bytes.NewReader(d.Data), d)
	}
	raw, err := content.FetchAll(ctx, src, d)
	if blobs, ok := registryBlobs(src); ok && errors.Is(err, errdef.ErrNotFound) {
		return content.FetchAll(ctx, blobs, d)
	}
	return raw, err
}
