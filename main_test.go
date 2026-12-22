package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

type tarEntry struct {
	name string
	body string
	dir  bool
}

func makeArchive(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		mode := int64(0o644)
		size := int64(len(e.body))
		typeflag := byte(tar.TypeReg)
		if e.dir {
			mode = 0o755
			size = 0
			typeflag = tar.TypeDir
		}
		hdr := &tar.Header{Name: e.name, Mode: mode, Size: size, Typeflag: typeflag}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if !e.dir {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func gzipData(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestRawURL(t *testing.T) {
	got := rawURL([]string{"owner", "repo", "main", "src", "my file.txt"})
	want := "https://raw.githubusercontent.com/owner/repo/main/src/my%20file.txt"
	if got != want {
		t.Fatalf("rawURL = %q, want %q", got, want)
	}
}

func TestSplitSpecRejectsInvalidPaths(t *testing.T) {
	for _, spec := range []string{"", "owner//repo/main/a", "owner/repo/main/../a", "owner/repo/./a"} {
		if _, err := splitSpec(spec); err == nil {
			t.Errorf("splitSpec(%q) succeeded, want error", spec)
		}
	}
}

func TestResolveDest(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		dest string
		name string
		want string
	}{
		{".", "a.txt", "a.txt"},
		{dir + string(os.PathSeparator), "a.txt", filepath.Join(dir, "a.txt")},
		{dir, "a.txt", filepath.Join(dir, "a.txt")},
		{filepath.Join(dir, "custom.txt"), "a.txt", filepath.Join(dir, "custom.txt")},
	}
	for _, c := range cases {
		if got := resolveDest(c.dest, c.name); got != c.want {
			t.Errorf("resolveDest(%q, %q) = %q, want %q", c.dest, c.name, got, c.want)
		}
	}
}

func testArchive(t *testing.T) []byte {
	t.Helper()
	return makeArchive(t, []tarEntry{
		{name: "repo-main/README.md", body: "readme"},
		{name: "repo-main/dir/", dir: true},
		{name: "repo-main/dir/a.txt", body: "hello"},
		{name: "repo-main/dir/sub/", dir: true},
		{name: "repo-main/dir/sub/b.txt", body: "world"},
	})
}

func TestExtractFile(t *testing.T) {
	out := t.TempDir()
	err := extractTarArchive(bytes.NewReader(testArchive(t)), "owner", "repo", "main", "dir/a.txt", out, false)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hello" {
		t.Fatalf("got %q, want %q", data, "hello")
	}
}

func TestExtractDirectoryRequiresRecursive(t *testing.T) {
	out := t.TempDir()
	err := extractTarArchive(bytes.NewReader(testArchive(t)), "owner", "repo", "main", "dir", out, false)
	if err == nil || !strings.Contains(err.Error(), "use -r") {
		t.Fatalf("err = %v, want directory error", err)
	}
	if _, statErr := os.Stat(filepath.Join(out, "dir")); !os.IsNotExist(statErr) {
		t.Fatalf("directory should not have been created, stat err = %v", statErr)
	}
}

func TestExtractDirectoryRequiresRecursiveWithoutDirEntry(t *testing.T) {
	archive := makeArchive(t, []tarEntry{{name: "repo-main/dir/a.txt", body: "hello"}})
	out := t.TempDir()
	err := extractTarArchive(bytes.NewReader(archive), "owner", "repo", "main", "dir", out, false)
	if err == nil || !strings.Contains(err.Error(), "use -r") {
		t.Fatalf("err = %v, want directory error", err)
	}
}

func TestExtractDirectoryRecursive(t *testing.T) {
	out := t.TempDir()
	err := extractTarArchive(bytes.NewReader(testArchive(t)), "owner", "repo", "main", "dir", out, true)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		filepath.Join("dir", "a.txt"):        "hello",
		filepath.Join("dir", "sub", "b.txt"): "world",
	} {
		data, err := os.ReadFile(filepath.Join(out, name))
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != want {
			t.Errorf("%s = %q, want %q", name, data, want)
		}
	}
}

func TestExtractWholeBranchRecursive(t *testing.T) {
	out := t.TempDir()
	err := extractTarArchive(bytes.NewReader(testArchive(t)), "owner", "repo", "main", "", out, true)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "dir", "sub", "b.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "world" {
		t.Fatalf("got %q, want %q", data, "world")
	}
}

func TestDownloadRawHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/owner/repo/main/my%20file.txt" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("User-Agent") != userAgent {
			t.Errorf("User-Agent = %q, want %q", r.Header.Get("User-Agent"), userAgent)
		}
		io.WriteString(w, "hello raw")
	}))
	defer srv.Close()
	orig := rawBaseURL
	rawBaseURL = srv.URL
	defer func() { rawBaseURL = orig }()

	out := filepath.Join(t.TempDir(), "out.txt")
	if err := downloadRaw("owner/repo/main/my file.txt", out, downloadOptions{}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hello raw" {
		t.Fatalf("got %q, want %q", data, "hello raw")
	}
}

