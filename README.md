# Antigravity Agent Bridge

**Antigravity Agent Bridge** 是面向 Antigravity 2.0 的原生 MCP App 插件，用于在 Antigravity 对话中统一调度本机 **Codex**、**OMP (Oh My Pi)** 与 **Pi** 外部编程代理，提供右侧实时协作看板、多会话并发、每会话进程树内存控制与零轮询异步唤醒回传。

---

## 核心特性

- **轻量单文件纯 Go 后端**：`CGO_ENABLED=0` 编译为单个静态 `agent-bridge.exe`（内嵌单文件前端，空闲工作集约 `8–16 MB`）。不监听任何本地 TCP 端口，全部通信通过 MCP `stdio` 与 Windows Named Pipe（`\\.\pipe\antigravity-agent-bridge`）完成。
- **Codex Desktop 双向可见 + 原生生图自动落盘**：
  - 托管会话基于官方 `codex app-server` JSON-RPC 协议，新建对话原生带有 `source="vscode"`，自动出现在 Codex 桌面版侧边栏；
  - 支持逐字流式输出、`summary: "auto"` 思考摘要与实时活动状态条、`.jsonl` / `.jsonl.zst` 历史聊天预览、归档会话自动 `unarchive` 续聊，以及 Codex 嵌套 L2 子代理（`thread_spawn`）按父会话折叠归组；
  - 支持传入参考图（`images`）调用 Codex 原生 `image_generation`，新增图片自动落盘到当前工作区 `<cwd>/generated_images/`（或指定的 `output_dir` / `output_file`）并在看板中一键复制路径。
- **多子代理并发与每会话进程树内存控制**：
  - 同一 Agent 支持多个并行会话（以 `(agent, session_id)` 为主键，支持自定义 `alias`），支持在总览与会话头对**由本插件拉起的对话**执行单条/勾选批量删除（自动同步清理插件记录与底层会话文件，并严格保护外部原生对话防误删）；
  - 每个受控子代理进程树绑定独立 Windows Job Object（`JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` + 可选 `JOB_OBJECT_LIMIT_JOB_MEMORY`），实时统计整棵进程树内存与进程数，中止或关闭时连同孙子进程一并清理；
  - `omp` / `pi` 受控 RPC 进程闲置 `2 分钟` 自动回收释放内存；面板支持软告警阈值（默认 `1536 MB`）与可选每会话硬上限。
- **零轮询异步唤醒**：派发任务返回 `waitCommand`，通过 `agent-bridge.exe wait [--mode all|any] <task_id...>` 在 Named Pipe 上阻塞等待，任务结束立即唤醒主控继续后续步骤。
- **毫秒级首屏与高密度右侧看板**：
  - 启动后台异步预热健康状态、模型目录（5 分钟 TTL 缓存）与 Codex `(path, mtime, size)` 增量元数据缓存，避免打开面板阻塞；
  - 看板采用原生插件风格 Obsidian 控制台设计（适配深/浅宿主主题），支持插件式思考与工具调用轨迹时间轴（含命令/文件路径摘要）、VS Code 风格底部输入卡片、GFM Markdown 渲染、60ms 流式合帧、`React.memo` 历史气泡隔离与 60 块分页窗口；
  - 全部复制按钮（会话 ID、回复、代码块、图片路径）通过 Go 原生 Win32 剪贴板 API 写入系统剪贴板，不受沙盒 iframe 限制。

---

## 目录结构

```text
.
├── cmd/agent-bridge/        # CLI 入口（serve-mcp / wait / models / health / ext）
├── internal/
│   ├── adapter/
│   │   ├── codex/           # Codex app-server 通道、exec 兜底、.jsonl/.zst 增量目录与生图归集
│   │   └── pifamily/        # OMP / Pi RPC 进程池（2 分钟空闲回收）、模型发现与历史读取
│   ├── clipboard/           # Windows 原生 Win32 剪贴板写入
│   ├── core/                # Hub、Store（按会话分桶事件环）、HealthCache 与核心类型
│   ├── extmgr/              # 可选 Pi / OMP TUI 热附着扩展管理
│   ├── ipc/                 # Windows Named Pipe / Unix Socket 服务端与 wait 客户端
│   ├── mcp/                 # MCP JSON-RPC 服务器、模型工具与 App-only 内部工具
│   ├── proclimit/           # Windows Job Object 每会话进程树内存监控与树级终止
│   └── ui/                  # 内嵌单文件前端资源（go:embed dist/index.html）
├── plugin/                  # Antigravity 插件清单、MCP 配置、内置规则与技能
│   ├── plugin.json
│   ├── mcp_config.json
│   ├── assets/logo.svg
│   ├── rules/AGENTS.md
│   └── skills/agent-bridge/SKILL.md
├── scripts/
│   └── build-install.ps1    # 前端打包、Go 测试交叉编译与热安装脚本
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

`app_snapshot`、`app_wait_events`、`app_dispatch`、`app_control`（含 `copy` / `abort_all` / `set_policy` / `rename`）、`app_models`、`app_history`、`app_extensions`、`app_update`（后台 6 小时缓存静默检查 GitHub Releases 上游更新，支持看板内一键 SHA256 校验热替换自更新）。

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
if (Test-Path $exe) {
    Remove-Item -Force "$exe.old" -ErrorAction SilentlyContinue
    Move-Item -Force $exe "$exe.old"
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

## CLI 子命令速查

```powershell
# 启动 MCP 服务器（由 Antigravity 按 plugin/mcp_config.json 自动拉起）
agent-bridge.exe serve-mcp --data-dir "<plugin_data_dir>"

# 零轮询阻塞等待一个或多个异步任务完成（支持 --mode all|any，默认 --timeout 1800、--max-result-chars 12000）
agent-bridge.exe wait --mode all <task_id_1> <task_id_2>

# 查看当前版本 / 检查上游 GitHub Releases 更新 / 一键校验 SHA256 并热替换自更新
agent-bridge.exe version
agent-bridge.exe update --check
agent-bridge.exe update

# 查看本机检测到的 Agent 版本与可用模型目录
agent-bridge.exe health
agent-bridge.exe models

# 管理可选的 Pi / OMP 终端 TUI 热附着扩展（也可在面板「设置」中一键安装）
agent-bridge.exe ext status
agent-bridge.exe ext install pi
agent-bridge.exe ext install omp
```

---

## 许可证

[MIT](./LICENSE)
