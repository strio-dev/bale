package bale_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	digest "github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/strio-dev/bale"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/oci"
	"oras.land/oras-go/v2/registry/remote/auth"
)

func TestNewClientDoesNotReadDockerConfiguration(t *testing.T) {
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "config.json"), []byte("{invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", directory)
	if _, err := bale.NewClient(bale.ClientOptions{}); err != nil {
		t.Fatalf("anonymous SDK construction read Docker configuration: %v", err)
	}
}

func TestRecipeErrorsAreTyped(t *testing.T) {
	for _, parse := range []func() error{
		func() error { _, err := bale.ParseRecipe([]byte("include: []\n")); return err },
		func() error { _, err := bale.NormalizeRecipe(bale.Recipe{}); return err },
	} {
		err := parse()
		var detail *bale.Error
		if !errors.Is(err, bale.ErrInvalid) || !errors.As(err, &detail) || errors.Unwrap(err) == nil {
			t.Fatalf("expected typed invalid recipe error, got %v", err)
		}
	}
}

type authenticatedDoFunc func(*http.Request) (*http.Response, error)

func (f authenticatedDoFunc) Do(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestAuthenticatedClientRoutesRequestsAndValidatesInventory(t *testing.T) {
	const host = "127.0.0.1:0" // The Do-only client never opens a connection.
	const subjectBody = `{"schemaVersion":2,"manifests":[]}`
	subject := digest.FromString(subjectBody)
	for _, tc := range []struct {
		name, inventory string
		wantErr         error
	}{
		{"valid inventory", subjectBody, nil},
		// ORAS decodes this as an empty index; Bale must reject its schema.
		{"invalid inventory", `{"schemaVersion":1,"manifests":[]}`, bale.ErrIntegrity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var manifests, inventories int
			doer := authenticatedDoFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host != host || req.URL.Scheme != "https" {
					return nil, fmt.Errorf("unexpected registry origin %s", req.URL)
				}
				var raw, body string
				switch req.Method + " " + req.URL.Path {
				case "HEAD /v2/bale/manifests/stable":
					manifests++
					raw = subjectBody
				case "GET /v2/bale/referrers/" + subject.String():
					inventories++
					raw, body = tc.inventory, tc.inventory
				default:
					return nil, fmt.Errorf("unexpected request %s %s", req.Method, req.URL)
				}
				h := make(http.Header)
				h.Set("Content-Type", v1.MediaTypeImageIndex)
				h.Set("Docker-Content-Digest", digest.FromString(raw).String())
				return &http.Response{
					StatusCode: http.StatusOK, Request: req, Header: h,
					ContentLength: int64(len(raw)), Body: io.NopCloser(strings.NewReader(body)),
				}, nil
			})
			client, err := bale.NewClient(bale.ClientOptions{AuthenticatedClient: doer})
			if err != nil {
				t.Fatal(err)
			}
			refs, err := client.ListReferrers(t.Context(), host+"/bale:stable", bale.ListReferrersOptions{})
			if !errors.Is(err, tc.wantErr) || len(refs) != 0 {
				t.Fatalf("refs=%v err=%v (want %v)", refs, err, tc.wantErr)
			}
			if manifests != 1 || inventories != 1 {
				t.Fatalf("Do calls: manifests=%d inventories=%d, want one of each", manifests, inventories)
			}
		})
	}
}

