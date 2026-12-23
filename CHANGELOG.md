# 更新日志 (Changelog)

本文件记录 **Antigravity Agent Bridge** 各版本的主要功能更新与问题修复。

## v0.3.15 (2026-12-23)

### 防漏挂等待与唤醒闭环加固
- **新增 Antigravity 引擎级 `Stop` Hook 硬拦截（`plugin/hooks.json` + `agent-bridge hook stop`）**：
  - 当主控在本轮通过 `agent_dispatch` 派发外部任务却漏挂后台 `waitCommand` 并试图结束本轮（`NO_TOOL_CALL` 且 `fullyIdle: true`）时，钩子自动检查本对话当前轮次派发任务的实时挂载与交付状态，返回 `decision: "continue"` 强制拉回补挂等待命令（多并发自动合并为单条 `wait --mode all`，保留 `--pipe`/`--timeout`/`--max-result-chars`）；若任务已结束但主控未接取结果，则提示立即调用 `agent_get_task` 汇报；
  - 已挂后台等待（`fullyIdle: false`）、用户取消/报错、明确要求“放养/不用等”、已触发续轮（`continuationActive: true`）及普通对话零拦截放行，故障严格 fail-open；同步支持 Windows（`bin\agent-bridge.exe`）与 macOS / Linux（`./bin/agent-bridge`）跨平台打包与热更新清理。
- **后端实时等待挂载与结果交付追踪 + 只读 IPC 状态查询**：
  - `TaskRecord` 新增 `dispatchedBy`（区分 `mcp` / `ui`）、实时 `waitAttached`（由 `Store.WaitTasks` 引用计数维护，仅在运行态 `0 ↔ 1` 切换时递增快照版本）与持久化 `resultDelivered`（首次交付通过轻量 `task_delivered` 事件增量同步前端）；
  - 本地 Named Pipe / Unix Socket 新增只读 `task_status` 查询帧，供 `Stop` Hook 在 500ms 预算内精准检查状态且不消费任务结果。
- **MCP 工具防漏挂提醒、看板 8 秒漏挂预警与规则强化**：
  - `agent_dispatch` 描述与返回值新增 `nextAction` 强提示，明确 `agent_dispatch` 不会自动唤醒主控；`agent_open_board` 与 `agent_get_task` 检测到未挂 `wait` 的运行中 MCP 任务时即时告警并附带补挂命令；
  - 右侧看板针对 MCP 派发任务新增 8 秒宽限期后的「主控未挂 wait · 完成后不会自动唤醒」及终态未接取「可点回传发给 Gemini」提示；`plugin/rules/AGENTS.md` 与 `SKILL.md` 将强制后台 `wait` 规则置顶。

---

## v0.3.14 (2026-12-16)

### 问题修复与可观测性增强（回应 Issue #1）
- **暴露实时活跃度与流空闲时长，修复流式更新下 `UpdatedAt` 停滞**：
  - 流式事件（含连续 `delta` 与工具输出）同步推进任务及会话的 `UpdatedAt` 与 `LastEventAt`（仅当活动文案或状态变化时递增看板快照版本，避免每个 token 触发全量重绘；静默告警自身不重置真实空闲时间）；
  - `agent_list_sessions`、`agent_get_task` 与 `agent-bridge wait`（尤其在 `timedOut: true` 时）向后兼容地新增 `lastActivity`、`lastEventAt`、`idleSec` 字段，同时保持会话摘要载荷紧凑、不引入 UI 专用冗余字段。
- **新增 Codex 握手/建连 RPC 超时与可配置主线程静默提醒**：
  - 为 `codex app-server` 的 `initialize`、`thread/start`、`thread/resume`、`thread/unarchive`、`turn/start` 等请求增加 60 秒单次超时，并区分内部清理与外部用户中止避免错误覆盖取消原因；
  - `ResourcePolicy` 新增 `idleTimeoutSec`（默认 `0` 关闭，设置弹窗支持 `1` / `2` / `5` / `10` 分钟，仅周期提醒并写入诊断日志，不强行中止长任务）。
