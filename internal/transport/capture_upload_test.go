package transport

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/memory"
	"oras.land/oras-go/v2/errdef"
)

func TestCaptureUploadContract(t *testing.T) {
	for _, mode := range []string{"completed", "already exists", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			input := []byte("ordinary SDK capture payload")
			desc := content.NewDescriptorFromBytes("application/octet-stream", input)
			reader := &copyUploadReader{Reader: bytes.NewReader(input)}
			source := copyUploadFetcher{target: desc.Digest, reader: func(context.Context) io.ReadCloser { return reader }}
			var handedOff io.Reader
			destination := &copyUploadStore{Store: memory.New(), target: desc.Digest, upload: func(body io.Reader) error {
				handedOff = body
				switch mode {
				case "already exists":
					return errdef.ErrAlreadyExists
				case "canceled":
					cancel()
					return context.Canceled
				default:
					_, err := io.Copy(io.Discard, body)
					return err
				}
			}}
			err := copyCaptureObject(ctx, source, destination, desc)
			if mode == "canceled" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("got %v, want canceled", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			var extra [1]byte
			if n, err := handedOff.Read(extra[:]); n != 0 || err != io.EOF {
				t.Fatalf("finished upload read = %d, %v; want 0, EOF", n, err)
			}
			if got := reader.closeCalls.Load(); got != 1 {
				t.Fatalf("source closed %d times, want 1", got)
			}
		})
	}
}