func TestReferrerPaginationRequiresCompleteNativeInventory(t *testing.T) {
	const repository = "registry.example/bale"
	const emptyIndex = `{"schemaVersion":2,"manifests":[]}`
	subject := content.NewDescriptorFromBytes(v1.MediaTypeImageIndex, []byte(emptyIndex))
	attachmentBody := fmt.Sprintf(`{"schemaVersion":2,"manifests":[],"subject":{"mediaType":%q,"digest":%q,"size":%d}}`, subject.MediaType, subject.Digest, subject.Size)
	attachment := content.NewDescriptorFromBytes(v1.MediaTypeImageIndex, []byte(attachmentBody))
	page := func(refs []v1.Descriptor) string {
		t.Helper()
		raw, err := json.Marshal(v1.Index{Versioned: specs.Versioned{SchemaVersion: 2}, Manifests: refs})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	listed := page([]v1.Descriptor{attachment})
	for _, tc := range []struct {
		name, first, next string
		wantErr           error
		wantFallback      int
	}{
		{name: "complete native", first: emptyIndex, next: listed},
		{name: "missing continuation", first: listed, wantErr: bale.ErrIntegrity},
		{name: "missing continuation after empty page", first: emptyIndex, wantErr: bale.ErrIntegrity},
		{name: "initial native miss allows fallback", wantFallback: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nativePath := "/v2/bale/referrers/" + subject.Digest.String()
			fallbackPath := "/v2/bale/manifests/" + strings.Replace(subject.Digest.String(), ":", "-", 1)
			var first, continuations, fallbacks int
			doer := authenticatedDoFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host != "registry.example" || (req.Method != http.MethodGet && req.Method != http.MethodHead) {
					return nil, fmt.Errorf("unexpected request %s %s", req.Method, req.URL)
				}
				var raw string
				header := make(http.Header)
				switch req.URL.Path {
				case "/v2/bale/manifests/stable", "/v2/bale/manifests/" + subject.Digest.String():
					raw = emptyIndex
				case "/v2/bale/manifests/" + attachment.Digest.String():
					raw = attachmentBody
				case nativePath:
					if req.URL.RawQuery == "page=2" {
						continuations++
						raw = tc.next
					} else {
						first++
						raw = tc.first
						header.Set("Link", `<?page=2>; rel="next"`)
					}
				case fallbackPath:
					fallbacks++
					if tc.wantFallback != 0 {
						raw = listed
					}
				default:
					return nil, fmt.Errorf("unexpected request %s %s", req.Method, req.URL)
				}
				status := http.StatusOK
				if raw == "" {
					status = http.StatusNotFound
				}
				header.Set("Content-Type", v1.MediaTypeImageIndex)
				header.Set("Docker-Content-Digest", digest.FromString(raw).String())
				body := raw
				if req.Method == http.MethodHead {
					body = ""
				}
				return &http.Response{StatusCode: status, Request: req, Header: header, ContentLength: int64(len(raw)), Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			client, err := bale.NewClient(bale.ClientOptions{AuthenticatedClient: doer})
			if err != nil {
				t.Fatal(err)
			}
			refs, err := client.ListReferrers(t.Context(), repository+":stable", bale.ListReferrersOptions{})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || len(refs) != 0 {
					t.Fatalf("incomplete listing returned refs=%v err=%v", refs, err)
				}
			} else if err != nil || len(refs) != 1 || refs[0].Digest != attachment.Digest {
				t.Fatalf("complete listing returned refs=%v err=%v", refs, err)
			}
			if first != 1 || continuations != 1-tc.wantFallback || fallbacks != tc.wantFallback {
				t.Fatalf("requests: first=%d continuation=%d fallback=%d", first, continuations, fallbacks)
			}
			if tc.wantErr != nil {
				first, continuations, fallbacks = 0, 0, 0
				recipe := bale.Recipe{Include: []bale.Selection{{Ref: repository + ":stable", Referrers: bale.ReferrerPolicy{Include: "all"}}}}
				result, err := client.Create(t.Context(), recipe, repository+":complete", bale.CreateOptions{DryRun: true})
				if !errors.Is(err, tc.wantErr) || result.Published || result.Descriptor.Digest != "" || first != 1 || continuations != 1 || fallbacks != 0 {
					t.Fatalf("incomplete capture returned result=%+v err=%v (requests: %d %d %d)", result, err, first, continuations, fallbacks)
				}
			}
		})
	}
}

func TestPlanChecksRepeatedPayloadSizes(t *testing.T) {
	ctx := t.Context()
	store, err := oci.NewStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	put := func(mediaType string, raw []byte) v1.Descriptor {
		t.Helper()
		d := content.NewDescriptorFromBytes(mediaType, raw)
		if err := store.Push(ctx, d, bytes.NewReader(raw)); err != nil {
			t.Fatal(err)
		}
		return d
	}
	config := put(v1.MediaTypeEmptyJSON, []byte("{}"))
	layer := put("application/example.layer", []byte("local payload"))
	repeated := layer
	repeated.MediaType = "application/example.other-layer"
	wrong := repeated
	wrong.Size++
	client, err := bale.NewClient(bale.ClientOptions{AuthenticatedClient: authenticatedDoFunc(func(req *http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("unexpected registry request %s %s", req.Method, req.URL)
	})})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		layers  []v1.Descriptor
		wantErr error
	}{
		{"matching sizes with distinct opaque media types", []v1.Descriptor{layer, repeated}, nil},
		{"valid size first", []v1.Descriptor{layer, wrong}, bale.ErrIntegrity},
		{"wrong size first", []v1.Descriptor{wrong, layer}, bale.ErrIntegrity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(v1.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: v1.MediaTypeImageManifest, Config: config, Layers: tc.layers})
			if err != nil {
				t.Fatal(err)
			}
			root := bale.Root{Repository: "source.example/app", Descriptor: put(v1.MediaTypeImageManifest, raw), Store: store, Referrers: bale.ReferrerPolicy{Include: "none"}}
			plan, err := client.Plan(ctx, bale.TransferRequest{Roots: []bale.Root{root}, Destination: "dest.example"})
			if !errors.Is(err, tc.wantErr) || (plan == nil) != (tc.wantErr != nil) {
				t.Fatalf("plan=%v err=%v (want %v)", plan, err, tc.wantErr)
			}
		})
	}
}

func TestAuthenticatedClientOptionConflicts(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts bale.ClientOptions
	}{
		{"HTTPClient", bale.ClientOptions{HTTPClient: &http.Client{}}},
		{"Credentials", bale.ClientOptions{Credentials: func(context.Context, string) (auth.Credential, error) {
			return auth.Credential{}, nil
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.opts.AuthenticatedClient = authenticatedDoFunc(func(req *http.Request) (*http.Response, error) {
				t.Fatalf("construction called Do on %s", req.URL)
				return nil, nil
			})
			client, err := bale.NewClient(tc.opts)
			if client != nil || !errors.Is(err, bale.ErrInvalid) {
				t.Fatalf("conflicting options: client=%v err=%v, want ErrInvalid and no client", client, err)
			}
		})
	}
}
