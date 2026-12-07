# Antigravity Agent Bridge

**Antigravity Agent Bridge** 是面向 Antigravity 2.0 的原生跨平台（**Windows、macOS & Linux**）MCP App 插件，用于在 Antigravity 对话中统一调度本机 **Codex**、**OMP (Oh My Pi)** 与 **Pi** 外部编程代理，提供右侧实时协作看板、多会话并发、每会话进程树内存控制与零轮询异步唤醒回传。

---

## 核心特性

- **轻量单文件纯 Go 后端（Windows + macOS + Linux）**：`CGO_ENABLED=0` 编译为单个静态二进制（`agent-bridge.exe` / `agent-bridge`，内嵌单文件前端，空闲内存约 `8–16 MB`），同时覆盖 `windows-amd64`、`darwin-arm64`、`darwin-amd64`、`linux-amd64` 与 `linux-arm64`。不监听任何本地 TCP 端口，全部通信通过 MCP `stdio` 与本地 IPC（Windows Named Pipe `\\.\pipe\antigravity-agent-bridge` / Unix Domain Socket `/tmp/antigravity-agent-bridge-<uid>.sock`）完成。
- **macOS & Linux 原生环境无缝适配**：
  - GUI 进程自动补全 `PATH`（快速探测 login shell `PATH` 并扫描 Homebrew / Linuxbrew、NVM、Volta、fnm、mise/asdf、Bun、pnpm、npm-global、`~/.local/bin`、Snap 与 `Codex.app`），解决从桌面启动 Antigravity 找不到 `codex`、`omp`、`pi` 及对应 `node` 的问题；
  - 原生剪贴板后端支持沙盒内一键复制（macOS `/usr/bin/pbcopy` 强制 UTF-8；Linux 自动适配 Wayland `wl-copy` 与 X11 `xclip` / `xsel`，分离后台守护进程防阻塞）；
  - 基于独立进程组（`Setpgid`）与跨平台 POSIX `ps` 进程树 RSS 采样实现每会话内存监控、可选硬上限保护与中止/退出连根清理；
  - 支持 GitHub Releases 面板内一键检查更新与 SHA256 校验原子热替换（自动匹配 `windows-amd64` / `darwin-arm64` / `darwin-amd64` / `linux-amd64` / `linux-arm64`）。
- **Codex Desktop 双向可见 + 原生生图自动落盘**：
  - 托管会话基于官方 `codex app-server` JSON-RPC 协议，新建对话原生带有 `source="vscode"`，自动出现在 Codex 桌面版侧边栏；
  - 支持逐字流式输出、`summary: "auto"` 思考摘要与实时活动状态条、`.jsonl` / `.jsonl.zst` 历史聊天预览、归档会话自动 `unarchive` 续聊，以及 Codex 嵌套 L2 子代理（`thread_spawn`）按父会话折叠归组；
  - 支持传入参考图（`images`）调用 Codex 原生 `image_generation`，新增图片自动落盘到当前工作区 `<cwd>/generated_images/`（或指定的 `output_dir` / `output_file`）并在看板中一键复制路径。
- **多子代理并发与每会话进程树内存控制**：
  - 同一 Agent 支持多个并行会话（以 `(agent, session_id)` 为主键，支持自定义 `alias`），支持在总览与会话头对**由本插件拉起的对话**执行单条/勾选批量删除（自动同步清理插件记录与底层会话文件，并严格保护外部原生对话防误删）；
  - 每个受控子代理进程树受平台级隔离控制（Windows Job Object / macOS & Linux 独立进程组），实时统计整棵进程树内存与进程数，中止或关闭时连同孙子进程一并清理；
  - `omp` / `pi` 受控 RPC 进程闲置 `2 分钟` 自动回收释放内存；面板支持软告警阈值（默认 `1536 MB`）与可选每会话硬上限。