func TestDownloadRawHTTPNotFound(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	orig := rawBaseURL
	rawBaseURL = srv.URL
	defer func() { rawBaseURL = orig }()

	out := filepath.Join(t.TempDir(), "out.txt")
	if err := downloadRaw("owner/repo/main/missing.txt", out, downloadOptions{}); err == nil {
		t.Fatal("expected error for 404")
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("destination should not exist, stat err = %v", err)
	}
}

func TestDownloadCodeloadHTTP(t *testing.T) {
	archive := gzipData(t, testArchive(t))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/owner/repo/tar.gz/refs/heads/main" {
			http.NotFound(w, r)
			return
		}
		w.Write(archive)
	}))
	defer srv.Close()
	orig := codeloadBaseURL
	codeloadBaseURL = srv.URL
	defer func() { codeloadBaseURL = orig }()

	out := t.TempDir()
	if err := downloadFromCodeload("owner/repo/main/dir/a.txt", out, false, downloadOptions{}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hello" {
		t.Fatalf("got %q, want %q", data, "hello")
	}

	whole := t.TempDir()
	if err := downloadFromCodeload("owner/repo/main", whole, false, downloadOptions{}); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(filepath.Join(whole, "repo-main.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(saved, archive) {
		t.Fatal("saved archive does not match response body")
	}
}

func TestParseDelay(t *testing.T) {
	cases := map[string]time.Duration{
		"0":     0,
		"2":     2 * time.Second,
		"0.5":   500 * time.Millisecond,
		"500ms": 500 * time.Millisecond,
	}
	for in, want := range cases {
		got, err := parseDelay(in)
		if err != nil {
			t.Errorf("parseDelay(%q) error: %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("parseDelay(%q) = %v, want %v", in, got, want)
		}
	}
	for _, in := range []string{"", "abc", "-1", "-1s"} {
		if _, err := parseDelay(in); err == nil {
			t.Errorf("parseDelay(%q) succeeded, want error", in)
		}
	}
}

func TestIsRetryable(t *testing.T) {
	retryable := []error{
		&statusError{code: http.StatusInternalServerError},
		&statusError{code: http.StatusTooManyRequests},
		io.ErrUnexpectedEOF,
		gzip.ErrChecksum,
		&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED},
		&url.Error{Op: "Get", URL: "https://example.invalid", Err: &net.DNSError{IsNotFound: true}},
	}
	for _, err := range retryable {
		if !isRetryable(err) {
			t.Errorf("isRetryable(%v) = false, want true", err)
		}
	}
	notRetryable := []error{
		&statusError{code: http.StatusNotFound},
		&os.PathError{Op: "write", Path: "a", Err: syscall.ENOSPC},
		&os.PathError{Op: "open", Path: "a", Err: syscall.EACCES},
		&os.LinkError{Op: "rename", Old: "a", New: "b", Err: syscall.ENOSPC},
	}
	for _, err := range notRetryable {
		if isRetryable(err) {
			t.Errorf("isRetryable(%v) = true, want false", err)
		}
	}
}

func TestWithRetryDelay(t *testing.T) {
	orig := sleep
	var waits []time.Duration
	sleep = func(d time.Duration) { waits = append(waits, d) }
	defer func() { sleep = orig }()

	calls := 0
	err := withRetry(retryConfig{retries: 2, delay: 5 * time.Second}, func() error {
		calls++
		if calls < 3 {
			return io.ErrUnexpectedEOF
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want 3", calls)
	}
	if len(waits) != 2 || waits[0] != 5*time.Second || waits[1] != 5*time.Second {
		t.Fatalf("waits = %v, want two 5s waits", waits)
	}
}

func TestRetryLimit(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	orig := rawBaseURL
	rawBaseURL = srv.URL
	defer func() { rawBaseURL = orig }()

	out := filepath.Join(t.TempDir(), "out.txt")
	err := downloadRaw("owner/repo/main/a.txt", out, downloadOptions{retry: retryConfig{retries: 2}})
	if err == nil {
		t.Fatal("expected error")
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
}

func TestNoRetryOn404(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		http.NotFound(w, r)
	}))
	defer srv.Close()
	orig := rawBaseURL
	rawBaseURL = srv.URL
	defer func() { rawBaseURL = orig }()

	out := filepath.Join(t.TempDir(), "out.txt")
	if err := downloadRaw("owner/repo/main/a.txt", out, downloadOptions{retry: retryConfig{retries: 3}}); err == nil {
		t.Fatal("expected error")
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
}

func TestRunRetryFlags(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts < 3 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		io.WriteString(w, "ok")
	}))
	defer srv.Close()
	orig := rawBaseURL
	rawBaseURL = srv.URL
	defer func() { rawBaseURL = orig }()

	out := filepath.Join(t.TempDir(), "out.txt")
	err := run([]string{"raw", "--retry", "2", "--retry-delay=0", "owner/repo/main/a.txt", out})
	if err != nil {
		t.Fatal(err)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "ok" {
		t.Fatalf("got %q, want %q", data, "ok")
	}
}

