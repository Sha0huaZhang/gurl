package main

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"crypto/tls"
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

const version = "0.2.1"

const userAgent = "gurl/" + version

const usage = `usage:
  gurl raw OWNER/REPO/BRANCH/path/to/file [dest]
  gurl codeload [-r] OWNER/REPO/BRANCH[/path/to/file|dir] [dest]
  gurl release OWNER/REPO[/TAG]/ASSET [dest]

dest defaults to . (current directory).
  -h, --help              show this help (also: gurl help)
  -V, --version           show version
  -v, --verbose           show detailed download information
  -r, --recursive         extract a directory recursively (codeload only)
  -C, --continue          resume interrupted downloads (like curl -C -)
      --retry N           retry failed downloads up to N times (default 0)
      --retry-delay D     delay between retries, e.g. 2 or 500ms (default 1s)
      --proxy URL         use HTTP/SOCKS5 proxy (http://, https://, socks5://)
      --skip-ssl          skip TLS certificate verification (insecure)
      --allow-downgrade   allow HTTPS to HTTP redirects (insecure)
  -s, --silent            suppress informational output
      --dry-run           print what would be downloaded without doing it
  -y, --yes               answer yes to prompts (e.g. --skip-ssl non-interactively)
      --sha256 HEX        verify the downloaded file's SHA-256
`

var (
	errHelp                   = errors.New("help requested")
	rawBaseURL                = "https://raw.githubusercontent.com"
	codeloadBaseURL           = "https://codeload.github.com"
	releaseBaseURL            = "https://github.com"
	stdout          io.Writer = os.Stdout
	sleep                     = time.Sleep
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
	resume := false
	verbose := false
	skipSSL := false
	allowDowngrade := false
	silent := false
	dryRun := false
	assumeYes := false
	var proxyURL *url.URL
	var sha256Sum string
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
		case a == "-C" || a == "--continue":
			resume = true
		case a == "-V" || a == "--version":
			fmt.Fprintln(stdout, "gurl "+version)
			return nil
		case a == "-v" || a == "--verbose":
			verbose = true
		case a == "--skip-ssl":
			skipSSL = true
		case a == "--allow-downgrade":
			allowDowngrade = true
		case a == "-s" || a == "--silent":
			silent = true
		case a == "--dry-run":
			dryRun = true
		case a == "-y" || a == "--yes":
			assumeYes = true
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
		case a == "--proxy" || strings.HasPrefix(a, "--proxy="):
			value, next, err := flagValue(args, i, "--proxy")
			if err != nil {
				return err
			}
			u, err := parseProxy(value)
			if err != nil {
				return err
			}
			proxyURL = u
			i = next
		case a == "--sha256" || strings.HasPrefix(a, "--sha256="):
			value, next, err := flagValue(args, i, "--sha256")
			if err != nil {
				return err
			}
			sum, err := parseSHA256(value)
			if err != nil {
				return err
			}
			sha256Sum = sum
			i = next
		case strings.HasPrefix(a, "-"):
			return fmt.Errorf("unknown flag %q", a)
		default:
			positional = append(positional, a)
		}
	}
	if len(positional) > 0 && positional[0] == "help" {
		return errHelp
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
	if cmd != "raw" && cmd != "codeload" && cmd != "release" {
		return fmt.Errorf("unknown subcommand %q\n%s", cmd, usage)
	}
	if cmd != "codeload" && recursive {
		return errors.New("-r is only supported by codeload")
	}
	if cmd == "codeload" && recursive && sha256Sum != "" {
		return errors.New("--sha256 cannot be used with -r")
	}

	if skipSSL && !dryRun {
		if err := confirmSkipSSL(assumeYes); err != nil {
			return err
		}
	}

	opts := downloadOptions{
		retry:    retry,
		resume:   resume,
		verbose:  verbose,
		sha256:   sha256Sum,
		silent:   silent,
		dryRun:   dryRun,
		progress: !silent && !dryRun && stderrIsTerminal(),
		client:   buildHTTPClient(proxyURL, skipSSL, allowDowngrade),
	}
	switch cmd {
	case "raw":
		return downloadRaw(spec, dest, opts)
	case "codeload":
		return downloadFromCodeload(spec, dest, recursive, opts)
	default:
		return downloadRelease(spec, dest, opts)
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

func parseProxy(value string) (*url.URL, error) {
	lower := strings.ToLower(value)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") &&
		!strings.HasPrefix(lower, "socks5://") {
		return nil, fmt.Errorf("invalid --proxy %q (expected http://, https://, or socks5://)", value)
	}
	u, err := url.Parse(value)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid --proxy %q", value)
	}
	return u, nil
}

func parseSHA256(value string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(value))
	v = strings.TrimPrefix(v, "sha256:")
	if len(v) != 64 {
		return "", fmt.Errorf("invalid --sha256 value %q (want 64 hex characters)", value)
	}
	for _, c := range v {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return "", fmt.Errorf("invalid --sha256 value %q (want 64 hex characters)", value)
		}
	}
	return v, nil
}