- **零轮询异步唤醒**：派发任务返回 `waitCommand`，通过 `agent-bridge wait [--mode all|any] <task_id...>` 在 Named Pipe / Unix Socket 上阻塞等待，任务结束立即唤醒主控继续后续步骤。
- **毫秒级首屏与高密度右侧看板**：
  - 启动后台异步预热健康状态、模型目录（5 分钟 TTL 缓存）与 Codex `(path, mtime, size)` 增量元数据缓存，避免打开面板阻塞；
  - 看板采用原生插件风格 Obsidian 控制台设计（适配深/浅宿主主题），左侧会话列表在窄屏与宽屏下均默认收起（点击「会话」按需滑出抽屉，让出完整聊天视野），支持插件式思考与工具调用轨迹时间轴（含命令/文件路径摘要）、VS Code 风格底部输入卡片、GFM Markdown 渲染、60ms 流式合帧、`React.memo` 历史气泡隔离与 60 块分页窗口；
  - 全部复制按钮（会话 ID、回复、代码块、图片路径）通过 Go 原生剪贴板后端（Windows Win32 / macOS `pbcopy` / Linux `wl-copy`、`xclip`、`xsel`）写入系统剪贴板，不受沙盒 iframe 限制。

---

## 目录结构

```text
.
├── cmd/agent-bridge/        # CLI 入口（serve-mcp / wait / models / health / ext / update）
├── internal/
│   ├── adapter/
│   │   ├── codex/           # Codex app-server 通道、exec 兜底、.jsonl/.zst 增量目录与生图归集
│   │   └── pifamily/        # OMP / Pi RPC 进程池（2 分钟空闲回收）、模型发现与历史读取
│   ├── clipboard/           # 原生剪贴板写入（Windows Win32 / macOS pbcopy / Linux wl-copy·xclip·xsel）
│   ├── core/                # Hub、Store（按会话分桶事件环）、HealthCache 与核心类型
│   ├── envpath/             # macOS/Linux GUI 进程 PATH 自动补全（Homebrew / Linuxbrew / NVM / login shell）
│   ├── extmgr/              # 可选 Pi / OMP TUI 热附着扩展管理
│   ├── ipc/                 # Windows Named Pipe / Unix Domain Socket 服务端与 wait 客户端
│   ├── mcp/                 # MCP JSON-RPC 服务器、模型工具与 App-only 内部工具
│   ├── proclimit/           # 每会话进程树内存监控与树级终止（Windows Job Object / Unix 进程组）
│   ├── ui/                  # 内嵌单文件前端资源（go:embed dist/index.html）
│   └── updater/             # GitHub Releases 自动检查与 SHA256 校验原子热更新
├── plugin/                  # Antigravity 插件清单、MCP 配置、内置规则与技能
│   ├── plugin.json
│   ├── mcp_config.json
│   ├── assets/logo.svg
│   ├── rules/AGENTS.md
│   └── skills/agent-bridge/SKILL.md
├── scripts/
│   ├── build-install.ps1    # Windows 前端打包、Go 测试交叉编译与热安装脚本
│   └── build-install.sh     # macOS & Linux 前端打包、Go 测试编译、打包与热安装脚本
└── web/                     # TypeScript + React + Vite 单文件 MCP App 看板前端
```

---

## MCP 工具一览

### 模型可见工具（6 个）

| 工具名 | 作用 |
|---|---|
| `agent_dispatch` | 向 `codex` / `omp` / `pi` 异步派发任务，支持新建、历史续聊（`session_id` + `resume`）、热附着（`attach_hot`）、并发别名（`alias`）、参考图（`images`）、生图输出路径（`output_dir` / `output_file`）与单会话内存上限（`memory_limit_mb`）。 |
| `agent_open_board` | 打开或聚焦右侧 **Agent Bridge** 面板（唯一声明 UI entrypoint 的工具）。 |
| `agent_list_sessions` | 列出托管、热附着与历史会话（含 Codex `source` 与嵌套 `subagents`）。 |
| `agent_list_models` | 动态读取本机 Codex、OMP、Pi 可用模型与推理档位。 |
| `agent_get_task` | 查询指定 `task_id` 状态、输出文本、生成的图片路径或最近任务列表。 |
| `agent_control` | 对运行中或受控会话执行 `abort`、`steer`、`follow_up`、`set_model` 或 `close`。 |

### 看板内部工具（App-only，不占用模型上下文）

`app_snapshot`、`app_wait_events`、`app_dispatch`、`app_control`（含 `copy` / `delete` / `delete_batch` / `abort_all` / `set_policy` / `rename`）、`app_models`、`app_history`、`app_extensions`、`app_update`（后台 6 小时缓存静默检查 GitHub Releases 上游更新，支持看板内一键 SHA256 校验热替换自更新）。

---

## 快速安装（macOS）

### 前置要求

