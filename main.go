package main

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const userAgent = "gurl/0.1"

const usage = `usage:
  gurl raw OWNER/REPO/BRANCH/path/to/file [dest]
  gurl codeload [-r] OWNER/REPO/BRANCH[/path/to/file|dir] [dest]

dest defaults to . (current directory).
  -r, --recursive         extract a directory recursively (codeload only)
      --retry N           retry failed downloads up to N times (default 0)
      --retry-delay D     delay between retries, e.g. 2 or 500ms (default 1s)
`

var (
	errHelp         = errors.New("help requested")
	rawBaseURL      = "https://raw.githubusercontent.com"
	codeloadBaseURL = "https://codeload.github.com"
	httpClient      = http.DefaultClient
	sleep           = time.Sleep
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		if errors.Is(err, errHelp) {
			fmt.Print(usage)
			return
		}
		fmt.Fprintln(os.Stderr, "gurl:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	recursive := false
	retry := retryConfig{delay: time.Second}
	var positional []string
	flagsDone := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case flagsDone:
			positional = append(positional, a)
		case a == "--":
			flagsDone = true
		case a == "-r" || a == "--recursive":
			recursive = true
		case a == "-h" || a == "--help":
			return errHelp
		case a == "--retry" || strings.HasPrefix(a, "--retry="):
			value, next, err := flagValue(args, i, "--retry")
			if err != nil {
				return err
			}
			n, err := strconv.Atoi(value)
			if err != nil || n < 0 {
				return fmt.Errorf("invalid --retry value %q", value)
			}
			retry.retries = n
			i = next
		case a == "--retry-delay" || strings.HasPrefix(a, "--retry-delay="):
			value, next, err := flagValue(args, i, "--retry-delay")
			if err != nil {
				return err
			}
			d, err := parseDelay(value)
			if err != nil {
				return err
			}
			retry.delay = d
			i = next
		case strings.HasPrefix(a, "-"):
			return fmt.Errorf("unknown flag %q", a)
		default:
			positional = append(positional, a)
		}
	}
	if len(positional) < 2 {
		return errors.New("missing arguments\n" + usage)
	}
	if len(positional) > 3 {
		return errors.New("too many arguments")
	}

	cmd, spec := positional[0], positional[1]
	dest := "."
	if len(positional) == 3 {
		dest = positional[2]
	}

	switch cmd {
	case "raw":
		if recursive {
			return errors.New("-r is only supported by codeload")
		}
		return downloadRaw(spec, dest, retry)
	case "codeload":
		return downloadFromCodeload(spec, dest, recursive, retry)
	default:
		return fmt.Errorf("unknown subcommand %q\n%s", cmd, usage)
	}
}

func flagValue(args []string, i int, name string) (string, int, error) {
	a := args[i]
	if strings.HasPrefix(a, name+"=") {
		value := strings.TrimPrefix(a, name+"=")
		if value == "" {
			return "", i, fmt.Errorf("%s requires a value", name)
		}
		return value, i, nil
	}
	if i+1 >= len(args) {
		return "", i, fmt.Errorf("%s requires a value", name)
	}
	return args[i+1], i + 1, nil
}

func parseDelay(s string) (time.Duration, error) {
	if d, err := time.ParseDuration(s); err == nil {
		if d < 0 {
			return 0, fmt.Errorf("invalid --retry-delay value %q", s)
		}
		return d, nil
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		if f < 0 {
			return 0, fmt.Errorf("invalid --retry-delay value %q", s)
		}
		return time.Duration(f * float64(time.Second)), nil
	}
	return 0, fmt.Errorf("invalid --retry-delay value %q", s)
}

func splitSpec(spec string) ([]string, error) {
	parts := strings.Split(spec, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return nil, fmt.Errorf("invalid path %q", spec)
		}
	}
	return parts, nil
}

func escapePath(parts []string) string {
	escaped := make([]string, len(parts))
	for i, p := range parts {
		escaped[i] = url.PathEscape(p)
	}
	return strings.Join(escaped, "/")
}

func rawURL(parts []string) string {
	return rawBaseURL + "/" + escapePath(parts)
}

func codeloadArchiveURL(owner, repo, branch string) string {
	return codeloadBaseURL + "/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) +
		"/tar.gz/refs/heads/" + url.PathEscape(branch)
}

type retryConfig struct {
	retries int
	delay   time.Duration
}

type statusError struct {
	url    string
	code   int
	status string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("GET %s: %s", e.url, e.status)
}

func (e *statusError) Retryable() bool {
	return e.code == http.StatusRequestTimeout || e.code == http.StatusTooManyRequests || e.code >= 500
}

func isRetryable(err error) bool {
	if err == nil {
		return false
	}
	var se *statusError
	if errors.As(err, &se) {
		return se.Retryable()
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if errors.Is(err, gzip.ErrChecksum) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne)
}

func withRetry(cfg retryConfig, fn func() error) error {
	var err error
	for attempt := 0; ; attempt++ {
		err = fn()
		if err == nil {
			return nil
		}
		if attempt >= cfg.retries || !isRetryable(err) {
			return err
		}
		if cfg.delay > 0 {
			sleep(cfg.delay)
		}
	}
}

func get(link string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, link, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, &statusError{url: link, code: resp.StatusCode, status: resp.Status}
	}
	return resp, nil
}

