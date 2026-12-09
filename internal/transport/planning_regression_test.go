package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path"
	"strings"
	"testing"

	specs "github.com/opencontainers/image-spec/specs-go"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/strio-dev/bale/internal/config"
	"github.com/strio-dev/bale/internal/dependency"
	"oras.land/oras-go/v2/content"
)

func TestConfiguredPluginPreservesBlobOnlyEnvelopeFallback(t *testing.T) {
	r, repo, _ := testRegistry(t)
	child := object(t, r.store, "ordinary nested layer")
	cfg := put(t, r.store, v1.MediaTypeEmptyJSON, []byte("{}"))
	raw, err := json.Marshal(v1.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: v1.MediaTypeImageManifest, Config: cfg, Layers: []v1.Descriptor{child}})
	if err != nil {
		t.Fatal(err)
	}
	parent := put(t, r.store, v1.MediaTypeImageManifest, raw)
	r.tags["chart"] = parent
	capturePluginFixture(t, r)
	fixtureClient := &http.Client{Transport: deliveryRoundTripper(func(req *http.Request) (*http.Response, error) {
		if path.Base(path.Dir(req.URL.Path)) == "manifests" && path.Base(req.URL.Path) == child.Digest.String() {
			return &http.Response{StatusCode: 404, Status: "404 Not Found", Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
		}
		return http.DefaultTransport.RoundTrip(req)
	})}
	host, _, _ := strings.Cut(repo, "/")
	s, err := NewService(Options{PlainHTTPRegistries: []string{host}, HTTPClient: fixtureClient})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	s.pluginRunner = func(context.Context, PluginRequest) (dependency.Declaration, error) {
		calls++
		return dependency.Declaration{}, nil
	}
	input := dependencySelection(repo + ":chart")
	opts := CreateOptions{DryRun: true}
	if _, err := s.CreateLayout(t.Context(), config.Recipe{Include: []config.Selection{input}}, t.TempDir()+"/result", opts); err != nil {
		t.Fatalf("control capture: %v", err)
	}
	input.Plugin = &config.Plugin{Ref: repo + ":plugin", Input: json.RawMessage("{}")}
	if _, err := s.CreateLayout(t.Context(), config.Recipe{Include: []config.Selection{input}}, t.TempDir()+"/result", opts); err != nil {
		t.Fatalf("capture with plugin: invocations=%d Is(ErrNotFound)=%t error=%v", calls, errors.Is(err, ErrNotFound), err)
	}
	if calls != 1 {
		t.Fatalf("want one discovery invocation, got %d", calls)
	}
}

type planningPayloadStore struct {
	content.ReadOnlyStorage
	fetch func(context.Context, v1.Descriptor) (io.ReadCloser, error)
}

func (s planningPayloadStore) Fetch(ctx context.Context, d v1.Descriptor) (io.ReadCloser, error) {
	return s.fetch(ctx, d)
}

type planningPayloadReader struct {
	io.Reader
	closeErr error
	closed   bool
}

func (r *planningPayloadReader) Close() error {
	r.closed = true
	return r.closeErr
}

type planningCancelReader struct {
	io.Reader
	cancel context.CancelFunc
}

func (r planningCancelReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.cancel()
	return n, err
}

func TestCaptureCallerPayloadVerification(t *testing.T) {
	payload := []byte("ordinary caller-owned payload")
	descriptor := content.NewDescriptorFromBytes("application/octet-stream", payload)
	closeErr := errors.New("close failed")
	fetchErr := errors.New("fetch failed")
	for _, mode := range []string{"complete", "short read", "different payload", "canceled", "close error", "fetch error"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var source io.Reader = bytes.NewReader(payload)
			var want error
			switch mode {
			case "short read":
				source = bytes.NewReader(payload[:len(payload)-1])
				want = io.ErrUnexpectedEOF
			case "different payload":
				source = bytes.NewReader(bytes.Repeat([]byte{42}, len(payload)))
				want = content.ErrMismatchedDigest
			case "canceled":
				source = planningCancelReader{Reader: source, cancel: cancel}
				want = context.Canceled
			case "close error":
				want = closeErr
			case "fetch error":
				want = fetchErr
			}
			reader := &planningPayloadReader{Reader: source}
			if mode == "close error" {
				reader.closeErr = closeErr
			}
			store := planningPayloadStore{fetch: func(context.Context, v1.Descriptor) (io.ReadCloser, error) {
				if mode == "fetch error" {
					return nil, fetchErr
				}
				return reader, nil
			}}
			exists, downloaded, err := captureBlobExists(ctx, store, descriptor)
			if !errors.Is(err, want) {
				t.Fatalf("want %v, got %v", want, err)
			}
			if want == nil && (!exists || downloaded != descriptor.Size) {
				t.Fatalf("unexpected result exists=%t downloaded=%d", exists, downloaded)
			}
			if mode != "fetch error" && !reader.closed {
				t.Fatal("source not closed")
			}
		})
	}
}