- **Antigravity 2.0**（macOS Apple Silicon `arm64` 或 Intel `amd64`）
- 至少安装并登录以下任意一个本地代理 CLI：`codex`、`omp` 或 `pi`

### 方式一：从 GitHub Releases 一键安装（推荐，无需 Go / Node.js）

在 Terminal 中执行以下命令，将自动识别 Apple Silicon (`arm64`) 或 Intel (`amd64`)，下载最新 Release 并原子安装到 `~/.gemini/config/plugins/antigravity-agent-bridge`：

```bash
ARCH="$(uname -m)"
case "$ARCH" in
  arm64|aarch64) ARCH="arm64" ;;
  x86_64) ARCH="amd64" ;;
esac
DEST="$HOME/.gemini/config/plugins/antigravity-agent-bridge"
URL="$(curl -fsSL https://api.github.com/repos/liuyue44/Agent-Bridge/releases/latest | grep -oE "https://[^\"]+-darwin-${ARCH}\.zip" | head -n 1)"
TMP="$(mktemp -t agent-bridge)"
curl -fsSL "$URL" -o "$TMP"
mkdir -p "$DEST/bin"
# 先移除旧二进制（unlink 新 inode），避免覆盖运行中 Mach-O 触发 Apple Silicon 代码签名失效
rm -f "$DEST/bin/agent-bridge"
unzip -qo "$TMP" -d "$DEST"
chmod +x "$DEST/bin/agent-bridge"
xattr -dr com.apple.quarantine "$DEST" 2>/dev/null || true
rm -f "$TMP"
echo "Installed Antigravity Agent Bridge (darwin-${ARCH}) to $DEST"
```

