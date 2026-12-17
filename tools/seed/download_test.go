package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// archiveServer serves one file with Range support, its .sha256, and can drop a connection once.
func archiveServer(t *testing.T, data []byte, dropAfter int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	sum := sha256.Sum256(data)
	var requests atomic.Int32
	dropped := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if strings.HasSuffix(r.URL.Path, ".sha256") {
			fmt.Fprintf(w, "%s  /data/file.tar.zst\n", hex.EncodeToString(sum[:]))
			return
		}
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusForbidden) // like the pre-signed archive URLs
			return
		}
		if strings.HasSuffix(r.URL.Path, "/missing") {
			http.NotFound(w, r)
			return
		}
		if dropAfter > 0 && !dropped && r.Header.Get("Range") == "" {
			// First full GET: send part of the body, then cut the connection
			dropped = true
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			w.WriteHeader(http.StatusOK)
			w.Write(data[:dropAfter])
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, _ := hj.Hijack()
				conn.Close()
			}
			return
		}
		http.ServeContent(w, r, "file", time.Time{}, bytes.NewReader(data))
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

func testData(n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(1)).Read(b)
	return b
}

func downloader() *Downloader {
	return &Downloader{Client: http.DefaultClient, Attempts: 3, Backoff: 10 * time.Millisecond}
}

func TestFetchHashesWhileDownloading(t *testing.T) {
	data := testData(1 << 20)
	srv, _ := archiveServer(t, data, 0)
	d := downloader()
	ctx := context.Background()
	size, ranges, err := d.RemoteSize(ctx, srv.URL+"/file.tar.zst")
	if err != nil || size != int64(len(data)) || !ranges {
		t.Fatalf("RemoteSize = %d, ranges=%v, %v", size, ranges, err)
	}
	want, err := d.Checksum(ctx, srv.URL+"/file.sha256")
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "file.tar.zst")
	got, err := d.Fetch(ctx, srv.URL+"/file.tar.zst", dest, &Progress{Name: "file", Total: size})
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("hash %s, want %s", got, want)
	}
	if b, _ := os.ReadFile(dest); !bytes.Equal(b, data) {
		t.Errorf("file content differs")
	}
}

func TestFetchResumesAfterDroppedConnection(t *testing.T) {
	data := testData(3 << 20)
	srv, requests := archiveServer(t, data, 1<<20)
	d := downloader()
	dest := filepath.Join(t.TempDir(), "file.tar.zst")
	got, err := d.Fetch(context.Background(), srv.URL+"/file.tar.zst", dest, &Progress{Name: "file", Total: int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if got != hex.EncodeToString(sum[:]) {
		t.Errorf("resumed hash differs")
	}
	if requests.Load() != 2 {
		t.Errorf("want 1 dropped + 1 ranged request, got %d", requests.Load())
	}
}

func TestFetchResumesPartialFileFromEarlierRun(t *testing.T) {
	data := testData(2 << 20)
	srv, _ := archiveServer(t, data, 0)
	dest := filepath.Join(t.TempDir(), "file.tar.zst")
	os.WriteFile(dest, data[:777777], 0o644)
	prog := &Progress{Name: "file", Total: int64(len(data))}
	got, err := downloader().Fetch(context.Background(), srv.URL+"/file.tar.zst", dest, prog)
	if err != nil {
		t.Fatal(err)
	}
	if prog.Resumed.Load() != 777777 {
		t.Errorf("resumed %d", prog.Resumed.Load())
	}
	sum := sha256.Sum256(data)
	if got != hex.EncodeToString(sum[:]) {
		t.Errorf("hash of a resumed partial file differs")
	}
}

func TestFetchCompleteFileIsNotDownloadedAgain(t *testing.T) {
	data := testData(1 << 20)
	srv, requests := archiveServer(t, data, 0)
	dest := filepath.Join(t.TempDir(), "file.tar.zst")
	os.WriteFile(dest, data, 0o644)
	if _, err := downloader().Fetch(context.Background(), srv.URL+"/file.tar.zst", dest, &Progress{Name: "file", Total: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 0 {
		t.Errorf("a complete local file must not be fetched, got %d requests", requests.Load())
	}
}

func TestFetchMissingFileFailsFast(t *testing.T) {
	srv, requests := archiveServer(t, testData(10), 0)
	_, err := downloader().Fetch(context.Background(), srv.URL+"/missing", filepath.Join(t.TempDir(), "x"), &Progress{Name: "x"})
	if err == nil || requests.Load() != 1 {
		t.Errorf("a 404 must fail without retries: err=%v requests=%d", err, requests.Load())
	}
}

func segmented() *Downloader {
	return &Downloader{Client: http.DefaultClient, Attempts: 3, Backoff: 10 * time.Millisecond, Connections: 4, ChunkSize: 100_000}
}

func TestSegmentedFetch(t *testing.T) {
	data := testData(1_234_567) // not a multiple of the chunk size
	srv, requests := archiveServer(t, data, 0)
	dest := filepath.Join(t.TempDir(), "file.tar.zst")
	got, err := segmented().Fetch(context.Background(), srv.URL+"/file.tar.zst", dest, &Progress{Name: "file", Total: int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if got != hex.EncodeToString(sum[:]) {
		t.Errorf("segmented hash differs")
	}
	if b, _ := os.ReadFile(dest); !bytes.Equal(b, data) {
		t.Errorf("segmented content differs")
	}
	if requests.Load() != 13 {
		t.Errorf("want 13 chunk requests, got %d", requests.Load())
	}
	if _, err := os.Stat(dest + ".parts"); err == nil {
		t.Errorf("the parts record must be removed when complete")
	}
}

func TestSegmentedResumesFromPartsRecord(t *testing.T) {
	data := testData(1_000_000)
	srv, requests := archiveServer(t, data, 0)
	dest := filepath.Join(t.TempDir(), "file.tar.zst")
	// An earlier run finished chunks 0, 3 and 7 of 10 (the rest of the file is zeros)
	partial := make([]byte, len(data))
	parts := make([]byte, 10)
	for _, i := range []int{0, 3, 7} {
		copy(partial[i*100_000:(i+1)*100_000], data[i*100_000:(i+1)*100_000])
		parts[i] = 1
	}
	os.WriteFile(dest, partial, 0o644)
	os.WriteFile(dest+".parts", parts, 0o644)
	prog := &Progress{Name: "file", Total: int64(len(data))}
	got, err := segmented().Fetch(context.Background(), srv.URL+"/file.tar.zst", dest, prog)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if got != hex.EncodeToString(sum[:]) {
		t.Errorf("resumed segmented hash differs")
	}
	// The earlier run's chunks count as done, and not as this run's speed (found 2026-11-29)
	if prog.Resumed.Load() != 300_000 || prog.Done.Load() != int64(len(data)) {
		t.Errorf("resumed %d, done %d", prog.Resumed.Load(), prog.Done.Load())
	}
	if requests.Load() != 7 {
		t.Errorf("only the 7 missing chunks may be fetched, got %d requests", requests.Load())
	}
}

func TestSegmentedContinuesSingleStreamPartial(t *testing.T) {
	data := testData(1_000_000)
	srv, requests := archiveServer(t, data, 0)
	dest := filepath.Join(t.TempDir(), "file.tar.zst")
	os.WriteFile(dest, data[:350_000], 0o644) // chunks 0-2 complete, chunk 3 partial
	got, err := segmented().Fetch(context.Background(), srv.URL+"/file.tar.zst", dest, &Progress{Name: "file", Total: int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if got != hex.EncodeToString(sum[:]) || requests.Load() != 7 {
		t.Errorf("hash ok=%v, requests=%d (want 7)", got == hex.EncodeToString(sum[:]), requests.Load())
	}
}

func TestSegmentedRetriesAFailingChunk(t *testing.T) {
	data := testData(500_000)
	sum := sha256.Sum256(data)
	var failed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=200000-299999" && !failed.Swap(true) {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		http.ServeContent(w, r, "f", time.Time{}, bytes.NewReader(data))
	}))
	defer srv.Close()
	got, err := segmented().Fetch(context.Background(), srv.URL+"/f", filepath.Join(t.TempDir(), "f"), &Progress{Name: "f", Total: int64(len(data))})
	if err != nil || got != hex.EncodeToString(sum[:]) || !failed.Load() {
		t.Errorf("err=%v hashOK=%v failedOnce=%v", err, got == hex.EncodeToString(sum[:]), failed.Load())
	}
}

func TestSegmentedPermanentFailureStops(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "gone", http.StatusForbidden)
	}))
	defer srv.Close()
	_, err := segmented().Fetch(context.Background(), srv.URL+"/f", filepath.Join(t.TempDir(), "f"), &Progress{Name: "f", Total: 1_000_000})
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("a 403 must stop the download, got %v", err)
	}
}

