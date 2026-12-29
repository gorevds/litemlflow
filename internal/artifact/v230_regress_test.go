package artifact_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gorevds/litemlflow/internal/artifact"
)

// SigV4 signs the strict RFC 3986 encoding; the path on the wire must be the
// same bytes or S3 answers SignatureDoesNotMatch.
func TestS3KeyEncodingOnTheWire(t *testing.T) {
	t.Parallel()
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.RequestURI
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	defer srv.Close()
	s := newTestStore(t, srv)
	if err := s.Upload("r", "ckpt/epoch=1 +a@b:c&d$é.pt", strings.NewReader("x"), 0); err != nil {
		t.Fatal(err)
	}
	if want := "/testbucket/artifacts/r/ckpt/epoch%3D1%20%2Ba%40b%3Ac%26d%24%C3%A9.pt"; got != want {
		t.Errorf("request URI\n got %s\nwant %s", got, want)
	}
	_, _ = s.List("r", "a b+c")
	if !strings.Contains(got, "prefix=artifacts%2Fr%2Fa%20b%2Bc%2F") {
		t.Errorf("list query: %s", got)
	}
}

func TestS3MultipartCompleteErrorInBody(t *testing.T) {
	t.Parallel()
	aborted := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Has("uploads"):
			_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><UploadId>u</UploadId></InitiateMultipartUploadResult>`)
		case r.Method == http.MethodPost:
			_, _ = io.WriteString(w, `<?xml version="1.0"?><Error><Code>InternalError</Code><Message>try again</Message></Error>`)
		case r.Method == http.MethodDelete:
			aborted = true
		}
	}))
	defer srv.Close()
	err := newTestStoreWithThreshold(t, srv, 4).Upload("r", "f", strings.NewReader("0123456789"), 0)
	if err == nil || !strings.Contains(err.Error(), "InternalError") || !aborted {
		t.Errorf("err = %v, aborted = %v", err, aborted)
	}
}

func TestFilesystemConcurrentUploadsOfOnePath(t *testing.T) {
	t.Parallel()
	s, err := artifact.NewFilesystemStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, c := range "abcdefgh" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Upload("r", "f", strings.NewReader(strings.Repeat(string(c), 1<<18)), 0); err != nil {
				t.Errorf("upload %c: %v", c, err)
			}
		}()
	}
	wg.Wait()
	rc, _, err := s.Open("r", "f")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	if len(b) != 1<<18 || strings.Trim(string(b), string(b[:1])) != "" {
		t.Error("uploads were interleaved")
	}
	if l, _ := s.List("r", ""); len(l) != 1 {
		t.Errorf("listing shows temp files: %v", l)
	}
}
