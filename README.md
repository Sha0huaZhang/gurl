# gurl

A small tool for downloading files from GitHub via `raw.githubusercontent.com` or `codeload.github.com`. Single executable, works on macOS / Linux / Windows.

**English** · [简体中文](./README.zh-Hans.md)

## Usage

```text
gurl raw OWNER/REPO/BRANCH/path/to/file [dest]
gurl codeload [-r] OWNER/REPO/BRANCH[/path/to/file|dir] [dest]
gurl release OWNER/REPO[/TAG]/ASSET [dest]
```

`dest` defaults to `.` (the current directory). `gurl help`, `gurl -h`, and `gurl --help` all show usage. `gurl -V` / `gurl --version` prints the version.

Options:

- `-V`, `--version`: print the version.
- `-v`, `--verbose`: print detailed request and response information.
- `-r`, `--recursive`: recursively extract a directory (`codeload` only).
- `-C`, `--continue`: resume an interrupted download (like `curl -C -`). Writes to `<dest>.part` first; rerun the same command with `-C` to continue, and the file is renamed to the destination after success.
  - Before resuming, the tail of the `.part` file is trimmed by 256 KiB before sending `Range`, so a half-written block from an interrupted run cannot corrupt the result (similar handling to Summerwave).
  - Verifies the start offset in a `206` `Content-Range` response; if the server ignores Range with `200` or returns `416`, the partial file is discarded and the download restarts from zero.
  - When `codeload` extracts a file or directory with `-C`, the archive is downloaded to a temporary file `.gurl-<repo>-<hash>.tar.gz` (leaving `.part` on interruption) and extracted, then cleaned up.
- `--retry N`: retry failed downloads up to `N` times, default `0` (no retries). Only network errors and HTTP 408/429/5xx are retried; 404 etc. are not. With `-C`, retries continue from `.part`.
- `--retry-delay D`: delay before each retry, default `1s`; accepts plain seconds (`2`) or a Go duration such as `500ms` / `2s`.
- `--proxy URL`: use a proxy; supports `http://`, `https://`, and `socks5://`, e.g. `--proxy http://127.0.0.1:8080`. Without it, proxy environment variables are used as usual.
- `--skip-ssl`: skip TLS certificate verification (**insecure**, may allow man-in-the-middle attacks). Prints a warning and asks `Continue? [y/N]`; only `y`/`Y` proceeds, otherwise it aborts. In non-interactive runs, confirm explicitly with `-y/--yes`.
- `--allow-downgrade`: allow HTTPS to HTTP redirects (**insecure**; refused by default).
- `--sha256 HEX`: verify the SHA-256 of the downloaded file; on mismatch the file is deleted and an error is returned. Works for a `raw` file, a single extracted `codeload` file, or a whole `codeload` archive; not supported together with `-r` multi-file extraction. Also accepts a `sha256:<hex>` prefix (case-insensitive).

Redirect policy: redirects are followed automatically (including the 302 from `release` downloads), up to 10 hops; HTTPS to HTTP downgrades are refused unless `--allow-downgrade` is given, and redirects to non-`http(s)` schemes are always refused.

Progress: on a terminal, unless `-s/--silent` or `--dry-run` is used, downloads show a progress bar on stderr such as `[##########--------------------]  33% 1.2 MiB/s ETA 0:03`; when the length is known it shows percentage, speed, and ETA, and for codeload streaming archives without `Content-Length` it shows downloaded bytes and speed.

- `raw`: download a single file from `raw.githubusercontent.com`.
- `codeload`: download the branch's `tar.gz` archive from `codeload.github.com` and stream out the requested path.
  - Path is a file: save that file.
  - Path is a directory: error by default; add `-r/--recursive` to extract it recursively.
  - No path (branch only): save the whole archive `REPO-BRANCH.tar.gz`; with `-r`, extract the whole branch into `dest`.
- `release`: download a release asset from `github.com/OWNER/REPO/releases/...`.
  - `OWNER/REPO/ASSET` or `OWNER/REPO/latest/ASSET` -> `releases/latest/download/ASSET`
  - `OWNER/REPO/TAG/ASSET` -> `releases/download/TAG/ASSET` (TAG may contain `/`; the last segment is always the asset name)
  - The asset name must match exactly; `-C`, `--retry`, `--proxy`, `--skip-ssl`, `--sha256` and the other options all apply

### Examples

```bash
# Download a file into the current directory (saved as README)
gurl raw octocat/Hello-World/master/README

# Download and rename
gurl raw octocat/Hello-World/master/README ./output/README.txt

# Download a single file via codeload
gurl codeload octocat/Hello-World/master/README out/

# Recursively download a directory (extracted to out/Global/...)
gurl codeload -r github/gitignore/main/Global out/

# A directory without -r errors out
gurl codeload github/gitignore/main/Global out/

# Download the whole branch archive / extract the whole branch
gurl codeload octocat/Hello-World/master out/
gurl codeload -r octocat/Hello-World/master out/

# Retry up to 3 times, 2 seconds apart
gurl raw --retry 3 --retry-delay 2 octocat/Hello-World/master/README out/

# Resume an interrupted download (rerun the same command)
gurl raw -C owner/repo/main/big.bin out/

# Verify SHA-256, use a proxy, skip certificate verification (prompt or -y)
gurl raw --sha256 <64-hex> --proxy http://127.0.0.1:8080 owner/repo/main/a.txt out/
gurl raw --skip-ssl -y owner/repo/main/a.txt out/

# Download a release asset (latest by default, or a specific tag)
gurl release Sha0huaZhang/gurl/gurl.exe out/
gurl release Sha0huaZhang/gurl/v0.1.0/gurl-linux-amd64 out/

# Show the plan without downloading / silent mode
gurl --dry-run codeload -r github/gitignore/main/Global out/
gurl -s raw octocat/Hello-World/master/README out/
```

### Destination rules

- Omitted, `.`, an existing directory, or a path ending with a separator: save into that directory using the last URL path segment as the filename.
- Otherwise treat `dest` as the full file path; missing parent directories are created.

Downloads write to a temporary file in the same directory and rename on success, so failures do not leave half-written files behind.

## Windows

In PowerShell / cmd, Windows paths work directly:

```powershell
gurl raw owner/repo/main/a.txt C:\Users\YOURNAME\Downloads\
```

In Git Bash, backslashes are treated as escapes; use quotes or `/c/...`:

```bash
gurl raw owner/repo/main/a.txt 'C:\Users\YOURNAME\Downloads\'
gurl raw owner/repo/main/a.txt /c/Users/YOURNAME/Downloads/
```

Cross-compile for Windows:

```bash
GOOS=windows GOARCH=amd64 go build -o gurl.exe .
```

## Build and test

```bash
go build -o gurl .
go test ./...
```

## Limitations

- Public repositories only; private repository authentication is not supported.
- `codeload` parses `OWNER/REPO/BRANCH/...`, so branch names containing `/` are mis-split (`raw` is unaffected).
- Symlinks and other non-regular files in archives are skipped with a notice.