func TestRunInvalidRetryFlags(t *testing.T) {
	for _, args := range [][]string{
		{"raw", "--retry", "x", "owner/repo/main/a.txt"},
		{"raw", "--retry", "-1", "owner/repo/main/a.txt"},
		{"raw", "--retry"},
		{"raw", "--retry-delay", "bad", "owner/repo/main/a.txt"},
		{"raw", "--retry-delay=-1s", "owner/repo/main/a.txt"},
	} {
		if err := run(args); err == nil {
			t.Errorf("run(%q) succeeded, want error", args)
		}
	}
}

func testPayload(n int) []byte {
	p := make([]byte, n)
	for i := range p {
		p[i] = byte((i*7 + 11) % 251)
	}
	return p
}

func serveRange(w http.ResponseWriter, r *http.Request, payload []byte, starts *[]int64) {
	start := int64(0)
	if h := r.Header.Get("Range"); h != "" {
		v := strings.TrimSuffix(strings.TrimPrefix(h, "bytes="), "-")
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			http.Error(w, "bad range", http.StatusBadRequest)
			return
		}
		start = n
	}
	if starts != nil {
		*starts = append(*starts, start)
	}
	size := int64(len(payload))
	w.Header().Set("Accept-Ranges", "bytes")
	if start >= size {
		w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(size, 10))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	w.Header().Set("Content-Length", strconv.FormatInt(size-start, 10))
	if start > 0 {
		w.Header().Set("Content-Range", "bytes "+strconv.FormatInt(start, 10)+"-"+
			strconv.FormatInt(size-1, 10)+"/"+strconv.FormatInt(size, 10))
		w.WriteHeader(http.StatusPartialContent)
	}
	w.Write(payload[start:])
}

func TestResumeTrimsTailAndContinues(t *testing.T) {
	payload := testPayload(1024 * 1024)
	good := int64(768 * 1024)
	corrupt := int64(100 * 1024)
	partial := append([]byte{}, payload[:good-corrupt]...)
	partial = append(partial, make([]byte, corrupt)...)

	var starts []int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveRange(w, r, payload, &starts)
	}))
	defer srv.Close()
	orig := rawBaseURL
	rawBaseURL = srv.URL
	defer func() { rawBaseURL = orig }()

	out := filepath.Join(t.TempDir(), "big.bin")
	if err := os.WriteFile(out+".part", partial, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := downloadRaw("owner/repo/main/big.bin", out, downloadOptions{resume: true}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("resumed file does not match payload")
	}
	wantStart := good - resumeOverlap
	if len(starts) != 1 || starts[0] != wantStart {
		t.Fatalf("range starts = %v, want [%d]", starts, wantStart)
	}
	if _, err := os.Stat(out + ".part"); !os.IsNotExist(err) {
		t.Fatalf("partial file should be gone, stat err = %v", err)
	}
}

func TestRunResumeFlag(t *testing.T) {
	payload := testPayload(400 * 1024)
	var starts []int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveRange(w, r, payload, &starts)
	}))
	defer srv.Close()
	orig := rawBaseURL
	rawBaseURL = srv.URL
	defer func() { rawBaseURL = orig }()

	out := filepath.Join(t.TempDir(), "big.bin")
	if err := os.WriteFile(out+".part", payload[:300*1024], 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"raw", "-C", "owner/repo/main/big.bin", out}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("resumed file does not match payload")
	}
	wantStart := int64(300*1024) - resumeOverlap
	if len(starts) != 1 || starts[0] != wantStart {
		t.Fatalf("range starts = %v, want [%d]", starts, wantStart)
	}
}

func TestResumeRestartsWithIgnoredRange(t *testing.T) {
	payload := testPayload(400 * 1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Write(payload)
	}))
	defer srv.Close()
	orig := rawBaseURL
	rawBaseURL = srv.URL
	defer func() { rawBaseURL = orig }()

	out := filepath.Join(t.TempDir(), "big.bin")
	if err := os.WriteFile(out+".part", payload[:300*1024], 0o644); err != nil {
		t.Fatal(err)
	}
	if err := downloadRaw("owner/repo/main/big.bin", out, downloadOptions{resume: true}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("file does not match payload after server ignored Range")
	}
}

func TestResumeRestartsOnWrongContentRange(t *testing.T) {
	payload := testPayload(400 * 1024)
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			w.Header().Set("Content-Range", "bytes 0-9/"+strconv.Itoa(len(payload)))
			w.Header().Set("Content-Length", "10")
			w.WriteHeader(http.StatusPartialContent)
			w.Write([]byte("wrongrange"))
			return
		}
		serveRange(w, r, payload, nil)
	}))
	defer srv.Close()
	orig := rawBaseURL
	rawBaseURL = srv.URL
	defer func() { rawBaseURL = orig }()

	out := filepath.Join(t.TempDir(), "big.bin")
	if err := os.WriteFile(out+".part", payload[:300*1024], 0o644); err != nil {
		t.Fatal(err)
	}
	if err := downloadRaw("owner/repo/main/big.bin", out, downloadOptions{resume: true}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("file does not match payload after range mismatch")
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
}