// A resumed file's first report shows this run's speed, not the bytes already there
func TestReportRateAfterResume(t *testing.T) {
	p := &Progress{Name: "file", Total: 1 << 30}
	p.Resumed.Store(500 << 20)
	p.Done.Store(500<<20 + 10<<20)
	done := make(chan struct{})
	r, w, _ := os.Pipe()
	stdout := os.Stdout
	os.Stdout = w
	go func() { time.Sleep(150 * time.Millisecond); close(done) }()
	Report(done, 100*time.Millisecond, p)
	os.Stdout = stdout
	w.Close()
	out, _ := io.ReadAll(r)
	if !strings.Contains(string(out), "510.0 MiB / 1.0 GiB  49.8%") || !strings.Contains(string(out), "100.0 MiB/s") {
		t.Errorf("report: %s", out)
	}
}

// The small requests before a download retry like the download (found 2026-12-03: one TLS handshake
// timeout ended a seed); a 4xx doesn't
func TestSmallRequestsRetry(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/missing":
			http.NotFound(w, r)
		case calls.Add(1) == 1:
			w.WriteHeader(http.StatusTooManyRequests) // a rate limit passes on a retry
		case calls.Load() == 2:
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.Header.Get("Range") != "":
			w.Header().Set("Content-Range", "bytes 0-0/1234")
			w.WriteHeader(http.StatusPartialContent)
		default:
			fmt.Fprint(w, "listing")
		}
	}))
	defer srv.Close()
	d := downloader()
	d.Backoff = time.Millisecond
	if size, ranges, err := d.RemoteSize(context.Background(), srv.URL+"/a"); err != nil || size != 1234 || !ranges || calls.Load() != 3 {
		t.Errorf("size probe: %d %v %v after %d calls", size, ranges, err, calls.Load())
	}
	calls.Store(0)
	if body, err := get(context.Background(), d, srv.URL+"/list"); err != nil || body != "listing" || calls.Load() != 3 {
		t.Errorf("listing: %q %v after %d calls", body, err, calls.Load())
	}
	calls.Store(0)
	if _, err := get(context.Background(), d, srv.URL+"/missing"); err == nil || !errors.Is(err, errPermanent) || calls.Load() != 0 {
		t.Errorf("a 404 isn't retried: %v after %d calls", err, calls.Load())
	}
}
