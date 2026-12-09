package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	digest "github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/strio-dev/bale/store"
	"oras.land/oras-go/v2/content/oci"
)

func TestBundleListIDs(t *testing.T) {
	id := digest.FromString("bundle")
	entries := []store.Entry{{Descriptor: v1.Descriptor{Digest: id}, Names: []string{"localhost/release:v1"}, MetadataOnly: true}}
	for _, tc := range []struct {
		name           string
		quiet, noTrunc bool
		want           string
	}{
		{"table", false, false, id.Encoded()[:12]},
		{"full table", false, true, id.String()},
		{"quiet", true, false, id.Encoded()[:12]},
		{"full quiet", true, true, id.String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			if err := writeBundleList(&out, entries, tc.quiet, tc.noTrunc); err != nil {
				t.Fatal(err)
			}
			if tc.quiet {
				if out.String() != tc.want+"\n" {
					t.Fatalf("unexpected IDs %q", out.String())
				}
			} else if !strings.Contains(out.String(), tc.want) || !strings.Contains(out.String(), "metadata") || !strings.Contains(out.String(), "localhost/release:v1") {
				t.Fatalf("missing bundle details: %s", &out)
			}
			if !tc.noTrunc && strings.Contains(out.String(), id.String()) {
				t.Fatal("default listing printed a full digest")
			}
		})
	}
}

func TestListedIDsInspectTheirOwnBundle(t *testing.T) {
	firstLayout, first, _ := cliBundle(t)
	secondLayout, second := cliDiffBundle(t)
	path := t.TempDir()
	invoke := func(args ...string) string {
		t.Helper()
		var out, errs bytes.Buffer
		args = append(args, "--store", path)
		if code := run(args, &out, &errs); code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, &errs)
		}
		return out.String()
	}
	// Load two ordinary bundles, then give the second aliases matching the first's ID.
	for i, layout := range []string{firstLayout, secondLayout} {
		var archive, errs bytes.Buffer
		if code := run([]string{"save", "--layout", layout}, &archive, &errs); code != 0 {
			t.Fatalf("save %d: %s", i, &errs)
		}
		withInput(t, archive.String())
		invoke("load", "-t", []string{"first", "second"}[i])
	}
	prefix := first.Digest.Encoded()[:12]
	invoke("tag", "second", prefix, first.Digest.Encoded()[:13])
	// Exact names keep their precedence, even when they resemble printed IDs.
	if got := invoke("inspect", prefix, "--format", "{{.Descriptor.Digest}}"); got != second.Digest.String()+"\n" {
		t.Fatalf("name precedence changed: %s", got)
	}
	var entries []store.Entry
	if err := json.Unmarshal([]byte(invoke("ls", "--format", "json")), &entries); err != nil {
		t.Fatal(err)
	}
	ids := strings.Fields(invoke("ls", "-q"))
	if len(ids) != len(entries) {
		t.Fatalf("IDs %v for %d entries", ids, len(entries))
	}
	for i, id := range ids {
		if got := invoke("inspect", id, "--format", "{{.Descriptor.Digest}}"); got != entries[i].Descriptor.Digest.String()+"\n" {
			t.Fatalf("printed ID %s selected %s", id, got)
		}
	}
}

func TestBundleListIDsDisambiguateRootsAndAliases(t *testing.T) {
	first := digest.Digest("sha256:" + strings.Repeat("a", 64))
	second := digest.Digest("sha256:" + strings.Repeat("a", 13) + strings.Repeat("b", 51))
	entries := []store.Entry{{Descriptor: v1.Descriptor{Digest: second}}, {Descriptor: v1.Descriptor{Digest: first}}}
	ids := bundleListIDs(entries, false)
	if ids[0] != second.Encoded()[:14] || ids[1] != first.Encoded()[:14] {
		t.Fatalf("ambiguous IDs: %v", ids)
	}
	for length := 14; length < 64; length++ {
		entries[0].Names = append(entries[0].Names, "localhost/"+first.Encoded()[:length]+":latest")
	}
	ids = bundleListIDs(entries, false)
	if ids[1] != first.String() {
		t.Fatalf("alias-covered prefixes must use qualified digest: %v", ids)
	}
}

func TestListedIDsRemoveRootNotMatchingAlias(t *testing.T) {
	for _, algorithm := range []digest.Algorithm{digest.SHA256, digest.SHA384, digest.SHA512} {
		t.Run(algorithm.String(), func(t *testing.T) {
			layout, root, _ := cliBundle(t)
			if algorithm != root.Digest.Algorithm() {
				raw, err := os.ReadFile(filepath.Join(layout, "blobs", root.Digest.Algorithm().String(), root.Digest.Encoded()))
				if err != nil {
					t.Fatal(err)
				}
				root.Digest = algorithm.FromBytes(raw)
				storage, err := oci.NewStorage(layout)
				if err != nil {
					t.Fatal(err)
				}
				if err := storage.Push(t.Context(), root, bytes.NewReader(raw)); err != nil {
					t.Fatal(err)
				}
				indexPath := filepath.Join(layout, "index.json")
				var index v1.Index
				data, err := os.ReadFile(indexPath)
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(data, &index); err != nil {
					t.Fatal(err)
				}
				index.Manifests = []v1.Descriptor{root}
				data, err = json.Marshal(index)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(indexPath, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			path := t.TempDir()
			invoke := func(args ...string) string {
				t.Helper()
				var out, errs bytes.Buffer
				if code := run(append([]string{"--store", path}, args...), &out, &errs); code != 0 {
					t.Fatalf("%v: exit %d: %s", args, code, &errs)
				}
				return strings.TrimSpace(out.String())
			}
			archive := filepath.Join(t.TempDir(), "bundle.tar")
			invoke("save", "--layout", layout, "-o", archive)
			invoke("load", "-i", archive, "-t", "keep")
			alias := invoke("ls", "-q")
			invoke("tag", "keep", alias)
			id := invoke("ls", "-q")
			if id == alias {
				t.Fatalf("printed ID %q is a name, not a root selector", id)
			}
			if got := invoke("inspect", id, "--format", "{{.Descriptor.Digest}}"); got != root.Digest.String() {
				t.Fatalf("ID selected %s", got)
			}
			invoke("rm", id)
			if got := invoke("ls", "--format", "json"); got != "[]" {
				t.Fatalf("root retained: %s", got)
			}
		})
	}
}