func TestResumeRetryAfterDrop(t *testing.T) {
	payload := testPayload(1024 * 1024)
	var starts []int64
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.Write(payload[:600*1024])
			w.(http.Flusher).Flush()
			return
		}
		serveRange(w, r, payload, &starts)
	}))
	defer srv.Close()
	orig := rawBaseURL
	rawBaseURL = srv.URL
	defer func() { rawBaseURL = orig }()

	out := filepath.Join(t.TempDir(), "big.bin")
	err := downloadRaw("owner/repo/main/big.bin", out, downloadOptions{
		resume: true,
		retry:  retryConfig{retries: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("file does not match payload after retry")
	}
	wantStart := int64(600*1024) - resumeOverlap
	if attempts != 2 || len(starts) != 1 || starts[0] != wantStart {
		t.Fatalf("attempts=%d starts=%v, want 2 attempts and start %d", attempts, starts, wantStart)
	}
}

func TestTrimPartialTailFloor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(5 * 1024 * 1024); err != nil {
		t.Fatal(err)
	}
	f.Close()

	floor := int64(5*1024*1024 - 100*1024)
	if got := trimPartialTail(path, floor); got != floor {
		t.Fatalf("trimPartialTail = %d, want %d", got, floor)
	}
	if got := fileSize(path); got != floor {
		t.Fatalf("file size = %d, want %d", got, floor)
	}
}

func TestResumeCodeloadExtraction(t *testing.T) {
	big := make([]byte, 600*1024)
	if _, err := rand.New(rand.NewSource(1)).Read(big); err != nil {
		t.Fatal(err)
	}
	archive := gzipData(t, makeArchive(t, []tarEntry{
		{name: "repo-main/big/", dir: true},
		{name: "repo-main/big/data.bin", body: string(big)},
	}))
	var starts []int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveRange(w, r, archive, &starts)
	}))
	defer srv.Close()
	orig := codeloadBaseURL
	codeloadBaseURL = srv.URL
	defer func() { codeloadBaseURL = orig }()

	out := t.TempDir()
	work := codeloadWorkPath(out, "big/data.bin", "owner", "repo", "main")
	partial := archive[:len(archive)-100*1024]
	if err := os.WriteFile(work+".part", partial, 0o644); err != nil {
		t.Fatal(err)
	}
	err := downloadFromCodeload("owner/repo/main/big/data.bin", out, false, downloadOptions{resume: true})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(out, "data.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, big) {
		t.Fatal("extracted file does not match payload")
	}
	wantStart := int64(len(partial)) - resumeOverlap
	if len(starts) != 1 || starts[0] != wantStart {
		t.Fatalf("range starts = %v, want [%d]", starts, wantStart)
	}
	for _, p := range []string{work, work + ".part"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("work file %s should be gone, stat err = %v", p, err)
		}
	}
}

func TestHelpForms(t *testing.T) {
	for _, args := range [][]string{{"-h"}, {"--help"}, {"help"}} {
		if err := run(args); !errors.Is(err, errHelp) {
			t.Errorf("run(%q) = %v, want errHelp", args, err)
		}
	}
	for _, flag := range []string{"gurl release", "-h, --help", "-V, --version", "-v, --verbose", "--proxy", "--skip-ssl", "--allow-downgrade", "-s, --silent", "--dry-run", "-y, --yes", "--sha256"} {
		if !strings.Contains(usage, flag) {
			t.Errorf("usage should mention %s", flag)
		}
	}
}

func TestVersion(t *testing.T) {
	for _, flag := range []string{"-V", "--version"} {
		output, err := captureStdout(t, func() error {
			return run([]string{flag})
		})
		if err != nil {
			t.Fatal(err)
		}
		if output != "gurl "+version+"\n" {
			t.Fatalf("version output = %q, want %q", output, "gurl "+version+"\n")
		}
	}
}

func TestVerbose(t *testing.T) {
	payload := []byte("verbose")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(payload)
	}))
	defer srv.Close()
	orig := rawBaseURL
	rawBaseURL = srv.URL
	defer func() { rawBaseURL = orig }()

	out := filepath.Join(t.TempDir(), "a.txt")
	output, err := captureStdout(t, func() error {
		return run([]string{"raw", "-v", "owner/repo/main/a.txt", out})
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, "GET "+srv.URL+"/owner/repo/main/a.txt") ||
		!strings.Contains(output, "HTTP 200 OK") {
		t.Fatalf("verbose output = %q", output)
	}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return fmt.Sprintf("%x", sum)
}

func TestParseProxy(t *testing.T) {
	for _, in := range []string{
		"http://127.0.0.1:8080",
		"https://proxy.example:443",
		"socks5://user:pass@127.0.0.1:1080",
	} {
		if _, err := parseProxy(in); err != nil {
			t.Errorf("parseProxy(%q) error: %v", in, err)
		}
	}
	for _, in := range []string{"", "127.0.0.1:8080", "ftp://proxy", "http://", "socks5h://127.0.0.1:1080"} {
		if _, err := parseProxy(in); err == nil {
			t.Errorf("parseProxy(%q) succeeded, want error", in)
		}
	}
}