- **加固 `app-server` 子线程通知隔离、畸形完成帧防护与看板重试提示**：
  - 按 `threadId` 与 `turnId` 过滤子代理及非目标回合的 `item/*`、`error`、`turn/completed` 通知，避免同 stdio 通道子代理事件污染主线程正文与错误状态；
  - 忽略畸形、缺少匹配 `turn.id` 或 `inProgress` 状态的 `turn/completed` 帧；进程在回合未完成前提前退出时保留已收正文并返回错误；
  - 重复 `willRetry: true` 通知按次递增展示（`正在重试 · 第 N 次 · ...`），主线程恢复 `item/*` 输出时归零；看板改用独立 `liveStatus` 状态保留重试/静默提示条，不再因插入非 `status` 事件而提前消失。
- **统一有界 `stderr` 环形缓冲并新增轻量轮转诊断日志**：
  - 抽取共享 4 KiB `core.TailBuffer` 供 Codex `app-server` 与 Pi/OMP 复用，消除无界 `stderr` 内存增长；
  - 新增 `${PLUGIN_DATA}/codex-diagnostic.log`（512 KiB 上限 + 单份 `.1` 轮转），记录任务起止、RPC 错误码/超时、重试次数、静默秒数、中止原因及单行截断 `stderr` 尾部摘要，不记录用户 prompt 与回复正文。

---

## v0.3.13 (2026-12-15)

### 新增与体验优化
- **看板「单条消息渲染上限」可调并持久化**：
  - `ResourcePolicy` 新增 `renderMaxKb`（默认 **`64 KiB`**，约 2 万汉字；支持 `16` / `64` / `128` / `256` / `512 KiB` 与不截断 `-1`，兼容旧版 `bridge-state.json`），实时事件流（`Store.AppendEvent`）与 Codex / Pi / OMP 历史会话加载统一按策略执行 UTF-8 安全截断；
  - 设置弹窗修改上限后立即重新加载当前选中会话历史，无需重启或手动切会话；工具调用输出块仍保持 `6–8 KiB` 轻量上限防止大日志卡顿；
  - 修复流式倒灌覆盖：`message` / `task_done` 若因截断短于已流式拼接的完整正文，不再覆盖前端已显示的完整内容。
- **反重力「`wait` 回传主控字数上限」可调并自动同步**：
  - `ResourcePolicy` 新增 `waitMaxResultChars`（默认 **`12,000`** 字；设置弹窗提供 `12,000` / `24,000` / `48,000` / `100,000` 与不截断五档）；
  - `agent_dispatch` 返回的 `waitCommand` 自动按策略附带 `--max-result-chars <N>`（默认 `12000` 保持原命令简洁，不截断时附带 `--max-result-chars 0`），并同步返回 `waitMaxResultChars` 字段及更新合并等待规则说明。

---

## v0.3.12 (2026-12-12)

### 核心修复与跨平台加固
- **彻底修复 `agent-bridge wait` 唤醒僵死与超时不退出（Windows / macOS / Linux）**：
  - `parseWaitArgs` 支持在 `<task_id>` 后追加 `--timeout` / `--mode` 等参数，消除 Go 标准 `flag` 把尾部 `--timeout 600` 误解析为不存在任务 ID 导致死等默认 1800s 的问题；
  - `ipc.WaitTasks` 改为独立 goroutine 隔离阻塞 `Dial`/`Read`/`Close`，支持断管/EOF 重连复查服务端终态，并新增毫秒级 `timeoutMs` 预留服务端回包余量，兼顾精确超时与保留部分已完成任务快照；
  - 多 MCP 实例端点冲突时自动回退至 `-<pid>` 端点并通过 `--pipe` 透传到 `waitCommand`（同步更新 `AGENTS.md` / `SKILL.md` 合并等待规则，彻底监听失败时显式标记 `waitUnavailable`）；优化 `waitCommand` 的 Windows PowerShell 与 Unix Shell 参数转义；修复 macOS IPC 测试 socket 路径超 104 字节上限风险。
