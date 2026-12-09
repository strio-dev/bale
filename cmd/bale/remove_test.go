package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRemoveBatchResolvesOriginalReferences(t *testing.T) {
	layout, root, payload := cliBundle(t)
	archive := filepath.Join(t.TempDir(), "release.tar")
	var out, errs bytes.Buffer
	if code := run([]string{"save", "--layout", layout, "-o", archive}, &out, &errs); code != 0 {
		t.Fatalf("save: exit %d stderr %s", code, &errs)
	}
	for _, tc := range []struct {
		name       string
		references []string
		retained   bool
	}{
		{"duplicate alias", []string{"release:v1", "release:v1"}, true},
		{"normalized aliases", []string{"release:v1", "localhost/release:v1"}, true},
		{"duplicate ID", []string{root.Digest.String(), root.Digest.String()}, false},
		{"ID then alias", []string{root.Digest.String(), "release:v1"}, false},
		{"alias then ID", []string{"release:v1", root.Digest.String()}, false},
		{"all aliases repeated", []string{"release:v1", "release:keep", "release:v1"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := t.TempDir()
			invoke := func(args ...string) string {
				t.Helper()
				var stdout, stderr bytes.Buffer
				if code := run(append([]string{"--store", path}, args...), &stdout, &stderr); code != 0 || stderr.Len() != 0 {
					t.Fatalf("%v: exit %d stdout %s stderr %s", args, code, &stdout, &stderr)
				}
				return stdout.String()
			}
			invoke("load", "-i", archive, "-t", "release:v1", "-t", "release:keep", "--quiet")
			invoke(append([]string{"rm"}, tc.references...)...)
			listing := invoke("ls", "--format=json")
			if tc.retained {
				if !strings.Contains(listing, "localhost/release:keep") || strings.Contains(listing, "localhost/release:v1") {
					t.Fatalf("alias selection changed other retained names: %s", listing)
				}
				if inspection := invoke("inspect", "release:keep"); !strings.Contains(inspection, root.Digest.String()) {
					t.Fatalf("retained alias selected another root: %s", inspection)
				}
			} else if strings.TrimSpace(listing) != "[]" {
				t.Fatalf("removed root retained: %s", listing)
			}
			// Removal changes references. Pruning is responsible for CAS bytes.
			if _, err := os.Stat(filepath.Join(path, "blobs", payload.Digest.Algorithm().String(), payload.Digest.Encoded())); err != nil {
				t.Fatal(err)
			}
		})
	}
}