func TestParseSHA256(t *testing.T) {
	sum := sha256Hex([]byte("hello"))
	if got, err := parseSHA256(sum); err != nil || got != sum {
		t.Fatalf("parseSHA256(%q) = %q, %v", sum, got, err)
	}
	if got, err := parseSHA256("SHA256:" + strings.ToUpper(sum)); err != nil || got != sum {
		t.Fatalf("parseSHA256 with prefix uppercase = %q, %v", got, err)
	}
	for _, in := range []string{"", "abc", strings.Repeat("g", 64), sum + "0"} {
		if _, err := parseSHA256(in); err == nil {
			t.Errorf("parseSHA256(%q) succeeded, want error", in)
		}
	}
}

func TestBuildHTTPClient(t *testing.T) {
	proxy, err := parseProxy("http://127.0.0.1:8080")
	if err != nil {
		t.Fatal(err)
	}
	client := buildHTTPClient(proxy, true, false)
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatal("transport is not *http.Transport")
	}
	if transport.TLSClientConfig == nil || !transport.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("InsecureSkipVerify should be true")
	}
	req, err := http.NewRequest(http.MethodGet, "http://example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := transport.Proxy(req)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.String() != proxy.String() {
		t.Fatalf("proxy = %v, want %v", got, proxy)
	}

	plain := buildHTTPClient(nil, false, false)
	plainTransport := plain.Transport.(*http.Transport)
	if plainTransport.TLSClientConfig != nil && plainTransport.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("InsecureSkipVerify should be false by default")
	}
}

func TestConfirmSkipSSL(t *testing.T) {
	orig := promptConfirm
	defer func() { promptConfirm = orig }()

	called := false
	promptConfirm = func(string) (string, error) {
		called = true
		return "n", nil
	}
	if err := confirmSkipSSL(true); err != nil {
		t.Fatalf("confirmSkipSSL(true) = %v", err)
	}
	if called {
		t.Fatal("--yes should not prompt")
	}

	for _, answer := range []string{"y", "Y"} {
		promptConfirm = func(string) (string, error) { return answer, nil }
		if err := confirmSkipSSL(false); err != nil {
			t.Errorf("answer %q: %v", answer, err)
		}
	}
	for _, answer := range []string{"n", "", "no"} {
		promptConfirm = func(string) (string, error) { return answer, nil }
		if err := confirmSkipSSL(false); err == nil {
			t.Errorf("answer %q should be refused", answer)
		}
	}
	promptConfirm = func(string) (string, error) { return "", io.EOF }
	if err := confirmSkipSSL(false); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Errorf("EOF err = %v, want hint about --yes", err)
	}
}

func TestRunSkipSSLRefused(t *testing.T) {
	orig := promptConfirm
	promptConfirm = func(string) (string, error) { return "n", nil }
	defer func() { promptConfirm = orig }()

	out := filepath.Join(t.TempDir(), "a.txt")
	err := run([]string{"raw", "--skip-ssl", "owner/repo/main/a.txt", out})
	if err == nil || !strings.Contains(err.Error(), "not confirmed") {
		t.Fatalf("err = %v, want not confirmed", err)
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Fatalf("file should not be created, stat err = %v", statErr)
	}
}

func TestRunWithProxy(t *testing.T) {
	proxied := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied = true
		if r.Host != "raw.example.invalid" {
			t.Errorf("r.Host = %q", r.Host)
		}
		io.WriteString(w, "via proxy")
	}))
	defer srv.Close()
	orig := rawBaseURL
	rawBaseURL = "http://raw.example.invalid"
	defer func() { rawBaseURL = orig }()

	out := filepath.Join(t.TempDir(), "a.txt")
	if err := run([]string{"raw", "--proxy", srv.URL, "owner/repo/main/a.txt", out}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "via proxy" || !proxied {
		t.Fatalf("data=%q proxied=%v", data, proxied)
	}
}

func TestDownloadRawSHA256(t *testing.T) {
	payload := []byte("hello sha256")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(payload)
	}))
	defer srv.Close()
	orig := rawBaseURL
	rawBaseURL = srv.URL
	defer func() { rawBaseURL = orig }()

	out := filepath.Join(t.TempDir(), "a.txt")
	if err := downloadRaw("owner/repo/main/a.txt", out, downloadOptions{sha256: sha256Hex(payload)}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(out); err != nil {
		t.Fatal(err)
	}

	if err := downloadRaw("owner/repo/main/a.txt", out, downloadOptions{sha256: strings.Repeat("0", 64)}); err == nil ||
		!strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("err = %v, want sha256 mismatch", err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("mismatched file should be removed, stat err = %v", err)
	}
}

func TestCodeloadSHA256(t *testing.T) {
	archive := gzipData(t, testArchive(t))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(archive)
	}))
	defer srv.Close()
	orig := codeloadBaseURL
	codeloadBaseURL = srv.URL
	defer func() { codeloadBaseURL = orig }()

	out := t.TempDir()
	want := sha256Hex([]byte("hello"))
	if err := downloadFromCodeload("owner/repo/main/dir/a.txt", out, false,
		downloadOptions{sha256: want}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out, "a.txt")); err != nil {
		t.Fatal(err)
	}

	if err := downloadFromCodeload("owner/repo/main/dir/a.txt", out, false,
		downloadOptions{sha256: strings.Repeat("0", 64)}); err == nil ||
		!strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("err = %v, want sha256 mismatch", err)
	}
	if _, err := os.Stat(filepath.Join(out, "a.txt")); !os.IsNotExist(err) {
		t.Fatalf("mismatched file should be removed, stat err = %v", err)
	}
}