- **修复 Codex Worktree 大输出死锁与会话句柄泄漏**：`dispatchManagedExec` 在 `scanner.Err()`（单行超 4 MiB）时主动取消子进程树并关闭 `stdout` 再 `Wait()`；`adapter.go` / `appserver.go` 修复 `defer untrack` 提前值捕获旧键导致的 `rekey` 后句柄泄漏，并校验句柄指针归属避免并发误删。
- **加固 macOS / Linux 进程看门狗、Shell 探测与更新锁**：Unix `watchMemoryLimit` 区分 `ps` 瞬时采样失败与进程树真正退出，避免高负载一次采样超时后永久失效；`envpath_unix` 登录 Shell 探测启用 `Setpgid` + 进程组取消 + `WaitDelay` 防启动阻塞；更新文件锁仅对锁竞争错误重试并校验 `tmpFile.Chmod` 返回值；`Store` 淘汰历史会话时同步清理 `sessEvents`，`agent_list_sessions(limit)` 严格按上限截断，`attach_hot` 无目标会话/别名时直接报错。
- **修复看板三项关键状态缺陷**：`callTool` 统一检查 MCP `isError` 并抛错（不再把失败的删除/中止/派发提示为成功）；聊天框默认 `read-only` 且切换会话时同步 `activeSession.sandbox` 防止只读会话续聊静默提权；后端重启导致 `instanceId` 变化时自动重置 `stateVersion`/`cursor` 与事件缓存，消除重启后冻结与高频空转。

### Pi 1.10.0 适配升级
- **对齐 Pi 1.10.0 RPC 生命周期与防卡死协议**：Pi 通道以 `agent_settled` 作为最终结单信号（OMP 保留 `agent_end` 兼容），完整捕获 `message_end` 的 `stopReason`/`errorMessage`、`auto_retry_start`/`end` 与 `agent_settled.aborted`；解析 `prompt`/`steer`/`follow_up` 的 `data.disposition == "handled"` 防止扩展命令永久等待；对阻塞型 `extension_ui_request`（`select`/`confirm`/`input`/`editor`）自动异步回复 `cancelled: true`；过滤 `toolcall_delta` 杜绝工具参数混入正文；RPC 单行上限提升至 32 MiB（支持 4.5 MiB+ 图片 Base64 帧），并支持 `tool_execution_update` 增量输出、`durationMs`、`mcp__*`/`codemode`/`powershell` 分类与 `stdin` EOF 优雅关闭。
- **收紧只读沙箱与热附着边界**：`read-only` 禁止通过 `tools` 参数越权或传 `+`/`-`/`*` 增量通配符，Pi 只读模式追加 `--no-extensions --no-mcp`；热扩展 `bridge-ext.ts` 仅在 `ctx.mode === "tui"` 下连接注册（防止托管 RPC 误注册）、启用流式 UTF-8 解码、补齐 `set_model` 并对 Pi 监听 `agent_settled`；非显式 `attach_hot` 的只读任务不再静默劫持到热会话。
- **增强 Pi 会话与模型解析**：支持 `PI_CODING_AGENT_DIR` / `PI_CODING_AGENT_SESSION_DIR`、`session_info.name` 正式标题、`thinking_level_change`、基于 `parentId` 链的轻量活动分支历史回溯、裸模型 ID 反查 provider 与 `set_thinking_level` 错误校验及配置回写，非思考模型明确返回 `["off"]`。

---

## v0.3.11 (2026-12-12)

### 问题修复与兼容完善
- **Windows 实时读取注册表 `CODEX_CLI_PATH`（切换 Codex 内核免重启）**：`ResolveBinary()` 在 Windows 上改为实时查询 `HKCU\Environment` 与 `HKLM\...\Environment` 中的 `CODEX_CLI_PATH`（支持 `EXPAND_SZ` 环境变量展开与 `~/` 展开），有效注册表路径优先于父进程残留的旧环境变量；同时 `HealthCache.CheckPath` 改为按当前解析路径维度缓存探测结果，避免切内核后仍拉起旧版 CLI（如误用 `0.174.0` 导致上游拒绝 `gpt-6.3-astra`）或看板长期显示旧版本号；进程显式传入空值 `CODEX_CLI_PATH=""` 时保持禁用全部覆盖。
- **透出 Codex `app-server` 上游重试状态**：收到 `willRetry: true` 的 `error` 通知时不再静默丢弃，去重后通过 `EventStatus`（`正在重试 · ...`）同步更新会话 `LastActivity` 并在看板时间线底部实时展示，恢复正常输出时自动重置并隐藏，彻底消除上游 503/限流退避重试期间看板“无声卡死”的观感。
- **补全 `gpt-6.3-astra` 推理强度兜底与工具描述**：前端 `DEFAULT_EFFORTS.codex` 补入 `persistent`，MCP 工具 `agent_dispatch` 的 `reasoning_effort` 参数说明同步补入 `ultra, persistent`。

