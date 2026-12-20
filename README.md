# gurl

从 GitHub 下载文件的小工具，支持通过 `raw.githubusercontent.com` 或 `codeload.github.com` 下载，单一可执行文件，macOS / Linux / Windows 通用。

## 用法

```text
gurl raw OWNER/REPO/BRANCH/path/to/file [dest]
gurl codeload [-r] OWNER/REPO/BRANCH[/path/to/file|dir] [dest]
```

`dest` 省略时默认是当前目录 `.`。

- `raw`：从 `raw.githubusercontent.com` 下载单个文件。
- `codeload`：从 `codeload.github.com` 下载该分支的 `tar.gz` 归档，并流式取出指定文件。
  - 路径是文件：保存该文件。
  - 路径是目录：默认报错，加 `-r/--recursive` 才递归解出该目录。
  - 不写路径（只写到分支）：保存整个归档 `REPO-BRANCH.tar.gz`；加 `-r` 则把整个分支解压到 `dest`。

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
```

### 目标路径规则

- 省略，或为 `.`，或为已存在的目录，或以路径分隔符结尾：保存到该目录，文件名取 URL 路径最后一段。
- 否则把 `dest` 当作完整文件路径；父目录不存在会自动创建。

所有下载都先写入同目录下的临时文件，成功后再重命名，避免失败时留下半成品。

## Windows

在 PowerShell / cmd 里直接写 Windows 路径即可：

```powershell
gurl raw owner/repo/main/a.txt C:\Users\HISNAME\Downloads\
```

在 Git Bash 里反斜杠会被当成转义符，用单引号或 `/c/...`：

```bash
gurl raw owner/repo/main/a.txt 'C:\Users\HISNAME\Downloads\'
gurl raw owner/repo/main/a.txt /c/Users/HISNAME/Downloads/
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