func TestRunSHA256WithRecursiveRejected(t *testing.T) {
	err := run([]string{"codeload", "-r", "--sha256", strings.Repeat("a", 64), "owner/repo/main/dir"})
	if err == nil || !strings.Contains(err.Error(), "--sha256 cannot be used with -r") {
		t.Fatalf("err = %v", err)
	}
}

func TestReleaseURL(t *testing.T) {
	cases := []struct {
		owner, repo, tag, asset string
		want                    string
	}{
		{"o", "r", "latest", "gurl.exe", "https://github.com/o/r/releases/latest/download/gurl.exe"},
		{"o", "r", "v0.1.0", "gurl-linux-amd64", "https://github.com/o/r/releases/download/v0.1.0/gurl-linux-amd64"},
		{"o", "r", "release/1.0", "my asset.zip", "https://github.com/o/r/releases/download/release/1.0/my%20asset.zip"},
	}
	for _, c := range cases {
		if got := releaseURL(c.owner, c.repo, c.tag, c.asset); got != c.want {
			t.Errorf("releaseURL(%q,%q,%q,%q) = %q, want %q", c.owner, c.repo, c.tag, c.asset, got, c.want)
		}
	}
}

func TestParseReleaseSpec(t *testing.T) {
	cases := []struct {
		spec                    string
		owner, repo, tag, asset string
	}{
		{"o/r/a.txt", "o", "r", "latest", "a.txt"},
		{"o/r/v1/a.txt", "o", "r", "v1", "a.txt"},
		{"o/r/release/1.0/a.txt", "o", "r", "release/1.0", "a.txt"},
	}
	for _, c := range cases {
		owner, repo, tag, asset, err := parseReleaseSpec(c.spec)
		if err != nil {
			t.Errorf("parseReleaseSpec(%q): %v", c.spec, err)
			continue
		}
		if owner != c.owner || repo != c.repo || tag != c.tag || asset != c.asset {
			t.Errorf("parseReleaseSpec(%q) = %q,%q,%q,%q", c.spec, owner, repo, tag, asset)
		}
	}
	for _, spec := range []string{"", "o/r", "o//r/a"} {
		if _, _, _, _, err := parseReleaseSpec(spec); err == nil {
			t.Errorf("parseReleaseSpec(%q) succeeded, want error", spec)
		}
	}
}

func TestDownloadRelease(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/o/r/releases/latest/download/my%20asset.bin":
			io.WriteString(w, "latest bytes")
		case "/o/r/releases/download/v1/a.txt":
			io.WriteString(w, "v1")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	orig := releaseBaseURL
	releaseBaseURL = srv.URL
	defer func() { releaseBaseURL = orig }()

	out := t.TempDir()
	if err := downloadRelease("o/r/my asset.bin", out, downloadOptions{}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "my asset.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "latest bytes" {
		t.Fatalf("got %q", data)
	}

	custom := filepath.Join(out, "custom.txt")
	if err := downloadRelease("o/r/v1/a.txt", custom, downloadOptions{}); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(custom)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "v1" {
		t.Fatalf("got %q", data)
	}
}

func TestReleaseRedirectResume(t *testing.T) {
	payload := testPayload(400 * 1024)
	var starts []int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/o/r/releases/download/v1/big.bin":
			http.Redirect(w, r, "/assets/big.bin", http.StatusFound)
		case "/assets/big.bin":
			serveRange(w, r, payload, &starts)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	orig := releaseBaseURL
	releaseBaseURL = srv.URL
	defer func() { releaseBaseURL = orig }()

	out := filepath.Join(t.TempDir(), "big.bin")
	if err := os.WriteFile(out+".part", payload[:300*1024], 0o644); err != nil {
		t.Fatal(err)
	}
	if err := downloadRelease("o/r/v1/big.bin", out, downloadOptions{resume: true}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("resumed file does not match payload")
	}
	wantStart := int64(300*1024) - resumeOverlap
	if len(starts) != 1 || starts[0] != wantStart {
		t.Fatalf("range starts = %v, want [%d]", starts, wantStart)
	}
}

func TestRunReleaseRecursiveRejected(t *testing.T) {
	err := run([]string{"release", "-r", "o/r/a.txt"})
	if err == nil || !strings.Contains(err.Error(), "-r is only supported by codeload") {
		t.Fatalf("err = %v", err)
	}
}

func TestCheckRedirectRejectsHTTPSDowngrade(t *testing.T) {
	hit := false
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		io.WriteString(w, "insecure")
	}))
	defer httpSrv.Close()
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, httpSrv.URL+"/downgrade", http.StatusFound)
	}))
	defer tlsSrv.Close()

	client := buildHTTPClient(nil, true, false)
	if _, err := client.Get(tlsSrv.URL); err == nil ||
		!strings.Contains(err.Error(), "refusing redirect from https to http") {
		t.Fatalf("err = %v, want https downgrade refusal", err)
	}
	if hit {
		t.Fatal("downgraded HTTP target should not be requested")
	}
}

