package transport

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	digest "github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/strio-dev/bale/internal/destination"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/oci"
)

func BenchmarkDestinationConfirmation(b *testing.B) {
	for _, count := range []int{64, 256, 512} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			moves := make(Relocations, count)
			records := make([]destination.Record, count)
			for i := range count {
				hash := digest.FromString(fmt.Sprint(i))
				src := ArtifactID{"source.example/app", hash}
				dst := ArtifactID{"dest.example/release/app", hash}
				moves[i] = Relocation{Source: src, Destination: dst}
				records[i] = destination.Record{Source: src.Repository + "@" + hash.String(), Destination: dst.Repository + "@" + hash.String()}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				mappings := confirmedDestinationMappings(moves)
				for _, record := range records {
					if err := confirmDestinationMappings(record, mappings); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}

func BenchmarkDirectPlanDiskPayload(b *testing.B) {
	for _, size := range []int{1 << 20, 16 << 20, 64 << 20} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			dir := b.TempDir()
			disk, err := oci.NewStorage(dir)
			if err != nil {
				b.Fatal(err)
			}
			data := bytes.Repeat([]byte{42}, size)
			layer := content.NewDescriptorFromBytes("application/octet-stream", data)
			if err := disk.Push(ctx, layer, bytes.NewReader(data)); err != nil {
				b.Fatal(err)
			}
			cfgData := []byte("{}")
			cfg := content.NewDescriptorFromBytes(v1.MediaTypeEmptyJSON, cfgData)
			if err := disk.Push(ctx, cfg, bytes.NewReader(cfgData)); err != nil {
				b.Fatal(err)
			}
			raw, err := json.Marshal(v1.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: v1.MediaTypeImageManifest, Config: cfg, Layers: []v1.Descriptor{layer}})
			if err != nil {
				b.Fatal(err)
			}
			root := content.NewDescriptorFromBytes(v1.MediaTypeImageManifest, raw)
			if err := disk.Push(ctx, root, bytes.NewReader(raw)); err != nil {
				b.Fatal(err)
			}
			source := oci.NewStorageFromFS(os.DirFS(dir))
			service, err := NewService(Options{})
			if err != nil {
				b.Fatal(err)
			}
			request := TransferRequest{Destination: "target.example/release", Roots: []Root{{Repository: "source.example/demo", Store: source, Descriptor: root, Referrers: policy("none")}}}
			b.ReportAllocs()
			b.SetBytes(int64(size))
			b.ResetTimer()
			for range b.N {
				if _, err := service.Plan(ctx, request); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