---

## v0.3.10 (2026-12-08)

### 新增与调度优化
- **短时同任务自动续接同一会话（避免重复扫描代码库）**：默认 30 分钟窗口内（可在看板「设置」调整或关闭），未显式传 `session_id` 时 `agent_dispatch` 会自动匹配并原子抢占同 `agent`、同 `cwd`、角色/沙箱/模型/生图域兼容的空闲插件会话继续对话（兼容 `-r2` / `-v2` 等轮次别名归一化与重启后状态恢复，且严格不触碰用户在 Codex Desktop / TUI 手动发起的原生对话）；新增 `new_session: true` 显式新建开关，并在 `AGENTS.md` / `SKILL.md` / 工具描述中同步规范多轮复用约束；目标会话文件若已被外部删除则自动无感回退新建会话。

### 问题修复与体验完善
- **安全清理历史旧版二进制与临时包**：更新完成及新版本启动时自动执行 `CleanupOldArtifacts`，仅在正式目标文件就位时清除已知插件路径的 `.old` / `.old.<数字>` 备份、超过 15 分钟的崩溃残留 `.update-*.tmp` 及顶层发布 `.zip` 包，保护并发更新与中断回滚安全。
- **修复 `pending-` 会话迁移窗口失焦空屏**：`Store.MigrateSession` 在同一写锁内原子迁移会话与关联任务；`agent_open_board` 与前端 `applySnapshot` 同时校验 `agent` 与 `taskId` 并保持待定焦点直至真实会话落盘合并事件。
- **修复 Windows PowerShell 未加引号路径去壳 & 全链路管道写保护**：精确识别首个 Windows 可执行文件边界（`.exe`/`.cmd`/`.bat`/`.com`/`.ps1`），支持含空格及 Unicode 路径与带值开关去壳且不误伤普通命令参数；管道只读判定拦截 `sort -ro` 等组合短选项、`sed` 写文件/执行脚本及 `awk` 重定向。
- **加固流式 ANSI 过滤、进程退出排空与失败诊断**：`app-server` 在 `turn/completed` 后关闭 `stdin` 并持续排空 `stdout` + 限时退出，杜绝管道写满阻塞 `Wait()` 且保真外部 `ctx.Err()` 取消状态；`StripANSIStream` 使用定长状态哨兵消除超长 CSI / OSC 跨片泄漏或吞字；实时 `fileChange` 与历史 `apply_patch` 报错统一按 50/50 预算同时保留诊断与 Diff，且纯文本补丁错误推断仅作用于无显式退出码的补丁输出。
- **对齐 Pi/OMP 进程池配置切换、历史回放与 `stderr` 诊断**：复用池内 `rpcSession` 时若 `sandbox`/`tools`/`model` 变更自动重拉带新参数的进程续接原会话；全失败路径统一附带末尾 4 KiB `stderr`。

---

## v0.3.9 (2026-12-08)

### 界面与过程体验优化
- **Codex 执行过程全面语义化展示（仿 Codex 桌面端）**：后端 `app-server` 优先解析原生 `commandActions`（`read` / `search` / `listFiles` / `unknown`）并自动剥离 `/bin/zsh -lc`、`bash -c`、`powershell -Command`、`cmd /c` 等 shell 外壳，彻底替代满屏原始 `commandExecution`；同时解析 `fileChange` 变更文件列表与 Diff、`mcpToolCall` 结果、`imageView` 与 `plan` 增量，并同步将会话状态栏活动文案语义化。
- **连续只读探索自动合并折叠**：时间轴内连续 2 条及以上无错只读探索步骤（读取、搜索、浏览目录）自动归拢为单行 `已探索 N 次搜索 · M 个文件`（运行中动态提示当前步骤），点击可展开逐条查看；实际命令执行、文件修改与失败步骤保持独立醒目呈现，外层折叠徽章同步改为语义统计（`搜索 ×N`、`读取 ×N`、`修改 ×N`、`执行 ×N`）。
- **接入实时与完整命令输出 / Diff 查看器**：新增节流合并的 `tool_output` 流式事件接入 `item/commandExecution/outputDelta` 与 `item/fileChange/outputDelta`（单工具 8 KiB 安全上限防冲爆事件环），运行中的终端命令实时展示尾部输出预览，完成后回填完整 `aggregatedOutput`、`exitCode` 与 `durationMs`；点击任意操作行即可查看完整去壳命令、终端输出或 `+`/`-`/`@@` 高亮 Diff 并一键复制。
- **历史回放与多代理工具展示统一**：Codex 历史 rollout（`function_call` / `custom_tool_call` 与对应 `*_output` 按 `call_id` 关联、`apply_patch` 文件及 Diff 提取）、`codex exec --json`、热附着 watcher 与 Pi/OMP 工具事件统一接入同一套语义分类与输出展示。