func TestCheckRedirectAllowsHTTPS(t *testing.T) {
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/final", http.StatusFound)
			return
		}
		io.WriteString(w, "secure ok")
	}))
	defer tlsSrv.Close()

	client := buildHTTPClient(nil, true, false)
	resp, err := client.Get(tlsSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "secure ok" {
		t.Fatalf("got %q", data)
	}
}

func TestCheckRedirectLimit(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/next", http.StatusFound)
	}))
	defer srv.Close()

	client := buildHTTPClient(nil, false, false)
	if _, err := client.Get(srv.URL); err == nil ||
		!strings.Contains(err.Error(), "stopped after 10 redirects") {
		t.Fatalf("err = %v, want redirect limit error", err)
	}
}

func TestCheckRedirectAllowsDowngradeWithFlag(t *testing.T) {
	hit := false
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		io.WriteString(w, "insecure")
	}))
	defer httpSrv.Close()
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, httpSrv.URL+"/downgrade", http.StatusFound)
	}))
	defer tlsSrv.Close()

	client := buildHTTPClient(nil, true, true)
	resp, err := client.Get(tlsSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "insecure" || !hit {
		t.Fatalf("data=%q hit=%v", data, hit)
	}
}

func TestCheckRedirectRejectsUnsupportedScheme(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "ftp://example.com/file", http.StatusFound)
	}))
	defer srv.Close()

	client := buildHTTPClient(nil, false, true)
	if _, err := client.Get(srv.URL); err == nil ||
		!strings.Contains(err.Error(), "unsupported scheme") {
		t.Fatalf("err = %v, want unsupported scheme error", err)
	}
}

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	orig := stdout
	var buf bytes.Buffer
	stdout = &buf
	defer func() { stdout = orig }()
	err := fn()
	return buf.String(), err
}

func TestDryRunRaw(t *testing.T) {
	origRaw := rawBaseURL
	rawBaseURL = "http://raw.example.invalid"
	defer func() { rawBaseURL = origRaw }()

	out := filepath.Join(t.TempDir(), "a.txt")
	output, err := captureStdout(t, func() error {
		return run([]string{"raw", "--dry-run", "owner/repo/main/a.txt", out})
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, "GET http://raw.example.invalid/owner/repo/main/a.txt") {
		t.Fatalf("missing GET line in output: %q", output)
	}
	if !strings.Contains(output, "SAVE "+out) {
		t.Fatalf("missing SAVE line in output: %q", output)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("dry-run should not create file, stat err = %v", err)
	}
}

func TestDryRunCodeload(t *testing.T) {
	out := t.TempDir()
	output, err := captureStdout(t, func() error {
		return run([]string{"codeload", "--dry-run", "-r", "owner/repo/main/dir", out + string(os.PathSeparator)})
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, "GET https://codeload.github.com/owner/repo/tar.gz/refs/heads/main") {
		t.Fatalf("missing GET line in output: %q", output)
	}
	if !strings.Contains(output, "EXTRACT dir/ (recursive) -> "+filepath.Join(out, "dir")) {
		t.Fatalf("missing EXTRACT line in output: %q", output)
	}
	if _, err := os.Stat(filepath.Join(out, "dir")); !os.IsNotExist(err) {
		t.Fatalf("dry-run should not create directory, stat err = %v", err)
	}
}

func TestSilentSuppressesOutput(t *testing.T) {
	payload := []byte("hi")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(payload)
	}))
	defer srv.Close()
	orig := rawBaseURL
	rawBaseURL = srv.URL
	defer func() { rawBaseURL = orig }()

	out := filepath.Join(t.TempDir(), "a.txt")
	output, err := captureStdout(t, func() error {
		return run([]string{"raw", "-s", "owner/repo/main/a.txt", out})
	})
	if err != nil {
		t.Fatal(err)
	}
	if output != "" {
		t.Fatalf("silent output = %q, want empty", output)
	}
	if _, err := os.Stat(out); err != nil {
		t.Fatal(err)
	}

	out2 := filepath.Join(t.TempDir(), "a.txt")
	output, err = captureStdout(t, func() error {
		return run([]string{"raw", "owner/repo/main/a.txt", out2})
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, "saved "+out2) {
		t.Fatalf("output = %q, want saved line", output)
	}
}

func TestDryRunSkipSSLNoPrompt(t *testing.T) {
	origPrompt := promptConfirm
	called := false
	promptConfirm = func(string) (string, error) {
		called = true
		return "", nil
	}
	defer func() { promptConfirm = origPrompt }()

	origRaw := rawBaseURL
	rawBaseURL = "http://raw.example.invalid"
	defer func() { rawBaseURL = origRaw }()

	out := filepath.Join(t.TempDir(), "a.txt")
	output, err := captureStdout(t, func() error {
		return run([]string{"raw", "--dry-run", "--skip-ssl", "owner/repo/main/a.txt", out})
	})
	if err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("dry-run should not prompt for --skip-ssl")
	}
	if !strings.Contains(output, "GET ") {
		t.Fatalf("output = %q, want GET line", output)
	}
}