func downloadRaw(spec, dest string, retry retryConfig) error {
	parts, err := splitSpec(spec)
	if err != nil {
		return err
	}
	if len(parts) < 4 {
		return errors.New("raw expects OWNER/REPO/BRANCH/path/to/file")
	}

	name := parts[len(parts)-1]
	out := resolveDest(dest, name)
	return withRetry(retry, func() error {
		resp, err := get(rawURL(parts))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		return writeFile(resp.Body, out, 0o644)
	})
}

func downloadFromCodeload(spec, dest string, recursive bool, retry retryConfig) error {
	parts, err := splitSpec(spec)
	if err != nil {
		return err
	}
	if len(parts) < 3 {
		return errors.New("codeload expects OWNER/REPO/BRANCH[/path]")
	}
	owner, repo, branch := parts[0], parts[1], parts[2]

	target := path.Clean(strings.Join(parts[3:], "/"))
	if len(parts) == 3 {
		target = ""
	}

	return withRetry(retry, func() error {
		resp, err := get(codeloadArchiveURL(owner, repo, branch))
		if err != nil {
			return err
		}
		defer resp.Body.Close()

		// No path given: download the whole archive unless -r asks to unpack it.
		if target == "" && !recursive {
			name := repo + "-" + branch + ".tar.gz"
			return writeFile(resp.Body, resolveDest(dest, name), 0o644)
		}

		gz, err := gzip.NewReader(resp.Body)
		if err != nil {
			return err
		}
		defer gz.Close()

		return extractTarArchive(gz, owner, repo, branch, target, dest, recursive)
	})
}

func extractTarArchive(r io.Reader, owner, repo, branch, target, dest string, recursive bool) error {
	if target == "" {
		if err := ensureDir(dest); err != nil {
			return err
		}
	}

	tr := tar.NewReader(r)
	root := repo + "-" + branch + "/"
	found := false

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		if !strings.HasPrefix(name, root) {
			continue
		}
		rel := strings.TrimSuffix(strings.TrimPrefix(name, root), "/")
		if rel == "" {
			continue
		}

		if target == "" {
			if err := extractWholeEntry(tr, hdr, dest, rel); err != nil {
				return err
			}
			found = true
			continue
		}

		switch {
		case rel == target:
			if hdr.FileInfo().IsDir() {
				if !recursive {
					return fmt.Errorf("%s is a directory; use -r to download it", target)
				}
				if err := ensureDir(dest); err != nil {
					return err
				}
				if err := os.MkdirAll(filepath.Join(dest, path.Base(target)), 0o755); err != nil {
					return err
				}
				found = true
				continue
			}
			if !hdr.FileInfo().Mode().IsRegular() {
				return fmt.Errorf("unsupported entry type for %s", hdr.Name)
			}
			out := resolveDest(dest, path.Base(target))
			return writeFile(tr, out, archivePerm(hdr))
		case strings.HasPrefix(rel, target+"/"):
			if !recursive {
				return fmt.Errorf("%s is a directory; use -r to download it", target)
			}
			sub := strings.TrimPrefix(rel, target+"/")
			if sub == "" {
				found = true
				continue
			}
			clean := path.Clean(sub)
			if clean == ".." || strings.HasPrefix(clean, "../") {
				return fmt.Errorf("unsafe path in archive: %q", hdr.Name)
			}
			if err := ensureDir(dest); err != nil {
				return err
			}
			out := filepath.Join(dest, path.Base(target), filepath.FromSlash(clean))
			if err := extractTo(tr, hdr, out); err != nil {
				return err
			}
			found = true
		}
	}

	if target != "" && !found {
		return fmt.Errorf("path %q not found in %s/%s@%s", target, owner, repo, branch)
	}
	return nil
}

func extractWholeEntry(r io.Reader, hdr *tar.Header, dest, rel string) error {
	clean := path.Clean(rel)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("unsafe path in archive: %q", hdr.Name)
	}
	out := filepath.Join(dest, filepath.FromSlash(clean))
	return extractTo(r, hdr, out)
}

func extractTo(r io.Reader, hdr *tar.Header, out string) error {
	if hdr.FileInfo().IsDir() {
		return os.MkdirAll(out, 0o755)
	}
	if !hdr.FileInfo().Mode().IsRegular() {
		fmt.Fprintf(os.Stderr, "gurl: skipping unsupported entry %s\n", hdr.Name)
		return nil
	}
	return writeFile(r, out, archivePerm(hdr))
}

func archivePerm(hdr *tar.Header) os.FileMode {
	if perm := hdr.FileInfo().Mode().Perm(); perm != 0 {
		return perm
	}
	return 0o644
}

func writeFile(r io.Reader, dest string, perm os.FileMode) error {
	if dest == "" {
		dest = "."
	}
	if perm == 0 {
		perm = 0o644
	}
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".gurl-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			os.Remove(tmpName)
		}
	}()

	if _, err := io.Copy(tmp, r); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dest); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func ensureDir(dest string) error {
	if dest == "" {
		dest = "."
	}
	info, err := os.Stat(dest)
	if err == nil {
		if !info.IsDir() {
			return fmt.Errorf("destination %q is not a directory", dest)
		}
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	return os.MkdirAll(dest, 0o755)
}

func resolveDest(dest, name string) string {
	if isDirDest(dest) {
		return filepath.Join(dest, filepath.FromSlash(name))
	}
	return dest
}

func isDirDest(dest string) bool {
	if dest == "" || dest == "." {
		return true
	}
	if n := len(dest); n > 0 && os.IsPathSeparator(dest[n-1]) {
		return true
	}
	info, err := os.Stat(dest)
	return err == nil && info.IsDir()
}
