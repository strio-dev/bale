package store_test

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/strio-dev/bale"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/errdef"
)

func TestOpenInspectedLayoutKeepsStoreForPinnedOperations(t *testing.T) {
	f, server, client, recipe := source(t)
	defer server.Close()
	complete, metadata := filepath.Join(t.TempDir(), "complete"), filepath.Join(t.TempDir(), "metadata")
	if _, err := client.CreateLayout(t.Context(), recipe, complete, bale.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CreateLocal(t.Context(), recipe, metadata, bale.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	server.Close()
	for _, tc := range []struct {
		name, path string
		metadata   bool
	}{{"complete", complete, false}, {"metadata", metadata, true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			report, store, err := client.OpenInspectedLayout(ctx, tc.path)
			if err != nil || store == nil || report.MetadataOnly != tc.metadata {
				t.Fatalf("open: %+v %v", report, err)
			}
			defer func() { _ = store.Close() }()
			root := bale.Root{Descriptor: report.Descriptor, Store: store}
			if tc.metadata {
				if _, err := client.InspectMetadataRoot(ctx, root); err != nil {
					t.Fatal(err)
				}
				if _, err := store.Resolve(ctx, f.payload.Digest.String()); !errors.Is(err, errdef.ErrNotFound) {
					t.Fatalf("missing metadata payload: %v", err)
				}
			} else {
				if _, err := client.PlanPushRoot(ctx, root, nil, tc.path, "example.invalid/releases/bundle:v1", bale.PushOptions{}); err != nil {
					t.Fatal(err)
				}
				desc, err := store.Resolve(ctx, f.payload.Digest.String())
				if err != nil || desc.Digest != f.payload.Digest || desc.Size != f.payload.Size {
					t.Fatalf("resolve: %+v %v", desc, err)
				}
				if _, err := content.FetchAll(ctx, store, f.payload); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			if rc, err := store.Fetch(ctx, root.Descriptor); err == nil {
				_ = rc.Close()
				t.Fatal("closed store remained readable")
			}
		})
	}
	if _, store, err := client.OpenInspectedLayout(t.Context(), filepath.Join(t.TempDir(), "missing")); err == nil || store != nil {
		t.Fatalf("missing layout returned store: %v %v", store, err)
	}
}
