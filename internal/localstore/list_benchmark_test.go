package localstore

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"

	specs "github.com/opencontainers/image-spec/specs-go"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/strio-dev/bale/internal/bundle"
	"github.com/strio-dev/bale/internal/config"
	"github.com/strio-dev/bale/internal/dependency"
	"oras.land/oras-go/v2/content"
)

// BenchmarkListManyRoots includes the normal metadata and integrity checks on a
// disk-backed store, with four aliases per root and shared captured content.
func BenchmarkListManyRoots(b *testing.B) {
	for _, count := range []int{32, 128, 512} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			s, err := Open(b.TempDir())
			if err != nil {
				b.Fatal(err)
			}
			err = s.With(b.Context(), func(session *Session) error {
				put := func(media string, raw []byte) (v1.Descriptor, error) {
					d := content.NewDescriptorFromBytes(media, raw)
					return d, session.Storage().Push(b.Context(), d, bytes.NewReader(raw))
				}
				configDesc, err := put(v1.MediaTypeEmptyJSON, []byte("{}"))
				if err != nil {
					return err
				}
				payload, err := put("application/example", []byte("shared payload"))
				if err != nil {
					return err
				}
				raw, err := json.Marshal(v1.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: v1.MediaTypeImageManifest, Config: configDesc, Layers: []v1.Descriptor{payload}})
				if err != nil {
					return err
				}
				member, err := put(v1.MediaTypeImageManifest, raw)
				if err != nil {
					return err
				}
				policy := dependency.Policy{Follow: "none"}
				for i := 0; i < count; i++ {
					repo := fmt.Sprintf("source.example/root%d", i)
					metadata := bundle.Metadata{SchemaVersion: 1, Recipe: config.Recipe{Include: []config.Selection{{Ref: repo + ":stable", Referrers: config.Policy{Include: "none", Require: []config.RequiredReferrer{}}, Dependencies: policy}}}, Roots: []bundle.Root{{Repository: repo, Reference: "stable", Descriptor: member}}, Origins: []bundle.Origin{{Repository: repo, Descriptor: member}}, Referrers: []bundle.Association{}, Dependencies: []bundle.DependencyResolution{{Repository: repo, Subject: member, Policy: policy, Outcome: "disabled", Dependencies: []bundle.ResolvedDependency{}}}}
					snapshot, err := bundle.BuildSnapshot(b.Context(), session.Storage(), metadata)
					if err != nil {
						return err
					}
					tags := []string{}
					for alias := 0; alias < 4; alias++ {
						tags = append(tags, fmt.Sprintf("root%d:alias%d", i, alias))
					}
					if err := session.Publish(b.Context(), snapshot.Descriptor, nil, tags); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				err := s.With(b.Context(), func(session *Session) error {
					entries, err := session.List(b.Context())
					if err == nil && len(entries) != count {
						return fmt.Errorf("listed %d roots, want %d", len(entries), count)
					}
					return err
				})
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