---

## v0.3.8 (2026-12-07)

### 问题修复
- **修复看板新建会话 `pending-` 迁移失焦空屏 & 子代理视图被轮询冲白**：从看板「新任务」派发新会话后，后端拿到真实 UUID 迁移会话键时，前端自动跟随 `tasks` 中的新 `sessionKey` 并合并首条本地事件，不再退回空白引导页；嵌套 L2 子代理改为独立暂存状态，不再被后台快照轮询覆盖；消除 `pruneDeletedLocalState` 中的嵌套 `setState` 调用。
- **修复 `agent-bridge wait` 超时抢先断连丢结构化 JSON**：客户端传输上下文在服务端等待超时基础上额外预留 5 秒宽限并接入 `SIGINT`/`SIGTERM` 优雅退出，确保任务超时时始终完整输出服务端回传的结构化 `timedOut: true` JSON；同时限幅 `--timeout >= 1`。
- **修复 Codex 生图同路径零字节截断风险与 `app-server` 握手期中止语义**：`copyFile` 增加 `os.SameFile` 判重并校验 `Close()` 落盘错误；`initialize` / `thread/*` / `turn/start` 任一早退分支统一先保存取消状态再终止子进程，防止 `cmd.Wait()` 阻塞并保真 `context.Canceled`；同步统一 `clientInfo.version`。
- **修复 Codex `model/list` RPC 临时失败误锁 60 分钟缓存**：区分 `rpcAttempted` 与 `rpcSucceeded`，仅 RPC 成功拉回模型时启用 60 分钟长缓存，失败兜底仅保持 5 分钟冷却。
- **修复中文长历史消息截断产生乱码**：Codex 与 Pi/OMP 历史截断统一回退至 `utf8.RuneStart` 字符边界，避免按字节切碎多字节汉字。
- **修复 `pi` / `omp` 启动期中止报错**：`Hub.ControlSession("abort")` 若已成功取消对应后台任务，容忍子进程尚未入池时的 `no active RPC session` 报错。
- **修复 Windows 连续热更新冲突**：当未重启插件连续更新两次时，旧 `.old` 仍被运行中进程占用会导致重命名失败；`updater`、安装脚本与 README 均改为清理可删旧备份并在冲突时回退时间戳备份名 `.old.<ns>`。

---

## v0.3.7 (2026-12-07)

### 问题修复
- **修复 Linux 剪贴板 UTF-8 Locale 覆盖失效**：严格按 POSIX 优先级（`LC_ALL > LC_CTYPE > LANG`）判定生效 Locale；当存在 `LC_ALL=C` / `LC_CTYPE=POSIX` 等冲突项时先剔除旧条目再写入 `LC_CTYPE=C.UTF-8`，避免 Linux glibc `getenv()` 命中旧项导致中文乱码。
- **修复看板弹层 Z-Index 错位与抽屉/弹窗叠加冲突**：调整底部输入栏菜单层级（`z-index: 15`）低于会话抽屉（`20`）与模态弹窗（`30`），防止穿透遮挡；会话抽屉与「新任务 / 设置 / 首次引导」弹窗改为互斥切换；统一 `Esc` 按最顶层优先关闭（输入下拉 → 弹窗 → 抽屉）；收起态不挂载抽屉列表 DOM。
- **修复 Codex `worktree` 模式中止状态保真**：`dispatchManagedExec` 优先返回 `runCtx.Err()`，与 `app-server` 通道一致保留 `context.Canceled` 语义。
- **加固跨发行版与配置加载边界**：Linux 登录 Shell 探测补充 `/usr/bin/bash` 回退，`Store.load()` 加载 `policy` 时同步校验边界（`WaitTimeoutSec` 收敛至 `30..86400`），修正 `README.md` 中 Linux `mktemp` 通用写法。

---

## v0.3.6 (2026-12-07)