func TestProgressKnownTotal(t *testing.T) {
	var buf bytes.Buffer
	start := time.Unix(0, 0)
	now := start.Add(2 * time.Second)
	p := newProgressWriter(&buf, 100, 0)
	p.start = start
	p.now = func() time.Time { return now }

	p.Write(make([]byte, 50))
	if !strings.Contains(buf.String(), "["+strings.Repeat("#", 15)+strings.Repeat("-", 15)+"]") {
		t.Fatalf("missing 50%% bar: %q", buf.String())
	}
	if !strings.Contains(buf.String(), "50%") || !strings.Contains(buf.String(), "25 B/s") ||
		!strings.Contains(buf.String(), "ETA 0:02") {
		t.Fatalf("unexpected progress: %q", buf.String())
	}

	now = start.Add(4 * time.Second)
	p.Write(make([]byte, 50))
	p.Finish()
	if !strings.Contains(buf.String(), "100%") || !strings.Contains(buf.String(), "ETA 0:00") {
		t.Fatalf("unexpected final progress: %q", buf.String())
	}
	if !strings.HasSuffix(buf.String(), "\n") {
		t.Fatalf("progress should end with newline: %q", buf.String())
	}
}

func TestProgressUnknownTotal(t *testing.T) {
	var buf bytes.Buffer
	start := time.Unix(0, 0)
	now := start.Add(time.Second)
	p := newProgressWriter(&buf, 0, 0)
	p.start = start
	p.now = func() time.Time { return now }

	p.Write(make([]byte, 2048))
	p.Finish()
	out := buf.String()
	if !strings.Contains(out, "downloading... 2.0 KiB 2.0 KiB/s") {
		t.Fatalf("unexpected progress: %q", out)
	}
}

func TestFormatProgressHelpers(t *testing.T) {
	byteCases := map[int64]string{
		0:           "0 B",
		1024:        "1.0 KiB",
		1536:        "1.5 KiB",
		1024 * 1024: "1.0 MiB",
	}
	for in, want := range byteCases {
		if got := formatBytes(in); got != want {
			t.Errorf("formatBytes(%d) = %q, want %q", in, got, want)
		}
	}
	etaCases := map[time.Duration]string{
		0:                  "0:00",
		3 * time.Second:    "0:03",
		65 * time.Second:   "1:05",
		3661 * time.Second: "1:01:01",
	}
	for in, want := range etaCases {
		if got := formatETA(in); got != want {
			t.Errorf("formatETA(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestDownloadProgressOutput(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), 4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Write(payload)
	}))
	defer srv.Close()
	origRaw := rawBaseURL
	rawBaseURL = srv.URL
	defer func() { rawBaseURL = origRaw }()
	origOut := progressOutput
	var buf bytes.Buffer
	progressOutput = &buf
	defer func() { progressOutput = origOut }()

	out := filepath.Join(t.TempDir(), "a.txt")
	if err := downloadRaw("owner/repo/main/a.txt", out, downloadOptions{progress: true}); err != nil {
		t.Fatal(err)
	}
	got := buf.String()
	if !strings.Contains(got, "#") || !strings.Contains(got, "100%") {
		t.Fatalf("progress output = %q", got)
	}
}

func TestRunWiresTerminalProgress(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), 4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Write(payload)
	}))
	defer srv.Close()
	origRaw := rawBaseURL
	rawBaseURL = srv.URL
	defer func() { rawBaseURL = origRaw }()
	origTerminal := stderrIsTerminal
	stderrIsTerminal = func() bool { return true }
	defer func() { stderrIsTerminal = origTerminal }()
	origOut := progressOutput
	var buf bytes.Buffer
	progressOutput = &buf
	defer func() { progressOutput = origOut }()

	out := filepath.Join(t.TempDir(), "a.txt")
	if _, err := captureStdout(t, func() error {
		return run([]string{"raw", "owner/repo/main/a.txt", out})
	}); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); !strings.Contains(got, "100%") {
		t.Fatalf("progress output = %q, want completed bar", got)
	}
}

func TestRunProgressDisabledCases(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), 4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Write(payload)
	}))
	defer srv.Close()
	origRaw := rawBaseURL
	rawBaseURL = srv.URL
	defer func() { rawBaseURL = origRaw }()
	origTerminal := stderrIsTerminal
	defer func() { stderrIsTerminal = origTerminal }()
	origOut := progressOutput
	defer func() { progressOutput = origOut }()

	cases := []struct {
		name     string
		terminal bool
		args     []string
	}{
		{"non-terminal", false, []string{"raw"}},
		{"silent", true, []string{"raw", "-s"}},
		{"dry-run", true, []string{"raw", "--dry-run"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stderrIsTerminal = func() bool { return tc.terminal }
			var buf bytes.Buffer
			progressOutput = &buf
			out := filepath.Join(t.TempDir(), "a.txt")
			args := append(append([]string{}, tc.args...), "owner/repo/main/a.txt", out)
			if _, err := captureStdout(t, func() error { return run(args) }); err != nil {
				t.Fatal(err)
			}
			if buf.Len() != 0 {
				t.Fatalf("progress output = %q, want empty", buf.String())
			}
		})
	}
}