也可以手动前往 [Releases](https://github.com/liuyue44/Agent-Bridge/releases) 下载对应架构的 `antigravity-agent-bridge-*-darwin-arm64.zip`（Apple Silicon）或 `antigravity-agent-bridge-*-darwin-amd64.zip`（Intel），解压到 `~/.gemini/config/plugins/antigravity-agent-bridge/` 并执行 `chmod +x ~/.gemini/config/plugins/antigravity-agent-bridge/bin/agent-bridge`。

### 方式二：在 macOS 上从源码构建并安装

额外需要 **Go 1.24+**；如需修改前端则需要 **Node.js 20+**（仓库已包含预编译的 `internal/ui/dist/index.html`，仅改 Go 时可加 `--skip-web`）：

```bash
git clone https://github.com/liuyue44/Agent-Bridge.git
cd Agent-Bridge

# 编译并热安装到 ~/.gemini/config/plugins/antigravity-agent-bridge
bash ./scripts/build-install.sh --skip-web

# 如需同时生成可分发的 macOS zip 包：
bash ./scripts/build-install.sh --skip-web --package
```

安装完成后，在 Antigravity 的 **Plugins** 菜单启用或重新开关 **Antigravity Agent Bridge**，即可从侧边栏打开右侧协作面板。后续版本可直接在面板「设置」里点击**一键更新**。

---

## 快速安装（Linux）

### 前置要求

- **Antigravity 2.0**（Linux `x64` / `amd64` 或 `ARM64` / `arm64`，如 Ubuntu 20+、Debian 10+、Fedora 36+、RHEL 8+ 等）
- 至少安装并登录以下任意一个本地代理 CLI：`codex`、`omp` 或 `pi`
- （可选，推荐）安装系统剪贴板工具以支持沙盒内一键复制：Wayland 安装 `wl-clipboard`（提供 `wl-copy`），X11 安装 `xclip` 或 `xsel`（未安装时会自动回退浏览器剪贴板）

### 方式一：从 GitHub Releases 一键安装（推荐，无需 Go / Node.js）

在终端中执行以下命令，将自动识别 `amd64` / `arm64`，下载最新 Linux Release 并原子安装到 `~/.gemini/config/plugins/antigravity-agent-bridge`：

```bash
ARCH="$(uname -m)"
case "$ARCH" in
  arm64|aarch64) ARCH="arm64" ;;
  x86_64|amd64) ARCH="amd64" ;;
esac
DEST="$HOME/.gemini/config/plugins/antigravity-agent-bridge"
URL="$(curl -fsSL https://api.github.com/repos/liuyue44/Agent-Bridge/releases/latest | grep -oE "https://[^\"]+-linux-${ARCH}\.zip" | head -n 1)"
TMP="$(mktemp)"
curl -fsSL "$URL" -o "$TMP"
mkdir -p "$DEST/bin"
rm -f "$DEST/bin/agent-bridge"
unzip -qo "$TMP" -d "$DEST"
chmod +x "$DEST/bin/agent-bridge"
rm -f "$TMP"
echo "Installed Antigravity Agent Bridge (linux-${ARCH}) to $DEST"
```

也可以手动前往 [Releases](https://github.com/liuyue44/Agent-Bridge/releases) 下载对应架构的 `antigravity-agent-bridge-*-linux-amd64.zip` 或 `antigravity-agent-bridge-*-linux-arm64.zip`，解压到 `~/.gemini/config/plugins/antigravity-agent-bridge/` 并执行 `chmod +x ~/.gemini/config/plugins/antigravity-agent-bridge/bin/agent-bridge`。

### 方式二：在 Linux 上从源码构建并安装

额外需要 **Go 1.24+**；如需修改前端则需要 **Node.js 20+**（仓库已包含预编译的 `internal/ui/dist/index.html`，仅改 Go 时可加 `--skip-web`）：

```bash
git clone https://github.com/liuyue44/Agent-Bridge.git
cd Agent-Bridge

# 自动识别当前 Linux 架构，测试编译并热安装到 ~/.gemini/config/plugins/antigravity-agent-bridge
bash ./scripts/build-install.sh --skip-web

# 如需同时生成可分发的 Linux zip 包：
bash ./scripts/build-install.sh --skip-web --package
```

安装完成后，在 Antigravity 的 **Plugins** 菜单启用或重新开关 **Antigravity Agent Bridge**，即可从侧边栏打开右侧协作面板。后续版本可直接在面板「设置」里点击**一键更新**。

---

## 快速安装（Windows）

### 前置要求

- **Antigravity 2.0**（Windows 10/11）
- 至少安装并登录以下任意一个本地代理 CLI：`codex`、`omp` 或 `pi`

### 方式一：从 GitHub Releases 一键安装（推荐，无需 Go / Node.js）

在 PowerShell 中执行以下命令，将自动下载最新 Release 插件包并安装/热更新到 `%USERPROFILE%\.gemini\config\plugins\antigravity-agent-bridge`：

```powershell
$dest = Join-Path $env:USERPROFILE ".gemini\config\plugins\antigravity-agent-bridge"
$rel  = Invoke-RestMethod "https://api.github.com/repos/liuyue44/Agent-Bridge/releases/latest"
$zip  = $rel.assets | Where-Object { $_.name -like "*-windows-amd64.zip" } | Select-Object -First 1
$tmp  = Join-Path $env:TEMP $zip.name
Invoke-WebRequest -Uri $zip.browser_download_url -OutFile $tmp
$exe  = Join-Path $dest "bin\agent-bridge.exe"
Get-ChildItem -Path (Join-Path $dest "bin") -Filter "agent-bridge.exe.old*" -ErrorAction SilentlyContinue | Remove-Item -Force -ErrorAction SilentlyContinue
if (Test-Path $exe) {
    $bak = if (Test-Path "$exe.old") { "$exe.old.$([DateTimeOffset]::UtcNow.ToUnixTimeMilliseconds())" } else { "$exe.old" }
    Move-Item -Force $exe $bak
}
New-Item -ItemType Directory -Force -Path $dest | Out-Null
Expand-Archive -Path $tmp -DestinationPath $dest -Force
Remove-Item -Force $tmp
Write-Host "Installed Antigravity Agent Bridge $($rel.tag_name) to $dest"
```

也可以手动前往 [Releases](https://github.com/liuyue44/Agent-Bridge/releases) 下载 `antigravity-agent-bridge-*-windows-amd64.zip`（附 `SHA256SUMS.txt`），解压到 `%USERPROFILE%\.gemini\config\plugins\antigravity-agent-bridge\`。

### 方式二：从源码构建并安装

额外需要 **Go 1.24+**（本机、WSL，或通过 `-RemoteHost` 指定远程 Linux 构建机）；如需修改前端则需要 **Node.js 20+**（仓库已包含预编译的 `internal/ui/dist/index.html`，仅改 Go 时可加 `-SkipWeb`）。

```powershell
# 克隆仓库
git clone https://github.com/liuyue44/Agent-Bridge.git
cd Agent-Bridge

# 默认使用本机 Go 构建（若无本机 Go 则自动回退 WSL），并安装到
# %USERPROFILE%\.gemini\config\plugins\antigravity-agent-bridge
pwsh -NoProfile -File .\scripts\build-install.ps1
```

可选构建参数：

```powershell
# 跳过前端构建，仅重新编译 Go 并热替换已运行的 agent-bridge.exe
pwsh -NoProfile -File .\scripts\build-install.ps1 -SkipWeb

# 使用远程 Linux SSH 主机交叉编译（支持 env:AGENT_BRIDGE_BUILD_HOST）
pwsh -NoProfile -File .\scripts\build-install.ps1 -RemoteHost my-linux-box

# 仅编译到 build/agent-bridge.exe，不安装到插件目录
pwsh -NoProfile -File .\scripts\build-install.ps1 -SkipInstall
```

安装完成后，在 Antigravity 的 **Plugins** 菜单启用或刷新 **Antigravity Agent Bridge**，从右键菜单 `Plugins -> Agent Bridge` 或侧边栏打开右侧协作面板。

> 前端热调试提示：开发 UI 时可设置环境变量 `AGENT_BRIDGE_UI_HTML` 指向本地 `internal/ui/dist/index.html`，无需重新编译 Go 即可刷新面板查看改动。

---

## 使用行为与常见配置（怎么改）

### 1. 自动派发规则（为什么没写规则也会自己派发？怎么关？）

本插件内置了常驻规则 [plugin/rules/AGENTS.md](./plugin/rules/AGENTS.md)。启用插件后会自动生效：

- **1–2 步简单读改**：由 Antigravity 主控直接完成；
- **多文件编码、迭代编译调试、深度代码审计、多并发或 Codex 原生生图**：主控会自动通过 `agent_dispatch` 派发给本机已安装的 `codex` / `omp` / `pi` 异步执行，以节省主控额度。

**怎么改成“只在我点名时才派发”（不自动外包）？**
- **推荐（更新插件不丢失）**：在你自己的全局规则文件（`~/.gemini/GEMINI.md` 或工作区 `AGENTS.md`）中加一条覆盖规则：
  ```markdown
  除非我明确点名要求使用 Codex、OMP 或 Pi，否则所有编码、排查与修改任务都由你直接完成，不要主动调用 `agent_dispatch`。
  ```
- **直接改插件文件**：编辑或删除 `~/.gemini/config/plugins/antigravity-agent-bridge/rules/AGENTS.md`（Windows 为 `%USERPROFILE%\.gemini\config\plugins\antigravity-agent-bridge\rules\AGENTS.md`）后重新开关插件即可（注意：后续使用一键更新时会恢复插件自带版本）。

### 2. 默认模型与思考强度（谁决定的？怎么改？）

**完全由你本机 Agent 自己的配置决定**，插件不会写死默认模型：

- **改 Codex 默认模型**：直接编辑 `~/.codex/config.toml`（Windows 为 `%USERPROFILE%\.codex\config.toml`）：
  ```toml
  model = "gpt-5.4"
  model_reasoning_effort = "high"
  ```
  未指定时插件会省略 `model` / `reasoning_effort` 参数直接沿用该配置；右侧看板下拉框也会自动读取并标注「默认」。
- **改 OMP / Pi 默认模型**：使用各自 CLI 的本机默认配置即可。
- **单次临时切换**：直接在对话里指定（如“用 Codex 的 xxx 模型、medium 思考”），或在右侧看板底部输入栏的**模型 / 推理强度**下拉框中选择。

### 3. 派发后 `agent-bridge wait ...` 等待机制（为什么停住？怎么改等待时间 / 免审批 / 放养？）

派发任务后，主控会在后台执行一条 `agent-bridge wait <task_id>` 命令并立即挂起，这是插件的**零轮询唤醒机制**，不是卡死：

- **为什么这样设计**：`wait` 只通过本机 Named Pipe（Windows）或 Unix Domain Socket（macOS / Linux）阻塞等待任务完成，不联网、不改文件、几乎不占 CPU，且能让 Antigravity 主控在等待期间 **0 Token 消耗**；任务完成后自动退出并把精简结果交回主控继续后续步骤。
- **怎么修改等待超时时间**（默认 `1800` 秒 = 30 分钟）：
  - **看板直接改（推荐，持久化不丢失）**：打开右侧看板右上角「设置（⚙）」，在 **wait 默认等待超时** 下拉框选择 `5 / 10 / 30 / 60 / 120 / 240 分钟`；保存后 `agent_dispatch` 返回的 `waitCommand` 会自动附带 `--timeout <秒>` 并下发 `waitTimeoutSec`，主控会同步对齐 `NotificationTimeoutSeconds`；
  - **单次临时改**：派发任务时直接说明，例如“派给 Codex 重构，等待超时设成 3600 秒（或 300 秒）”；
  - **全局规则自定义**：如需非预设秒数，可在 `~/.gemini/GEMINI.md` 中覆盖：
    ```markdown
    调用 `agent-bridge wait` 等待任务时，统一传入 `--timeout 900`（按需修改秒数），并将后台 `run_command` 的 `NotificationTimeoutSeconds` 同步设为 `900`。
    ```
  - **命令行手动等待**：直接传 `--timeout <秒>`，例如：
    ```bash
    agent-bridge wait --timeout 600 --mode all <task_id_1> <task_id_2>
    ```
  - **截断保护**：默认 `--max-result-chars 12000`（且不重复回显 prompt），如需放宽可加 `--max-result-chars 0` 禁用截断，或让主控按需调用 `agent_get_task` 取全文。
- **不想每次都点审批放行怎么改**：
  - 首次弹窗询问是否运行 `agent-bridge wait ...` 时，在 Antigravity 权限提示中选择允许 / 记住；
  - 或在 Antigravity **Settings -> Agent -> Terminal**（终端命令自动执行 / 白名单）中，将本机二进制路径加入白名单：
    - macOS / Linux：`~/.gemini/config/plugins/antigravity-agent-bridge/bin/agent-bridge`
    - Windows：`%USERPROFILE%\.gemini\config\plugins\antigravity-agent-bridge\bin\agent-bridge.exe`
- **想改成“后台放养不阻塞主控”怎么改**：
  - 单次：派发时直接说“派给 Codex 后台放养，不用等”；
  - 长期：在你的全局规则 `~/.gemini/GEMINI.md` 中加上“调用 `agent_dispatch` 后不要执行 `waitCommand`，由我在右侧 Agent Bridge 看板查看进度并手动点击「回传」”。

### 4. 安全边界与常用自定义项

- **沙箱与删除保护**：只读分析/生图默认 `read-only`，代码修改使用 `workspace-write`，默认禁止 `danger-full-access`；看板里的单条/批量删除**仅允许删除本插件拉起的会话**，Codex Desktop 或终端原生对话受保护不会被删。
- **内存阈值调整**：直接在右侧看板右上角「设置（⚙）」中修改软预警阈值（默认 `1536 MB`）与单会话进程树硬上限，自动保存生效。
- **常用环境变量覆盖**（可在 `mcp_config.json` 的 `env` 或系统环境中设置）：
  - `CODEX_CLI_PATH`：强制指定特定路径的 `codex` 可执行文件；
  - `CODEX_HOME`：自定义 Codex 配置与会话目录（默认 `~/.codex`）；
  - `AGENT_BRIDGE_PIPE`：自定义本地 Named Pipe / Unix Socket 路径。

---

## CLI 子命令速查

> Windows 上二进制名为 `agent-bridge.exe`，macOS / Linux 上为 `agent-bridge`。

```bash
# 启动 MCP 服务器（由 Antigravity 按 plugin/mcp_config.json 自动拉起）
agent-bridge serve-mcp --data-dir "<plugin_data_dir>"

# 零轮询阻塞等待一个或多个异步任务完成（支持 --mode all|any，默认 --timeout 1800、--max-result-chars 12000）
agent-bridge wait --mode all <task_id_1> <task_id_2>

# 查看当前版本 / 检查上游 GitHub Releases 更新 / 一键校验 SHA256 并热替换自更新
agent-bridge version
agent-bridge update --check
agent-bridge update

# 查看本机检测到的 Agent 版本与可用模型目录
agent-bridge health
agent-bridge models

# 管理可选的 Pi / OMP 终端 TUI 热附着扩展（也可在面板「设置」中一键安装）
agent-bridge ext status
agent-bridge ext install pi
agent-bridge ext install omp
```

---

## 更新日志与许可证

- 完整版本变更记录见 [CHANGELOG.md](./CHANGELOG.md)（也可在右侧看板「设置 → 插件版本与上游更新」直接查看）
- 开源协议：[MIT](./LICENSE)
