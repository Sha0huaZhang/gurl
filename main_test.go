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
	if err := downloadRaw("owner/repo/main/my file.txt", out); err != nil {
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
	if err := downloadRaw("owner/repo/main/missing.txt", out); err == nil {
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
	if err := downloadFromCodeload("owner/repo/main/dir/a.txt", out, false); err != nil {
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
	if err := downloadFromCodeload("owner/repo/main", whole, false); err != nil {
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
