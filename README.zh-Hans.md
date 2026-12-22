# gurl

从 GitHub 下载文件的小工具，支持通过 `raw.githubusercontent.com` 或 `codeload.github.com` 下载，单一可执行文件，macOS / Linux / Windows 通用。

[English](./README.md) · **简体中文**

## 用法

```text
gurl raw OWNER/REPO/BRANCH/path/to/file [dest]
gurl codeload [-r] OWNER/REPO/BRANCH[/path/to/file|dir] [dest]
gurl release OWNER/REPO[/TAG]/ASSET [dest]
```

`dest` 省略时默认是当前目录 `.`。`gurl help`、`gurl -h`、`gurl --help` 均可查看用法；`gurl -V` / `gurl --version` 可查看版本。

选项：

- `-V`, `--version`：显示版本。
- `-v`, `--verbose`：显示详细的请求和响应信息。
- `-r`, `--recursive`：递归解出目录（仅 `codeload`）。
- `-C`, `--continue`：断点续传（类似 `curl -C -`）。下载过程中先写到 `<目标>.part`，失败后重新执行同一条带 `-C` 的命令即可继续；成功后再改名为目标文件。
  - 续传前会把 `.part` 末尾剪掉 256 KiB 再发 `Range`，避免上次中断留下的半块数据混进结果（同类处理参考了 Summerwave）。
  - 会校验 `206` 的 `Content-Range` 起点；服务器不支持 Range 返回 `200` 或返回 `416` 时会丢弃残缺文件从头重下。
  - `codeload` 解包文件/目录时，`-C` 会把归档下载到同目录临时文件 `.gurl-<repo>-<hash>.tar.gz`（中断后保留下 `.part`）再解压，成功后清理。
- `--retry N`：失败后最多重试 `N` 次，默认 `0`（不重试）。只对网络错误和 HTTP 408/429/5xx 重试，404 等不重试。开启 `-C` 时重试也会接着 `.part` 续传。
- `--retry-delay D`：每次重试前的等待时间，默认 `1s`；可写 `2`（秒）或 Go duration 如 `500ms`、`2s`。
- `--proxy URL`：使用代理，支持 `http://`、`https://`、`socks5://` 前缀，例如 `--proxy http://127.0.0.1:8080`；不指定时沿用环境变量里的代理设置。
- `--skip-ssl`：跳过 TLS 证书校验（**insecure**，可能导致中间人攻击）。使用时会打印警告并询问 `Continue? [y/N]`，只有 `y`/`Y` 才继续，否则中止；非交互环境需要配合 `-y/--yes` 明确确认。
- `--allow-downgrade`：允许 HTTPS 重定向到 HTTP（**insecure**，默认拒绝降级）。
- `--sha256 HEX`：下载完成后校验文件的 SHA-256，不匹配则删除文件并报错。适用于 `raw` 单文件、`codeload` 单文件或整包归档；与 `-r` 递归解出多个文件不兼容。也接受 `sha256:<hex>` 前缀写法（大小写不敏感）。

重定向策略：默认自动跟随（包括 `release` 下载的 302），最多 10 次；默认拒绝 HTTPS 降级到 HTTP（可用 `--allow-downgrade` 放行），也拒绝非 `http(s)` 的跳转目标。

进度显示：在终端且未加 `-s/--silent`、不是 `--dry-run` 时，下载过程会在 stderr 显示进度条，格式如 `[##########--------------------]  33% 1.2 MiB/s ETA 0:03`；有总长度时显示百分比、速度和剩余时间，codeload 流式归档没有 `Content-Length` 时显示已下载字节和速度。

- `raw`：从 `raw.githubusercontent.com` 下载单个文件。
- `codeload`：从 `codeload.github.com` 下载该分支的 `tar.gz` 归档，并流式取出指定文件。
  - 路径是文件：保存该文件。
  - 路径是目录：默认报错，加 `-r/--recursive` 才递归解出该目录。
  - 不写路径（只写到分支）：保存整个归档 `REPO-BRANCH.tar.gz`；加 `-r` 则把整个分支解压到 `dest`。
- `release`：从 `github.com/OWNER/REPO/releases/...` 下载 release 附件。
  - `OWNER/REPO/ASSET` 或 `OWNER/REPO/latest/ASSET` → `releases/latest/download/ASSET`
  - `OWNER/REPO/TAG/ASSET` → `releases/download/TAG/ASSET`（TAG 可以包含 `/`，最后一段固定是附件名）
  - 附件名需写准确；`-C`、`--retry`、`--proxy`、`--skip-ssl`、`--sha256` 等选项全部通用

### 示例

```bash
# 下载单个文件到当前目录（保存为 README）
gurl raw octocat/Hello-World/master/README

# 下载并重命名
gurl raw octocat/Hello-World/master/README ./output/README.txt

# 通过 codeload 下载单个文件
gurl codeload octocat/Hello-World/master/README out/

# 递归下载目录（解到 out/Global/...）
gurl codeload -r github/gitignore/main/Global out/

# 目录不加 -r 会报错
gurl codeload github/gitignore/main/Global out/

# 下载整分支归档 / 解压整分支
gurl codeload octocat/Hello-World/master out/
gurl codeload -r octocat/Hello-World/master out/

# 失败重试 3 次，每次间隔 2 秒
gurl raw --retry 3 --retry-delay 2 octocat/Hello-World/master/README out/

# 断点续传（中断后再执行同一条命令）
gurl raw -C owner/repo/main/big.bin out/

# 校验 SHA-256、走代理、跳过证书校验（需要确认或 -y）
gurl raw --sha256 <64位hex> --proxy http://127.0.0.1:8080 owner/repo/main/a.txt out/
gurl raw --skip-ssl -y owner/repo/main/a.txt out/

# 下载 release 附件（默认 latest，也可指定 tag）
gurl release Sha0huaZhang/gurl/gurl.exe out/
gurl release Sha0huaZhang/gurl/v0.1.0/gurl-linux-amd64 out/

# 只看计划不下载 / 静默
gurl --dry-run codeload -r github/gitignore/main/Global out/
gurl -s raw octocat/Hello-World/master/README out/
```

### 目标路径规则

- 省略，或为 `.`，或为已存在的目录，或以路径分隔符结尾：保存到该目录，文件名取 URL 路径最后一段。
- 否则把 `dest` 当作完整文件路径；父目录不存在会自动创建。

所有下载都先写入同目录下的临时文件，成功后再重命名，避免失败时留下半成品。

## Windows

在 PowerShell / cmd 里直接写 Windows 路径即可：

```powershell
gurl raw owner/repo/main/a.txt C:\Users\YOURNAME\Downloads\
```

在 Git Bash 里反斜杠会被当成转义符，用单引号或 `/c/...`：

```bash
gurl raw owner/repo/main/a.txt 'C:\Users\YOURNAME\Downloads\'
gurl raw owner/repo/main/a.txt /c/Users/YOURNAME/Downloads/
```

交叉编译 Windows 可执行文件：

```bash
GOOS=windows GOARCH=amd64 go build -o gurl.exe .
```

## 构建与测试

```bash
go build -o gurl .
go test ./...
```

## 限制

- 仅支持公开仓库，不支持私有仓库鉴权。
- `codeload` 按 `OWNER/REPO/BRANCH/...` 解析，分支名中包含 `/` 时会被误判（`raw` 不受影响）。
- 归档中的符号链接等非普通文件会被跳过并给出提示。