### 新增功能
- **正式支持 Linux 桌面版（`linux/amd64` & `linux/arm64`）**：
  - 新增原生 Linux 剪贴板后端（`clipboard_linux.go`），自动识别 Wayland（`wl-copy`）与 X11 / XWayland（`xclip` / `xsel`），并分离后台选区守护进程防阻塞；
  - 扩展 GUI `PATH` 自动补全与 CLI 发现至 Linux（探测 Linux login shell，兼容 `/bin/bash` / `/bin/sh` / `fish`，自动扫描 Linuxbrew、`~/.local/share/pnpm`、`~/.npm/bin`、`~/.codex/bin` 与 `/snap/bin`）；
  - 进程树 RSS 采样统一采用 POSIX 标准 `ps -A -o pid,ppid,pgid,rss`（兼顾 Linux `procps-ng` 零警告与 macOS BSD `ps`）；
  - `scripts/build-install.sh` 升级为 macOS & Linux 通用构建安装脚本，GitHub Releases 同步产出 `linux-amd64` / `linux-arm64` 插件包并支持看板内一键更新。

### 界面优化
- **会话列表改为全宽度按需抽屉**：移除宽屏自动常驻展开的左侧会话栏，窄屏与宽屏下均默认隐藏收起（留出 100% 聊天视野），仅点击顶部「会话」时从左侧滑出，支持点击遮罩、选完会话或按 `Esc` 立即收起。

---

## v0.3.5 (2026-12-07)

### 新增功能
- **看板可视化配置 `wait` 默认等待超时**：在右侧看板「设置（⚙）」新增 `wait 默认等待超时` 下拉框（支持 `5 / 10 / 30 / 60 / 120 / 240 分钟`，持久化保存至 `bridge-state.json`）。
- **主控自动同步超时参数**：修改后 `agent_dispatch` 返回的 `waitCommand` 自动附带 `--timeout <秒>` 并新增 `waitTimeoutSec` 字段，内置规则自动引导主控对齐 `NotificationTimeoutSeconds`；首次使用弹窗同步展示当前默认等待超时并提示可在设置中调整。

---

## v0.3.4 (2026-12-07)

### 问题修复（Windows & macOS）
- **修复任务中止状态误判（双端）**：中止 Codex 会话时改为先取消上下文再终止进程树，并在 `app-server` 未收到 `turn/completed` 且进程异常退出时不再误判成功；`agent_control(action="abort")` 同步取消对应后台任务，确保统一记录为 `aborted`。
- **消除 Windows 后台子进程闪黑框 & 扩容 Job Object**：Windows 下统一为后台 CLI 子进程（`pi.cmd` / `codex.exe` / `omp.exe`）设置 `HideWindow: true`；将 Job Object 进程列表缓冲区从 64 扩容至 256 并兼容 `ERROR_MORE_DATA`，避免大型并发构建时内存监控归零；为 `clipboard_windows.go` 补充 `runtime.KeepAlive` 保活；为 `bridge-state.json` 落盘重命名加入短重试防杀软短暂锁文件。
- **修复 macOS 非 POSIX Shell 兼容**：支持默认登录 `$SHELL` 为 `fish`（按冒号拼接 `$PATH`）以及 `nu`/`tcsh`/`csh`（回退 `/bin/zsh -lc`）。
- **修复 `CODEX_HOME` / `CODEX_CLI_PATH` 波浪号展开**：环境变量中包含 `~/` 时自动展开为用户主目录。
- **优化 macOS 热附着实时性**：`WatchRolloutTurn` 在监听目录的同时监听目标 `.jsonl` 文件本身，解决 macOS `kqueue` 仅靠 1.5s 定时器刷新的延迟。
- **老版 Codex CLI 删除兜底**：当本机 Codex 尚不支持 `codex delete` 子命令时，校验 originator 确认属本插件创建后安全删除对应 rollout 文件。

### 新增功能
- **更新日志三联动**：新增 `CHANGELOG.md`，GitHub Actions 发版时自动提取对应版本中文日志写入 Release Notes，并在右侧看板「设置 → 插件版本与上游更新」内直接展示更新内容。

---

## v0.3.3 (2026-12-07)

