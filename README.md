# tramp

TRAMP-like transparent remote execution for AI coding agents. MCP server that routes file and shell operations to remote targets via SSH or Docker.

The agent stays local. Tools execute remotely.

## Install

### One-liner (Go required)

```bash
go install github.com/marcfargas/tramp/cmd/tramp@latest
claude mcp add tramp -- tramp serve
```

### From GitHub Releases

Download the binary for your platform from [Releases](https://github.com/marcfargas/tramp/releases):

```bash
# Linux (amd64)
curl -L https://github.com/marcfargas/tramp/releases/latest/download/tramp_0.1.0_linux_amd64.tar.gz | tar xz
sudo mv tramp /usr/local/bin/

# macOS (Apple Silicon)
curl -L https://github.com/marcfargas/tramp/releases/latest/download/tramp_0.1.0_darwin_arm64.tar.gz | tar xz
sudo mv tramp /usr/local/bin/

# Windows — download the zip from Releases, extract, add to PATH
```

Then add to Claude Code:

```bash
claude mcp add tramp -- tramp serve
```

## Quick Start

In a Claude Code session:

```
> target_add("myserver", {"type":"ssh","host":"user@myserver.example.com","shell":"bash","cwd":"/home/user/project"})
> target_switch("myserver")

# All tramp tools now execute on myserver
> bash("ls -la")
> read("/etc/hostname")
```

## Tools

All remote tools accept an optional `target` parameter to specify which target to use per-call, enabling multi-target workflows without switching.

### Target Management

| Tool | Description |
|------|-------------|
| `target_add` | Add a remote target (SSH or Docker). Set `persist: true` to save to `.claude/tramp.json` |
| `target_switch` | Connect and switch active target. Use `"local"` to disconnect |
| `target_remove` | Remove a target |
| `target_list` | List all targets with status |
| `target_status` | Show active target details |

### Remote Operations

Mirror Claude Code's built-in tool signatures:

| Tool | Description |
|------|-------------|
| `bash` | Execute shell command |
| `read` | Read file contents (with offset/limit) |
| `write` | Write/overwrite file |
| `edit` | Find-and-replace edit |
| `glob` | File pattern matching |
| `grep` | Content search |
| `ls` | List directory |

### Port Forwarding (SSH only)

| Tool | Description |
|------|-------------|
| `forward_port` | Create SSH tunnel (local port → remote address) |
| `forward_list` | List active port forwards |
| `forward_stop` | Stop a port forward |

## Configuration

### Dynamic Targets (Primary)

Add targets on the fly via `target_add`. Stored in memory for the session. Use `persist: true` to save to the project config file.

### File-based

Create `.claude/tramp.json` in your project or `~/.claude/tramp.json` globally:

```json
{
  "default": "dev",
  "targets": {
    "dev": {
      "type": "ssh",
      "host": "user@dev.example.com",
      "cwd": "/home/user/project",
      "shell": "bash"
    },
    "docker-dev": {
      "type": "docker",
      "container": "my-dev-container",
      "cwd": "/workspace"
    }
  }
}
```

Project config overrides global by target name. The `default` target auto-connects on startup.

## Transport Types

### SSH

```json
{
  "type": "ssh",
  "host": "user@hostname",
  "port": 22,
  "identityFile": "~/.ssh/id_ed25519",
  "cwd": "/remote/working/directory",
  "shell": "bash",
  "timeout": 60000,
  "insecureIgnoreHostKey": false
}
```

- Native multiplexed channels (`golang.org/x/crypto/ssh`) — no sentinel protocol
- SFTP for file I/O — binary-safe, no base64 encoding
- Auth: SSH agent (Unix + Windows OpenSSH) → identity file → default keys
- Host key verification via `~/.ssh/known_hosts`; the file must exist (set `insecureIgnoreHostKey: true` to skip)
- Persistent connection, reused across tool calls
- Port forwarding support

### Docker

```json
{
  "type": "docker",
  "container": "my-container",
  "cwd": "/workspace",
  "shell": "bash"
}
```

- Docker Exec API for commands
- Copy API (tar-based) for file I/O
- Shell auto-detection if not configured

## Network Boundary

When a target is active, tramp exposes a `tramp://context` MCP resource that injects network boundary awareness into the agent's context:

- Built-in tools (Read, Write, Bash, etc.) operate locally
- Tramp tools (read, write, bash, etc.) operate on the remote target
- Local and remote paths are different filesystems

## Shells

Both **bash** (POSIX) and **PowerShell** (pwsh) are supported on remote targets. Shell drivers handle escaping and command generation per-shell.

## 示例：服务器上的 Claude 操作自己的 Mac

Claude Code 在一台小服务器上登录和运行，代码、命令和 Docker 都在 Mac 上，服务器只做中转。以下 `<...>` 都是占位符。

```
Mac 终端 ──ssh──▶ 服务器：Claude Code + tramp
Mac sshd ◀──反向隧道 127.0.0.1:2222── 服务器
```

### 权限一览

Claude 在 Mac 上使用单独的普通账号 `claudedev`（非管理员，没有 sudo）。

| 位置或能力 | 权限 |
|---|---|
| `<项目根目录>` 下的所有项目 | 可读、可改，新建的文件自动继承 |
| 个人目录和 `~/Documents` 的其他内容 | 禁止读取，新建的内容也一样 |
| `~/package.json` | 只读；Vite 等工具会向上级目录查找它 |
| Node / npm | 装在 `claudedev` 自己的目录 |
| Docker | 可用，见下方警告 |
| 服务器本机的文件和命令 | 每次都要确认 |

> **警告：** 能访问 Docker 的 socket，就能用容器挂载并读写你的个人目录，上面的“禁止读取”拦不住这种方式。只在能接受这一点时开放。
>
> 项目目录里的 `.env` 和密钥文件，Claude 也能读到。

### Mac 端配置

**1. SSH 登录。** 打开“远程登录”，在 `claudedev` 的 `~/.ssh/authorized_keys` 里限制密钥只能从本机（即隧道）使用：

```
restrict,port-forwarding,permitopen="localhost:*",permitopen="127.0.0.1:*",from="127.0.0.1,::1" ssh-ed25519 <服务器公钥>
```

**2. 反向隧道。** 用 launchd 保持运行（`RunAtLoad` + `KeepAlive`）：

```bash
ssh -N -p <端口> -o BatchMode=yes -o ServerAliveInterval=15 -o ServerAliveCountMax=3 \
  -o ExitOnForwardFailure=yes -R 127.0.0.1:2222:127.0.0.1:22 <用户>@<服务器>
```

**3. 项目目录授权。** 自己的账号和 `claudedev` 都要加，这样双方都能改对方新建的文件。跳过符号链接，避免改到目录外面：

```bash
R="list,add_file,search,delete,add_subdirectory,delete_child,readattr,writeattr,readextattr,writeextattr,readsecurity,read,write,append,execute,file_inherit,directory_inherit"
for u in "$(id -un)" claudedev; do
  find "<项目根目录>" ! -type l -print0 | xargs -0 chmod +a "user:$u allow $R"
done
```

**4. 个人目录限制。** 先给个人目录和 `~/Documents` 里的每一项（项目根目录除外）加上：

```bash
chmod +a "user:claudedev deny read,execute,readattr,readextattr,readsecurity" "<每一项>"
```

再对个人目录和 `~/Documents` 本身设置“只能穿过、不能列出，新内容默认禁止”：

```bash
chmod +a "user:claudedev allow search" "$d"
chmod +a "user:claudedev deny read,execute,file_inherit,directory_inherit,limit_inherit,only_inherit" "$d"
chmod +a "user:claudedev deny list" "$d"
```

注意：`chmod -a` 会把同样的权限从其他规则里一起去掉。替换规则时先删旧的再加新的，然后用 `ls -lde` 检查。

**5. Node。** 把官方安装包校验后解压到 `claudedev` 的 `~/.local/node`，并在它的 `~/.zshenv` 里加上：

```bash
export PATH="$HOME/.local/node/bin:$PATH"
```

**6. Docker Desktop（可选）。** 按第 4 步的方法处理 `~/.docker`，只放行 `run` 目录和 socket：

```bash
chmod +a "user:claudedev allow search" ~/.docker/run
chmod +a "user:claudedev allow read,write,readattr,file_inherit,only_inherit" ~/.docker/run
chmod +a "user:claudedev allow read,write,readattr" ~/.docker/run/docker.sock
```

再把 Docker Desktop 自带的 `docker-compose` 和 `docker-buildx` 链接到 `claudedev` 的 `~/.docker/cli-plugins/`。

### Windows：添加受限用户和 `rclaude`

`examples/windows/setup.ps1` 会新建 `claudedev` 普通用户、安装并设置 SSH、授权项目目录、建立反向隧道，并安装 `rclaude` 命令。可以重复运行。

先把 `examples/server/` 里的三个脚本放到服务器的 `~/.local/bin/`，再在 Windows 的**管理员 PowerShell** 里运行：

```powershell
powershell -ExecutionPolicy Bypass -File setup.ps1 -Root "D:\<项目根目录>" `
  -Server <用户>@<服务器> -Port <端口> -IdentityFile "$HOME\.ssh\<你的私钥>" -PublicKey "ssh-ed25519 <服务器公钥>"
```

之后打开新的终端，进入项目运行 `rclaude`。

**脚本改了什么：**

| 项目 | 内容 |
|---|---|
| 用户 | 普通用户 `claudedev`，密码随机且不保存，只用密钥登录 |
| SSH | 默认 shell 改为 PowerShell 7（对所有 SSH 用户生效）；新装时只监听本机并关闭密码登录，原来就有 SSH 服务时不改 `sshd_config` |
| 项目目录 | `claudedev` 可读、可改、可删，新文件自动继承 |
| 隧道 | 计划任务 `claude-tunnel`，登录 Windows 后自动运行 |
| 其他文件 | 在 `%LOCALAPPDATA%\claude-tunnel`，并把其中的 `bin` 加入用户 PATH |

**注意：** `C:\Users\<你>` 默认不允许其他普通用户读取，但 D 盘等其他磁盘往往对所有用户开放，脚本会列出这些磁盘。Docker Desktop 需要另外把 `claudedev` 加入 `docker-users` 组，风险与上面的 Docker 警告相同。

**测试范围：** 用户、SSH、目录权限和 tramp 的全部远程工具，由 CI 在真实 Windows Server 上测试；隧道和计划任务没有自动测试。

**撤销**（管理员 PowerShell）：

```powershell
Unregister-ScheduledTask claude-tunnel -Confirm:$false
icacls "D:\<项目根目录>" /remove:g claudedev
Remove-LocalUser claudedev
```

### 服务器端配置

`~/.claude/tramp.json`：

```json
{
  "default": "mac",
  "targets": {
    "mac": {
      "type": "ssh",
      "host": "claudedev@127.0.0.1",
      "port": 2222,
      "identityFile": "~/.ssh/<私钥>",
      "shell": "bash",
      "cwd": "<项目根目录>"
    }
  }
}
```

`~/.claude/settings.json`，操作服务器本机、增删目标和端口转发都要先确认，并关闭非必要的网络流量（包括自动更新）：

```json
{
  "env": { "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1" },
  "permissions": {
    "ask": [
      "Bash", "Read", "Edit", "Write", "NotebookEdit", "Glob", "Grep",
      "mcp__tramp__target_add", "mcp__tramp__target_remove", "mcp__tramp__forward_port"
    ]
  }
}
```

`~/.claude/CLAUDE.md` 写明：默认用 tramp 操作 Mac；只有用户在当次请求里明确要求时才操作服务器；连不上 Mac 就停下，不改在服务器上做；权限不足时告诉用户，不设法绕过。

### 日常使用

用一个本地启动脚本 `rclaude`（不在本仓库里）把当前目录传给服务器，服务器为每个目录生成一份 `cwd` 指向它的 `.claude/tramp.json`，再在 tmux 里启动 Claude：

```bash
cd <项目根目录>/<项目>
rclaude
```

Claude 顶部显示的 `~/work/<项目>-<编号>` 是服务器上存放这份配置的目录，实际修改的是 Mac 上的项目。

## License

LGPL-3.0
