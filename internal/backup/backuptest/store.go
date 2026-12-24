//go:build runtimetest

// Package backuptest runs an object store for tests, and makes it fail.
package backuptest

import (
	"context"
	"crypto/md5" //nolint:gosec // what S3 uses for ETags
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The store's credentials.
const (
	Key    = "KEYIDSENTINEL"
	Secret = "SECRETSENTINEL"
	Region = "eu-test-1"
)

var errStore = errors.New("MinIO did not start")

// minIO is one process shared by all tests of a binary.
//
//nolint:gochecknoglobals // one process for the whole test binary
var minIO = sync.OnceValues(startMinIO)

// URL returns a bucket's address. Each test needs its own prefix.
func URL(t *testing.T) string {
	t.Helper()
	base, err := minIO()
	require.NoError(t, err)
	return base + "/bucket/"
}

func startMinIO() (string, error) {
	dir, err := os.MkdirTemp("", "store-")
	if err != nil {
		return "", fmt.Errorf("start MinIO: %w", err)
	}
	err = os.Mkdir(filepath.Join(dir, "bucket"), 0o700)
	if err != nil {
		return "", fmt.Errorf("start MinIO: %w", err)
	}
	free := httptest.NewServer(nil)
	addr := free.Listener.Addr().String()
	free.Close()
	ctx := context.Background()
	cmd := exec.CommandContext(ctx, "minio", "server", "--address", addr, dir) //nolint:gosec // fixed arguments
	cmd.Env = append(os.Environ(), "MINIO_ROOT_USER="+Key, "MINIO_ROOT_PASSWORD="+Secret, "MINIO_REGION="+Region)
	err = cmd.Start()
	if err != nil {
		return "", fmt.Errorf("start MinIO: %w", err)
	}
	for range 100 {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/minio/health/ready", http.NoBody)
		if reqErr != nil {
			return "", fmt.Errorf("start MinIO: %w", reqErr)
		}
		resp, getErr := http.DefaultClient.Do(req)
		if getErr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return "http://" + addr, nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return "", errStore
}

// What a Proxy can do with a request.
const (
	Pass = iota
	Refuse
	// LoseAnswer lets the request through and drops the answer.
	LoseAnswer
	// Conflict answers 409 and stores nothing, as S3 may during another write.
	Conflict
)

// Proxy sits between WireLog and the store.
type Proxy struct {
	target *httputil.ReverseProxy
	decide atomic.Pointer[func(*http.Request) int]
}

// NewProxy returns a proxy in front of a bucket, and the bucket's address there.
func NewProxy(t *testing.T, bucketURL string) (proxy *Proxy, address string) {
	t.Helper()
	target, err := url.Parse(bucketURL)
	require.NoError(t, err)
	p := &Proxy{target: &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.Out.URL.Scheme, r.Out.URL.Host = "http", target.Host
		r.Out.Host = r.In.Host // the signature covers it
	}}}
	server := httptest.NewServer(p)
	t.Cleanup(server.Close)
	return p, server.URL + target.Path
}

// Set changes what happens to requests from now on.
func (p *Proxy) Set(decide func(*http.Request) int) { p.decide.Store(&decide) }

// Cut makes the bucket unreachable, or reachable again.
func (p *Proxy) Cut(cut bool) {
	p.Set(func(*http.Request) int {
		if cut {
			return Refuse
		}
		return Pass
	})
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	mode := Pass
	if decide := p.decide.Load(); decide != nil {
		mode = (*decide)(r)
	}
	switch mode {
	case Refuse:
		panic(http.ErrAbortHandler)
	case LoseAnswer:
		p.target.ServeHTTP(httptest.NewRecorder(), r)
		panic(http.ErrAbortHandler)
	case Conflict:
		w.WriteHeader(http.StatusConflict)
		answer(w, "<Error><Code>ConditionalRequestConflict</Code></Error>")
	default:
		p.target.ServeHTTP(w, r)
	}
}

// Stub is a small store that gets conditional writes wrong as told.
type Stub struct {
	objects map[string][]byte
	mu      sync.Mutex

	IgnoreNoneMatch, IgnoreMatch, NotImplemented bool
	// NoDate leaves out the header that tells the store's time.
	NoDate bool
}

// Start serves an empty bucket and returns its address.
func (s *Stub) Start(t *testing.T) string {
	t.Helper()
	s.objects = make(map[string][]byte)
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	return server.URL + "/bucket/"
}

func (s *Stub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, exists := s.objects[r.URL.Path]
	if s.NoDate {
		w.Header()["Date"] = nil
	}
	noneMatch, match := r.Header.Get("If-None-Match") != "", r.Header.Get("If-Match")
	switch {
	case r.URL.Query().Has("list-type"):
		answer(w, `<ListBucketResult><Name>bucket</Name><KeyCount>0</KeyCount><IsTruncated>false</IsTruncated></ListBucketResult>`)
	case r.Method == http.MethodDelete:
		delete(s.objects, r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && exists:
		w.Header().Set("ETag", etag(old))
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		answer(w, string(old))
	case r.Method == http.MethodGet:
		w.WriteHeader(http.StatusNotFound)
		answer(w, "<Error><Code>NoSuchKey</Code></Error>")
	case s.NotImplemented && (noneMatch || match != ""):
		w.WriteHeader(http.StatusNotImplemented)
		answer(w, "<Error><Code>NotImplemented</Code></Error>")
	case noneMatch && exists && !s.IgnoreNoneMatch, match != "" && match != etag(old) && !s.IgnoreMatch:
		w.WriteHeader(http.StatusPreconditionFailed)
		answer(w, "<Error><Code>PreconditionFailed</Code></Error>")
	default:
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		s.objects[r.URL.Path] = body
		w.Header().Set("ETag", etag(body))
	}
}

func answer(w http.ResponseWriter, body string) {
	_, _ = io.WriteString(w, body) //nolint:errcheck // the client notices
}

func etag(body []byte) string {
	sum := md5.Sum(body) //nolint:gosec // what S3 uses for ETags
	return `"` + hex.EncodeToString(sum[:]) + `"`
}
