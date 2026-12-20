package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
	if err := downloadRaw("owner/repo/main/my file.txt", out, retryConfig{}); err != nil {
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
	if err := downloadRaw("owner/repo/main/missing.txt", out, retryConfig{}); err == nil {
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
	if err := downloadFromCodeload("owner/repo/main/dir/a.txt", out, false, retryConfig{}); err != nil {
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
	if err := downloadFromCodeload("owner/repo/main", whole, false, retryConfig{}); err != nil {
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
	err := downloadRaw("owner/repo/main/a.txt", out, retryConfig{retries: 2})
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
	if err := downloadRaw("owner/repo/main/a.txt", out, retryConfig{retries: 3}); err == nil {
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
