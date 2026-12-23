---
name: agent-bridge
description: 通过 Antigravity Agent Bridge 统一调度本机 Codex、OMP 与 Pi 多并发会话及 Codex 原生生图/参考图改图，支持右侧实时看板、Codex 桌面版双向可见、工作区生图自动落盘与零轮询异步唤醒回传。
---

# Antigravity Agent Bridge 协作指南

本插件由单文件 Go 二进制驱动（支持 Windows、macOS 与 Linux），提供 MCP App（右侧实时看板 + 调度工具）、Windows Named Pipe / Unix Socket 异步等待回传、每会话进程树内存控制（Windows Job Object / Unix 进程组），以及 Codex 原生 `app-server` 通道（新建对话默认在 Codex 桌面版可见）。

## 标准协作流程

1. **按需查看会话与模型**：
   - 调用 `agent_list_sessions` 查看托管会话、热附着会话与历史会话（若用户从右侧看板复制了完整会话 ID，可直接作为 `session_id` 续聊）。
   - 需要指定非默认模型或思考强度时，调用 `agent_list_models` 获取本机最新可用模型列表。
2. **派发任务与聚焦看板**：
   - 调用 `agent_dispatch`：
     - `agent`：`codex` / `omp` / `pi`
     - `prompt`：具体指令（派给 Codex / GPT 时务必写清最小验收范围，要求精简校验、避免反复复检与冗余防御代码）
     - `cwd`：**始终传入当前 Antigravity 对话的工作区路径**，确保会话归属正确且生图自动落盘到工作区
     - `model` / `reasoning_effort`：用户未指定时**省略不传**，直接沿用本机配置（Codex 默认沿用 `~/.codex/config.toml` 的默认模型与思考强度）；用户明确指定时必须原样透传
     - `sandbox`：由主控显式指定（只读分析与纯生图传 `read-only`，代码修改传 `workspace-write`，禁止默认 `danger-full-access`）
     - **同任务短时自动续接（避免重复读代码）**：默认 30 分钟窗口内（可在看板「设置」调整或关闭），`agent_dispatch` 会自动续接同 `agent`、同 `cwd` 且角色/沙箱兼容的空闲插件会话。多轮返修复审、迭代编码或连续改图时，优先透传上一轮返回的 `session_id` 或保持**固定不变**的角色 `alias`（如 `codex-review`、`codex-impl`，**严禁**追加 `-r2` / `-v2` 等轮次后缀）；仅在切换完全无关的新任务、并发分片或需要对同一外部代理刚写的代码做独立洁净室审查时，显式传 `new_session: true`
     - `alias`：同 Agent 多并发分角色时指定稳定角色别名（如 `codex-api`、`codex-review`）
     - `new_session`：仅在需要强制新建独立对话（无关新需求 / 独立洁净室复审）时传 `true`
     - `session_id` + `resume: true`：显式指定已有会话续聊（Codex 归档会话会自动尝试 `unarchive`）
     - `session_id` + `attach_hot: true`：热附着已打开的 Codex Desktop/TUI 或已装热扩展的 `pi` / `omp` TUI
     - `memory_limit_mb`：可选，为单个高内存子代理进程树设置内存硬上限（MB；0 表示沿用全局策略）
   - 需要打开或切换聚焦右侧 **Agent Bridge** 面板时，可将 `agent_open_board(session_key)` 与后台 `run_command(waitCommand)` **并行调用**（`agent_dispatch` 本身不重复声明 UI 入口，且属于普通 MCP 调用、**不会自动唤醒主控**，切勿仅打开看板就结束本轮而漏挂 `waitCommand`）。
3. **Codex 原生生图与参考图改图**：
   - 使用 `agent_dispatch(agent="codex", sandbox="read-only", cwd="<当前工作区>", ...)`：
     - 传参考图：使用 `images: ["/path/to/ref1.png", ...]`（或 Windows 路径）
     - 指定落盘位置：可选传 `output_file`（单图直出目标文件）或 `output_dir`（批量归集目录）；**未指定时后端自动将本轮新增图片复制到 `<cwd>/generated_images/`**，并在任务结果的 `generated_images` 字段与右侧看板中返回最终路径
     - 提示词写清：明确要求调用原生图像生成工具直接出图（不用 matplotlib/ASCII 代替）、构图比例、风格配色、必须出现的精确文字及禁止元素
   - 任务完成后**必须调用 `read_file` 目视验收**返回的 `generated_images`；需微调时直接复用同一 `session_id` + `resume: true` 多轮改图。
4. **严格限制 Codex / GPT 过度校验（强制）**：
   - 派单给 Codex / GPT 写代码或改 Bug 时，在任务要求中明确边界：
     - **执行层**：只做一次与改动直接相关的最小必要构建/专项测试验证，严禁无新改动反复重跑测试、严禁反复重读已看文件、严禁为小改额外编写大堆测试或冒烟脚本；
     - **代码层**：仅在外部输入、IO 与公共接口边界做必要校验，内部可信路径严禁堆砌冗余判空、重复验证包装层或假设性兜底代码。
5. **零轮询休眠与省额度调度（强制）**：
   - **任务分流**：1–2 步可完成的轻量读改由主控直接处理；多文件修改、长程编译调试、批量代码审查与原生生图再派发外部 Agent，以最大化节省主控额度。
   - **强制挂载后台 `wait` + 立即停工（无自动唤醒）**：`agent_dispatch` 只是普通 MCP 工具调用，Antigravity **不会**在外部代理结束时自动唤醒主控（不同于内置子代理）。除非用户明确要求“后台放养”，否则**必须在结束本轮前**将返回的 `waitCommand` 通过 `run_command` 放入后台（`WaitMsBeforeAsync: 500`，`NotificationTimeoutSeconds` 对齐返回的 `waitTimeoutSec`，默认 `1800`），严禁未挂 `waitCommand` 就回复“正在等待完成”；挂好后再**立即结束本轮、不再调用工具**，让外层主控彻底挂起（0 Token 消耗），等待后台任务退出自动唤醒：
     - 单个任务：直接执行返回的 `waitCommand`（默认 `--timeout 1800`、`--max-result-chars 12000`，均可在看板「设置」中自定义或关闭字数截断；默认省略重复的 `prompt` 回显；若结果被截断可再调用 `agent_get_task(task_id)` 获取全文）
     - 多个并发任务：复用 `waitCommand` 中的二进制路径合并为单条 `<agent-bridge 可执行路径> wait --mode all <id1> <id2>`（或 `--mode any`；若 `waitCommand` 含 `--pipe`、`--timeout` 或 `--max-result-chars` 需原样保留），避免每个子任务单独唤醒主控一次
   - 严禁循环调 `agent_get_task` 或 `sleep` 轮询；看板已打开且无需切换焦点时不必重复调用 `agent_open_board`。
   - 放养后台任务无需等待，用户可在右侧看板实时观察并在「总览」里批量管理或点击「回传」。
6. **过程控制**：
   - 使用 `agent_control` 对运行中会话执行 `abort`、`steer`、`follow_up`、`set_model` 或 `close`。