func buildHTTPClient(proxyURL *url.URL, skipSSL, allowDowngrade bool) *http.Client {
	var transport *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
	} else {
		transport = &http.Transport{Proxy: http.ProxyFromEnvironment}
	}
	if proxyURL != nil {
		transport.Proxy = http.ProxyURL(proxyURL)
	}
	if skipSSL {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return &http.Client{
		Transport:     transport,
		CheckRedirect: checkRedirect(allowDowngrade),
	}
}

func checkRedirect(allowDowngrade bool) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			return fmt.Errorf("refusing redirect to unsupported scheme %q", req.URL.Scheme)
		}
		if !allowDowngrade && len(via) > 0 && via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https" {
			return fmt.Errorf("refusing redirect from https to %s (use --allow-downgrade to permit)", req.URL.Scheme)
		}
		return nil
	}
}

var promptConfirm = func(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func confirmSkipSSL(yes bool) error {
	warning := "gurl: --skip-ssl disables TLS certificate verification (insecure)."
	if yes {
		fmt.Fprintln(os.Stderr, warning)
		return nil
	}
	answer, err := promptConfirm(warning + "\nContinue? [y/N]: ")
	if err != nil && answer == "" {
		return errors.New("--skip-ssl was not confirmed (use --yes for non-interactive runs)")
	}
	if answer != "y" && answer != "Y" {
		return errors.New("--skip-ssl was not confirmed")
	}
	return nil
}

func clientFor(c *http.Client) *http.Client {
	if c != nil {
		return c
	}
	return http.DefaultClient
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

func releaseURL(owner, repo, tag, asset string) string {
	parts := []string{url.PathEscape(owner), url.PathEscape(repo), "releases"}
	if tag == "latest" {
		parts = append(parts, "latest", "download", url.PathEscape(asset))
	} else {
		parts = append(parts, "download")
		for _, seg := range strings.Split(tag, "/") {
			parts = append(parts, url.PathEscape(seg))
		}
		parts = append(parts, url.PathEscape(asset))
	}
	return releaseBaseURL + "/" + strings.Join(parts, "/")
}

func parseReleaseSpec(spec string) (owner, repo, tag, asset string, err error) {
	parts, err := splitSpec(spec)
	if err != nil {
		return "", "", "", "", err
	}
	if len(parts) < 3 {
		return "", "", "", "", errors.New("release expects OWNER/REPO[/TAG]/ASSET")
	}
	owner, repo = parts[0], parts[1]
	asset = parts[len(parts)-1]
	tag = "latest"
	if len(parts) > 3 {
		tag = strings.Join(parts[2:len(parts)-1], "/")
	}
	return owner, repo, tag, asset, nil
}

type retryConfig struct {
	retries int
	delay   time.Duration
}

type downloadOptions struct {
	retry    retryConfig
	resume   bool
	verbose  bool
	sha256   string
	silent   bool
	dryRun   bool
	progress bool
	client   *http.Client
}

func (o downloadOptions) logf(format string, args ...any) {
	if o.silent {
		return
	}
	fmt.Fprintf(stdout, format+"\n", args...)
}

func (o downloadOptions) verbosef(format string, args ...any) {
	if o.silent || !o.verbose {
		return
	}
	fmt.Fprintf(stdout, format+"\n", args...)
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
	// 本地文件系统错误（磁盘满、权限不足等）不应重试。
	// syscall.Errno 实现了 net.Error，不排除会被误判为网络错误。
	var pe *os.PathError
	if errors.As(err, &pe) {
		return false
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return false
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

func newRequest(link string, rangeStart int64) (*http.Request, error) {
	req, err := http.NewRequest(http.MethodGet, link, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept-Encoding", "identity")
	if rangeStart > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", rangeStart))
	}
	return req, nil
}

func get(client *http.Client, link string) (*http.Response, error) {
	req, err := newRequest(link, 0)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, &statusError{url: link, code: resp.StatusCode, status: resp.Status}
	}
	return resp, nil
}

func getWithRange(client *http.Client, link string, start int64) (*http.Response, error) {
	req, err := newRequest(link, start)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent, http.StatusRequestedRangeNotSatisfiable:
		return resp, nil
	}
	resp.Body.Close()
	return nil, &statusError{url: link, code: resp.StatusCode, status: resp.Status}
}

func verifySHA256File(path, expected string) error {
	if expected == "" {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	sum := sha256.New()
	_, copyErr := io.Copy(sum, file)
	file.Close()
	if copyErr != nil {
		return copyErr
	}
	got := fmt.Sprintf("%x", sum.Sum(nil))
	if !strings.EqualFold(got, expected) {
		os.Remove(path)
		return fmt.Errorf("sha256 mismatch for %s: got %s, want %s", path, got, expected)
	}
	return nil
}

func downloadDirectFile(link, out string, opts downloadOptions) error {
	if opts.dryRun {
		opts.logf("GET %s", link)
		if opts.resume {
			opts.logf("RESUME %s.part", out)
		}
		opts.logf("SAVE %s", out)
		if opts.sha256 != "" {
			opts.logf("VERIFY SHA256 %s", opts.sha256)
		}
		return nil
	}

	client := clientFor(opts.client)
	if opts.resume {
		if err := downloadWithResume(client, link, out, 0o644, opts); err != nil {
			return err
		}
	} else {
		if err := withRetry(opts.retry, func() error {
			opts.verbosef("GET %s", link)
			resp, err := get(client, link)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			opts.verbosef("HTTP %s", resp.Status)
			body, progress := progressReader(resp.Body, opts, resp.ContentLength, 0)
			err = writeFile(body, out, 0o644)
			if progress != nil {
				progress.Finish()
			}
			return err
		}); err != nil {
			return err
		}
	}
	if err := verifySHA256File(out, opts.sha256); err != nil {
		return err
	}
	opts.logf("saved %s", out)
	return nil
}

func downloadRaw(spec, dest string, opts downloadOptions) error {
	parts, err := splitSpec(spec)
	if err != nil {
		return err
	}
	if len(parts) < 4 {
		return errors.New("raw expects OWNER/REPO/BRANCH/path/to/file")
	}

	name := parts[len(parts)-1]
	out := resolveDest(dest, name)
	return downloadDirectFile(rawURL(parts), out, opts)
}

func downloadRelease(spec, dest string, opts downloadOptions) error {
	owner, repo, tag, asset, err := parseReleaseSpec(spec)
	if err != nil {
		return err
	}
	out := resolveDest(dest, asset)
	return downloadDirectFile(releaseURL(owner, repo, tag, asset), out, opts)
}

func downloadFromCodeload(spec, dest string, recursive bool, opts downloadOptions) error {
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
	link := codeloadArchiveURL(owner, repo, branch)
	client := clientFor(opts.client)

	// No path given: download the whole archive unless -r asks to unpack it.
	if target == "" && !recursive {
		out := resolveDest(dest, repo+"-"+branch+".tar.gz")
		return downloadDirectFile(link, out, opts)
	}

	if opts.dryRun {
		opts.logf("GET %s", link)
		if opts.resume {
			opts.logf("ARCHIVE %s (resume)", codeloadWorkPath(dest, target, owner, repo, branch))
		}
		if target == "" {
			opts.logf("EXTRACT whole branch (recursive) -> %s", dest)
		} else if recursive {
			opts.logf("EXTRACT %s/ (recursive) -> %s", target, filepath.Join(dest, path.Base(target)))
		} else {
			opts.logf("EXTRACT %s -> %s", target, resolveDest(dest, path.Base(target)))
		}
		if opts.sha256 != "" {
			opts.logf("VERIFY SHA256 %s", opts.sha256)
		}
		return nil
	}

	if opts.resume {
		archivePath := codeloadWorkPath(dest, target, owner, repo, branch)
		if err := downloadWithResume(client, link, archivePath, 0o644, opts); err != nil {
			return err
		}
		defer os.Remove(archivePath)
		file, err := os.Open(archivePath)
		if err != nil {
			return err
		}
		defer file.Close()
		extract, err := gzip.NewReader(file)
		if err != nil {
			return err
		}
		defer extract.Close()
		if err := extractTarArchive(extract, owner, repo, branch, target, dest, recursive); err != nil {
			return err
		}
	} else {
		if err := withRetry(opts.retry, func() error {
			opts.verbosef("GET %s", link)
			resp, err := get(client, link)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			opts.verbosef("HTTP %s", resp.Status)

			body, progress := progressReader(resp.Body, opts, resp.ContentLength, 0)
			gz, err := gzip.NewReader(body)
			if err != nil {
				if progress != nil {
					progress.Finish()
				}
				return err
			}
			defer gz.Close()

			err = extractTarArchive(gz, owner, repo, branch, target, dest, recursive)
			if progress != nil {
				progress.Finish()
			}
			return err
		}); err != nil {
			return err
		}
	}
	if opts.sha256 != "" {
		out := resolveDest(dest, path.Base(target))
		if err := verifySHA256File(out, opts.sha256); err != nil {
			return err
		}
	}
	if target == "" {
		opts.logf("extracted %s", dest)
	} else {
		opts.logf("saved %s", resolveDest(dest, path.Base(target)))
	}
	return nil
}

const (
	// 续传前剪掉末尾这么多字节，重下完整块，避免上次中断留下的半块数据混进结果。
	// 远大于传输块 + 写缓冲 + 文件系统页的损坏窗口，同时代价很小。
	resumeOverlap  int64 = 256 * 1024
	maxRangeResets       = 2
)

func codeloadWorkPath(dest, target, owner, repo, branch string) string {
	dir := dest
	if dir == "" {
		dir = "."
	}
	if target != "" && !isDirDest(dest) {
		dir = filepath.Dir(dest)
	}
	sum := sha256.Sum256([]byte(owner + "/" + repo + "/" + branch))
	return filepath.Join(dir, fmt.Sprintf(".gurl-%s-%x.tar.gz", repo, sum[:4]))
}

func trimPartialTail(path string, floor int64) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	size := info.Size()
	keep := size - resumeOverlap
	if keep < floor {
		keep = floor
	}
	if keep < 0 {
		keep = 0
	}
	if keep >= size {
		return size
	}
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return size
	}
	err = file.Truncate(keep)
	file.Close()
	if err != nil {
		return size
	}
	return keep
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

func parseContentRange(header string) (start, total *int64) {
	header = strings.TrimSpace(header)
	if !strings.HasPrefix(header, "bytes ") {
		return nil, nil
	}
	rest := strings.TrimSpace(strings.TrimPrefix(header, "bytes "))
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 {
		return nil, nil
	}
	if parts[1] != "*" {
		if n, err := strconv.ParseInt(parts[1], 10, 64); err == nil {
			total = &n
		}
	}
	if parts[0] != "*" {
		if dash := strings.IndexByte(parts[0], '-'); dash > 0 {
			if n, err := strconv.ParseInt(parts[0][:dash], 10, 64); err == nil {
				start = &n
			}
		}
	}
	return start, total
}

func downloadWithResume(client *http.Client, link, finalPath string, perm os.FileMode, opts downloadOptions) error {
	if err := os.MkdirAll(filepath.Dir(finalPath), 0o755); err != nil {
		return err
	}
	partial := finalPath + ".part"
	var floor int64
	resets := 0
	var lastErr error

	for attempt := 0; attempt <= opts.retry.retries; attempt++ {
		if attempt > 0 && opts.retry.delay > 0 {
			sleep(opts.retry.delay)
		}
		existing := int64(0)
		if info, err := os.Stat(partial); err == nil && info.Size() > 0 {
			existing = trimPartialTail(partial, floor)
		}

	inner:
		for {
			floor = existing
			opts.verbosef("GET %s", link)
			if existing > 0 {
				opts.verbosef("RANGE bytes=%d-", existing)
			}
			resp, err := getWithRange(client, link, existing)
			if err != nil {
				lastErr = err
				break inner
			}
			opts.verbosef("HTTP %s", resp.Status)

			switch resp.StatusCode {
			case http.StatusRequestedRangeNotSatisfiable:
				_, total := parseContentRange(resp.Header.Get("Content-Range"))
				resp.Body.Close()
				if total != nil && fileSize(partial) == *total {
					return finalizeDownload(partial, finalPath, perm)
				}
				if resets >= maxRangeResets {
					return fmt.Errorf("server rejected resume range for %s", link)
				}
				resets++
				os.Remove(partial)
				existing = 0
				floor = 0
				continue inner
			case http.StatusPartialContent:
				start, _ := parseContentRange(resp.Header.Get("Content-Range"))
				if start != nil && *start != existing {
					resp.Body.Close()
					if resets >= maxRangeResets {
						return fmt.Errorf("server answered the wrong resume range for %s", link)
					}
					resets++
					os.Remove(partial)
					existing = 0
					floor = 0
					continue inner
				}
			case http.StatusOK:
				if existing > 0 {
					// 服务器不支持 Range：放弃已有片段，从头覆盖写。
					existing = 0
					floor = 0
				}
			default:
				resp.Body.Close()
				lastErr = &statusError{url: link, code: resp.StatusCode, status: resp.Status}
				break inner
			}

			total := int64(0)
			current := int64(0)
			if resp.ContentLength >= 0 {
				total = existing + resp.ContentLength
				current = existing
			} else if resp.StatusCode == http.StatusPartialContent {
				if _, rangedTotal := parseContentRange(resp.Header.Get("Content-Range")); rangedTotal != nil {
					total = *rangedTotal
					current = existing
				}
			}
			body, progress := progressReader(resp.Body, opts, total, current)
			err = writeResumeBody(partial, existing, body, resp.ContentLength, perm)
			if progress != nil {
				progress.Finish()
			}
			resp.Body.Close()
			if err != nil {
				lastErr = err
				break inner
			}
			return finalizeDownload(partial, finalPath, perm)
		}

		if lastErr == nil {
			lastErr = errors.New("download failed")
		}
		if attempt >= opts.retry.retries || !isRetryable(lastErr) {
			return lastErr
		}
	}
	return lastErr
}

func writeResumeBody(partial string, existing int64, body io.Reader, contentLength int64, perm os.FileMode) error {
	flags := os.O_CREATE | os.O_WRONLY
	if existing > 0 {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	file, err := os.OpenFile(partial, flags, perm)
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(file, body)
	if copyErr == nil {
		copyErr = file.Chmod(perm)
	}
	if err := file.Close(); copyErr == nil {
		copyErr = err
	}
	if copyErr != nil {
		return copyErr
	}
	if contentLength >= 0 && n != contentLength {
		return fmt.Errorf("short read: got %d bytes, want %d: %w", n, contentLength, io.ErrUnexpectedEOF)
	}
	return nil
}

func finalizeDownload(partial, finalPath string, perm os.FileMode) error {
	if err := os.Chmod(partial, perm); err != nil {
		return err
	}
	return os.Rename(partial, finalPath)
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