### 问题修复（macOS）
- **修复 macOS BSD `ps` 参数差异**：改用跨平台 POSIX 参数 `ps -ax -o pid,ppid,pgid,rss`，修复 macOS 下进程树内存监控、活跃进程数、内存硬限 watchdog 恒为 0 的问题。
- **固定 Unix Socket 路径防 `$TMPDIR` 漂移**：非 Windows 默认固定为 `/tmp/antigravity-agent-bridge-<uid>.sock`（权限 `0600`），避免 macOS GUI 与终端 `$TMPDIR` 不一致导致 `wait` 和热附着断连。
- **统一展开派发请求中的 `~/` 路径**：在 `Hub.DispatchAsync` 入口统一展开 `cwd`、`images`、`output_dir`、`output_file`、`add_dirs` 的 `~/` 前缀。
- **加固 macOS `pbcopy` 中文编码**：清理可能继承的 `__CF_USER_TEXT_ENCODING` 并显式设置 `LANG=en_US.UTF-8`、`LC_ALL=en_US.UTF-8`、`LC_CTYPE=UTF-8`。
- 补全 `codex unarchive` 环境变量置顶、看板外链回退复制改走原生剪贴板、修正 README 中 macOS BSD `mktemp` 写法。

---

## v0.3.2 (2026-12-07)

### 问题修复与优化
- **Codex 模型列表通用兜底 + 60 分钟缓存**：优先毫秒级直读本地 `model_catalog_json` / `models_cache.json`（0 次启动 CLI）；两者均缺失时自动通过官方 `codex app-server` 的 `model/list` RPC 兜底查询并缓存 60 分钟（监听 `config.toml` 变化，失败 5 分钟冷却），自定义模型名同步保留为默认项。
- **修复 `config.toml` 中 `~/` 路径未展开**：正确解析 `model_catalog_json` 与 `projectlessWorkspaceRoot` 中的 `~/` 路径。
- **多版本 NVM 子进程 `PATH` 置顶**：拉起 `codex` / `pi` / `omp` 时把二进制所在目录置于子进程 `PATH` 首位，确保 `#!/usr/bin/env node` 精确命中对应 Node 运行时。

---

## v0.3.1 (2026-12-07)

### 新增功能
- **首次使用默认配置告知弹窗**：首次打开右侧看板自动弹窗说明内置自动分流规则、默认模型来源、`agent-bridge wait` 唤醒机制与安全边界，支持一键复制覆盖规则与本机 `agent-bridge` 路径；已读状态持久化在服务端 `bridge-state.json`（仅弹一次，随时可在「设置」重看）。
- 完善 `README.md` 使用行为、自定义改法与 `wait` 白名单配置说明。

---

## v0.3.0 (2026-12-07)

### 新增功能
- **正式支持 macOS（Apple Silicon `darwin/arm64` & Intel `darwin/amd64`）**：
  - GUI 进程自动补全 `PATH`（login shell / Homebrew / NVM / Volta / fnm / mise / Bun / pnpm / `Codex.app`）；
  - 原生 `pbcopy` 剪贴板写入与独立进程组（`Setpgid`）连根清理及进程树内存监控；
  - 新增 `scripts/build-install.sh`，GitHub Actions 同步产出 `windows-amd64`、`darwin-arm64`、`darwin-amd64` 插件包；
  - 更新器保底写入 `bin/` 可执行权限位（`0755`）并采用新 inode 原子替换，兼容 Apple Silicon 代码签名机制；
  - 前端快捷键提示适配 macOS（`⌘+Enter`）。

---

## v0.2.2 (2026-12-06)

- 精简模型可见工具与 `wait` 返回负载（默认省略重复 `prompt`、头尾截断防爆上下文），完善零轮询等待规范；
- 新增 GitHub Releases 自动检查更新（6 小时缓存）与 SHA256 校验原子热替换自更新。

## v0.2.1 (2026-12-05)

- 支持在总览与会话头对**本插件拉起的对话**执行单条/批量删除，严格保护外部原生对话防误删。

## v0.2.0 (2026-12-04)

- 重构右侧协作看板为 Obsidian 控制台风格，新增插件式思考与工具调用轨迹时间轴（含命令/路径摘要）与 VS Code 风格底部输入卡片。

## v0.1.0 (2026-11-28)

- 首个可用版本：纯 Go 单文件 MCP App 后端，支持 Codex `app-server`、OMP / Pi RPC 并发调度、Named Pipe 零轮询唤醒与 Windows Job Object 进程树管控。
