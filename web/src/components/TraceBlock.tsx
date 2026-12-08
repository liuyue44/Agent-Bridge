import React, { useMemo, useState } from "react";
import {
  IconAlertCircle,
  IconCheck,
  IconChevronRight,
  IconCopy,
  IconCpu,
  IconFileCode,
  IconFileDiff,
  IconFolder,
  IconPhoto,
  IconSearch,
  IconSparkles,
  IconTerminal2,
  IconTool,
  IconWorld,
  IconX,
} from "@tabler/icons-react";
import { MarkdownView } from "./MarkdownView";

export type ToolActionKind =
  | "read"
  | "search"
  | "list"
  | "edit"
  | "run"
  | "web"
  | "mcp"
  | "image"
  | "agent"
  | "tool";

export type TraceStep =
  | {
      id: string;
      kind: "thinking";
      text: string;
      timestamp?: string;
    }
  | {
      id: string;
      kind: "tool";
      toolName: string;
      toolAction?: string;
      detail?: string;
      command?: string;
      output?: string;
      exitCode?: number;
      durationMs?: number;
      done: boolean;
      isError?: boolean;
      timestamp?: string;
    };

export interface TraceBlockData {
  id: string;
  kind: "trace";
  steps: TraceStep[];
  taskId?: string;
  timestamp: string;
}

interface TraceBlockProps {
  block: TraceBlockData;
  isLiveTail?: boolean;
  onOpenLink: (url: string) => void;
  onCopyText: (text: string) => Promise<boolean>;
  flash: (message: string) => void;
}

interface ToolDisplayItem {
  kind: "tool";
  id: string;
  action: ToolActionKind;
  toolName: string;
  detail?: string;
  command?: string;
  output?: string;
  exitCode?: number;
  durationMs?: number;
  count: number;
  done: boolean;
  isError?: boolean;
  timestamp?: string;
}

interface ExploreGroupItem {
  kind: "explore_group";
  id: string;
  items: ToolDisplayItem[];
  readCount: number;
  searchCount: number;
  listCount: number;
  running: boolean;
}

type DisplayItem =
  | {
      kind: "thinking";
      step: Extract<TraceStep, { kind: "thinking" }>;
    }
  | ToolDisplayItem
  | ExploreGroupItem;

const VALID_ACTIONS = new Set<ToolActionKind>([
  "read",
  "search",
  "list",
  "edit",
  "run",
  "web",
  "mcp",
  "image",
  "agent",
  "tool",
]);

function splitLeadingExecToken(s: string): [string, string] {
  if (s.startsWith('"') || s.startsWith("'")) {
    const q = s[0];
    const end = s.indexOf(q, 1);
    if (end > 1) {
      return [s.slice(1, end), s.slice(end + 1).trim()];
    }
  }
  if (/^[A-Za-z]:[\\/]/.test(s) || s.startsWith("\\\\")) {
    const extMatch = s.match(/^([^"']*?\.(?:exe|cmd|bat|com|ps1))(?:\s+([\s\S]*))?$/i);
    if (extMatch) {
      return [extMatch[1], (extMatch[2] || "").trim()];
    }
  }
  const sp = s.search(/\s/);
  return sp < 0 ? [s, ""] : [s.slice(0, sp), s.slice(sp + 1).trim()];
}

function stripLegacyShellWrapper(raw?: string): string | undefined {
  if (!raw) return undefined;
  const s = raw.trim();
  const unixMatch = s.match(/^(?:\/[^\s]+\/)?(?:zsh|bash|sh|dash|fish)\s+-[a-z]*c\s+(['"])([\s\S]*)\1$/);
  if (unixMatch && unixMatch[2]) {
    return unixMatch[1] === '"' ? unixMatch[2].replace(/\\(["\\$`])/g, "$1").trim() : unixMatch[2].trim();
  }
  const [execTok, afterExec] = splitLeadingExecToken(s);
  const base = (execTok.split(/[\\/]/).pop() || "").toLowerCase();
  if ((base === "pwsh" || base === "pwsh.exe" || base === "powershell" || base === "powershell.exe") && afterExec) {
    const psTail = afterExec.match(
      /^(?:(?:-(?:NoProfile|NoLogo|NonInteractive|NoP|NoL|STA|MTA)|-(?:ExecutionPolicy|EP|InputFormat|OutputFormat|WindowStyle|W)\s+\S+)\s+)*-(?:Command|c)\s+([\s\S]+)$/i
    );
    if (psTail && psTail[1]) {
      const body = psTail[1].trim();
      if ((body.startsWith('"') && body.endsWith('"')) || (body.startsWith("'") && body.endsWith("'"))) {
        return body.slice(1, -1).trim();
      }
      return body;
    }
  }
  return s;
}

function resolveToolAction(toolAction?: string, toolName?: string): ToolActionKind {
  if (toolAction && VALID_ACTIONS.has(toolAction as ToolActionKind)) {
    return toolAction as ToolActionKind;
  }
  const lower = (toolName || "").toLowerCase().trim();
  if (
    lower === "read" ||
    lower === "read_file" ||
    lower === "view" ||
    lower === "view_file" ||
    lower === "image_view" ||
    lower === "imageview"
  ) {
    return "read";
  }
  if (lower === "search" || lower === "grep" || lower === "rg" || lower === "find_in_files") {
    return "search";
  }
  if (lower === "list" || lower === "listfiles" || lower === "ls" || lower === "find" || lower === "glob" || lower === "list_dir") {
    return "list";
  }
  if (
    lower === "edit" ||
    lower === "write" ||
    lower === "patch" ||
    lower === "apply_patch" ||
    lower === "filechange" ||
    lower === "file_change" ||
    lower === "edit_file" ||
    lower === "write_file"
  ) {
    return "edit";
  }
  if (lower === "web_search" || lower === "websearch" || lower === "search_web") {
    return "web";
  }
  if (lower === "image_generation" || lower === "imagegeneration") {
    return "image";
  }
  if (lower === "collabagenttoolcall" || lower === "subagent" || lower === "spawn_agent" || lower === "wait") {
    return "agent";
  }
  if (
    lower === "commandexecution" ||
    lower === "command_execution" ||
    lower === "exec_command" ||
    lower === "shell_command" ||
    lower === "shell" ||
    lower === "exec" ||
    lower === "bash" ||
    lower === "terminal"
  ) {
    return "run";
  }
  if (lower.includes("/")) return "mcp";
  if (lower.includes("search") || lower.includes("grep")) return "search";
  if (lower.includes("read") || lower.includes("view")) return "read";
  if (lower.includes("edit") || lower.includes("write") || lower.includes("patch") || lower.includes("file")) return "edit";
  if (lower.includes("bash") || lower.includes("shell") || lower.includes("exec") || lower.includes("command")) return "run";
  return "tool";
}

function isExploreAction(action: ToolActionKind): boolean {
  return action === "read" || action === "search" || action === "list";
}

function actionLabel(action: ToolActionKind, toolName: string, running = false): string {
  switch (action) {
    case "read":
      return running ? "正在读取" : "读取";
    case "search":
      return running ? "正在搜索" : "搜索";
    case "list":
      return running ? "正在浏览" : "浏览";
    case "edit":
      return running ? "正在修改" : "修改";
    case "run":
      return running ? "正在执行" : "执行";
    case "web":
      return running ? "正在联网搜索" : "联网搜索";
    case "image":
      return running ? "正在生成图片" : "生成图片";
    case "agent":
      return running ? "子代理运行中" : "子代理";
    case "mcp":
      return running ? `正在调用 ${toolName}` : toolName;
    default:
      return running ? `正在执行 ${toolName}` : toolName;
  }
}

function badgeLabelForStep(action: ToolActionKind, toolName: string): string {
  switch (action) {
    case "read":
      return "读取";
    case "search":
      return "搜索";
    case "list":
      return "浏览";
    case "edit":
      return "修改";
    case "run":
      return "执行";
    case "web":
      return "联网";
    case "image":
      return "生图";
    case "agent":
      return "子代理";
    default:
      return toolName;
  }
}

function renderActionIcon(action: ToolActionKind) {
  switch (action) {
    case "search":
      return <IconSearch size={13} stroke={1.85} className="trace-tool-ico" />;
    case "read":
      return <IconFileCode size={13} stroke={1.85} className="trace-tool-ico" />;
    case "list":
      return <IconFolder size={13} stroke={1.85} className="trace-tool-ico" />;
    case "edit":
      return <IconFileDiff size={13} stroke={1.85} className="trace-tool-ico" />;
    case "run":
      return <IconTerminal2 size={13} stroke={1.85} className="trace-tool-ico" />;
    case "web":
      return <IconWorld size={13} stroke={1.85} className="trace-tool-ico" />;
    case "image":
      return <IconPhoto size={13} stroke={1.85} className="trace-tool-ico" />;
    case "agent":
      return <IconCpu size={13} stroke={1.85} className="trace-tool-ico" />;
    default:
      return <IconTool size={13} stroke={1.85} className="trace-tool-ico" />;
  }
}

function extractThoughtHeadline(text: string, maxLen = 58): string {
  const lines = text.split(/\r?\n/);
  let first = "";
  for (const raw of lines) {
    const cleaned = raw
      .trim()
      .replace(/^#{1,6}\s+/, "")
      .replace(/^[-*+>\s]+/, "")
      .replace(/\*\*(.+?)\*\*/g, "$1")
      .replace(/__(.+?)__/g, "$1")
      .replace(/`([^`]+)`/g, "$1")
      .replace(/\s+/g, " ")
      .trim();
    if (cleaned) {
      first = cleaned;
      break;
    }
  }
  if (!first) return "思考过程";
  if (first.length <= maxLen) return first;
  return `${first.slice(0, maxLen - 1)}…`;
}

function summarizeToolCounts(steps: TraceStep[]): { total: number; running: number; errors: number; badges: string[] } {
  const counts = new Map<string, number>();
  let total = 0;
  let running = 0;
  let errors = 0;
  for (const step of steps) {
    if (step.kind !== "tool") continue;
    total++;
    if (!step.done) running++;
    if (step.isError) errors++;
    const act = resolveToolAction(step.toolAction, step.toolName);
    const label = badgeLabelForStep(act, step.toolName);
    counts.set(label, (counts.get(label) || 0) + 1);
  }
  const badges = [...counts.entries()]
    .slice(0, 3)
    .map(([name, c]) => (c > 1 ? `${name} ×${c}` : name));
  return { total, running, errors, badges };
}

function toToolDisplayItem(step: Extract<TraceStep, { kind: "tool" }>): ToolDisplayItem {
  const action = resolveToolAction(step.toolAction, step.toolName);
  const cleanDetail = stripLegacyShellWrapper(step.detail);
  const cleanCmd = stripLegacyShellWrapper(step.command);
  return {
    kind: "tool",
    id: step.id,
    action,
    toolName: step.toolName,
    detail: cleanDetail,
    command: cleanCmd,
    output: step.output,
    exitCode: step.exitCode,
    durationMs: step.durationMs,
    count: 1,
    done: step.done,
    isError: step.isError,
    timestamp: step.timestamp,
  };
}

function groupDisplayItems(steps: TraceStep[]): DisplayItem[] {
  const out: DisplayItem[] = [];
  let exploreRun: ToolDisplayItem[] = [];

  const flushExplore = () => {
    if (exploreRun.length === 0) return;
    if (exploreRun.length === 1) {
      out.push(exploreRun[0]);
    } else {
      let readCount = 0;
      let searchCount = 0;
      let listCount = 0;
      let running = false;
      for (const it of exploreRun) {
        if (it.action === "read") readCount++;
        else if (it.action === "search") searchCount++;
        else if (it.action === "list") listCount++;
        if (!it.done) running = true;
      }
      out.push({
        kind: "explore_group",
        id: `exp-${exploreRun[0].id}`,
        items: exploreRun,
        readCount,
        searchCount,
        listCount,
        running,
      });
    }
    exploreRun = [];
  };

  for (const step of steps) {
    if (step.kind === "thinking") {
      flushExplore();
      out.push({ kind: "thinking", step });
      continue;
    }

    const item = toToolDisplayItem(step);
    if (isExploreAction(item.action) && !item.isError) {
      exploreRun.push(item);
      continue;
    }

    flushExplore();
    const prev = out[out.length - 1];
    if (
      prev &&
      prev.kind === "tool" &&
      !prev.detail &&
      !prev.command &&
      !prev.output &&
      !item.detail &&
      !item.command &&
      !item.output &&
      prev.action === item.action &&
      prev.toolName === item.toolName &&
      prev.done === item.done &&
      Boolean(prev.isError) === Boolean(item.isError)
    ) {
      prev.count += 1;
      continue;
    }
    out.push(item);
  }
  flushExplore();
  return out;
}

function formatCharCount(n: number): string {
  if (n >= 1000) return `${(n / 1000).toFixed(1)}k 字`;
  return `${n} 字`;
}

function formatDurationMs(ms?: number): string {
  if (!ms || ms < 200) return "";
  if (ms < 1000) return `${ms}ms`;
  return `${(ms / 1000).toFixed(ms >= 10000 ? 0 : 1)}s`;
}

function formatExploreSummary(group: ExploreGroupItem): string {
  const parts: string[] = [];
  if (group.searchCount > 0) parts.push(`${group.searchCount} 次搜索`);
  if (group.readCount > 0) parts.push(`${group.readCount} 次读取`);
  if (group.listCount > 0) parts.push(`${group.listCount} 次浏览`);
  const detail = parts.join(" · ") || `${group.items.length} 步`;
  return group.running ? `正在探索 · ${detail}` : `已探索 ${detail}`;
}

function tailLines(text: string, maxLines = 10): string {
  const trimmed = text.trimEnd();
  if (!trimmed) return "";
  const lines = trimmed.split("\n");
  if (lines.length <= maxLines) return trimmed;
  return "…\n" + lines.slice(lines.length - maxLines).join("\n");
}

function countOutputLines(text: string): number {
  const trimmed = text.trim();
  if (!trimmed) return 0;
  return trimmed.split("\n").length;
}

function renderOutputContent(output: string, isDiff: boolean) {
  if (!isDiff) {
    return <pre className="trace-tool-pre">{output}</pre>;
  }
  const lines = output.split("\n");
  return (
    <pre className="trace-tool-pre">
      {lines.map((line, i) => {
        let cls = "";
        if (line.startsWith("+") && !line.startsWith("+++")) cls = "trace-diff-add";
        else if (line.startsWith("-") && !line.startsWith("---")) cls = "trace-diff-del";
        else if (line.startsWith("@@") || line.startsWith("=== ")) cls = "trace-diff-hunk";
        return (
          <span key={i} className={cls ? `trace-diff-line ${cls}` : "trace-diff-line"}>
            {line}
            {i < lines.length - 1 ? "\n" : ""}
          </span>
        );
      })}
    </pre>
  );
}

function TraceThoughtStep({
  step,
  defaultOpen,
  onOpenLink,
  onCopyText,
}: {
  step: Extract<TraceStep, { kind: "thinking" }>;
  defaultOpen: boolean;
  onOpenLink: (url: string) => void;
  onCopyText: (text: string) => Promise<boolean>;
}) {
  const isShort = step.text.length <= 280 && step.text.split("\n").length <= 5;
  const [open, setOpen] = useState(defaultOpen || isShort);
  const effectiveOpen = isShort ? true : open;
  const headline = useMemo(() => extractThoughtHeadline(step.text, 64), [step.text]);

  if (isShort) {
    return (
      <div className="trace-step trace-step-thought">
        <span className="trace-node thought" aria-hidden="true" />
        <div className="trace-thought-inline">
          <MarkdownView text={step.text} onOpenLink={onOpenLink} onCopyText={onCopyText} />
        </div>
      </div>
    );
  }

  return (
    <div className={`trace-step trace-step-thought ${effectiveOpen ? "is-open" : ""}`}>
      <span className="trace-node thought" aria-hidden="true" />
      <div className="trace-thought-col">
        <button
          type="button"
          className="trace-thought-toggle"
          onClick={() => setOpen((v) => !v)}
          aria-expanded={effectiveOpen}
        >
          <IconChevronRight size={13} stroke={2} className="trace-sub-chevron" />
          <span className="trace-thought-headline">{headline}</span>
          <span className="trace-meta-pill mono-metric">{formatCharCount(step.text.length)}</span>
        </button>
        {effectiveOpen && (
          <div className="trace-thought-content">
            <MarkdownView text={step.text} onOpenLink={onOpenLink} onCopyText={onCopyText} />
          </div>
        )}
      </div>
    </div>
  );
}

function TraceToolRow({
  item,
  compact = false,
  onCopyText,
  flash,
}: {
  item: ToolDisplayItem;
  compact?: boolean;
  onCopyText: (text: string) => Promise<boolean>;
  flash: (message: string) => void;
}) {
  const [expanded, setExpanded] = useState(false);

  const verb = actionLabel(item.action, item.toolName, !item.done);
  const fullCmd = item.command || "";
  const hasOutput = Boolean(item.output && item.output.trim().length > 0);
  const hasDistinctCmd = Boolean(fullCmd && fullCmd !== item.detail);
  const isLongDetail = Boolean(item.detail && item.detail.length > 60);
  const canExpand = hasOutput || hasDistinctCmd || isLongDetail || Boolean(fullCmd && fullCmd.includes("\n"));
  const durationLabel = formatDurationMs(item.durationMs);
  const outputLines = useMemo(() => (hasOutput ? countOutputLines(item.output!) : 0), [hasOutput, item.output]);
  const showLivePreview = !compact && !expanded && !item.done && item.action === "run" && hasOutput;
  const isDiffOutput = item.action === "edit";

  return (
    <div
      className={`trace-step trace-step-tool ${compact ? "is-compact" : ""} ${
        !item.done ? "is-running" : item.isError ? "is-error" : ""
      }`}
    >
      {!compact && (
        <span
          className={`trace-node tool ${!item.done ? "running" : item.isError ? "error" : "done"}`}
          aria-hidden="true"
        >
          {!item.done ? null : item.isError ? (
            <IconX size={9} stroke={2.6} />
          ) : (
            <IconCheck size={9} stroke={2.6} />
          )}
        </span>
      )}
      <div className="trace-tool-col">
        <div
          className={`trace-tool-line ${canExpand ? "clickable" : ""}`}
          onClick={canExpand ? () => setExpanded((v) => !v) : undefined}
          title={fullCmd || item.detail || verb}
        >
          {renderActionIcon(item.action)}
          <span className={`trace-tool-verb act-${item.action}`}>{verb}</span>
          {item.count > 1 && <span className="trace-tool-count mono-metric">×{item.count}</span>}
          {item.detail && <span className="trace-tool-detail">{item.detail}</span>}
          {!item.done && <span className="trace-tool-state running">运行中</span>}
          {item.done && item.isError && (
            <span className="trace-tool-state error mono-metric">
              {typeof item.exitCode === "number" && item.exitCode !== 0 ? `exit ${item.exitCode}` : "失败"}
            </span>
          )}
          {durationLabel && <span className="trace-tool-meta mono-metric">{durationLabel}</span>}
          {hasOutput && !expanded && (
            <span className="trace-tool-out-hint mono-metric">
              {isDiffOutput ? "Diff" : outputLines > 1 ? `${outputLines} 行` : "输出"}
            </span>
          )}
          {canExpand && (
            <IconChevronRight
              size={12}
              stroke={2}
              className={`trace-tool-chevron ${expanded ? "open" : ""}`}
            />
          )}
        </div>

        {showLivePreview && (
          <pre className="trace-tool-live-out">{tailLines(item.output!, 10)}</pre>
        )}

        {expanded && canExpand && (
          <div className="trace-tool-drawer">
            {(fullCmd || (!hasOutput && item.detail)) && (
              <div className="trace-tool-section">
                <div className="trace-tool-section-head">
                  <span>{item.action === "edit" ? "变更文件" : item.action === "run" ? "命令" : "参数 / 命令"}</span>
                  <button
                    type="button"
                    className="mini-action"
                    onClick={async (e) => {
                      e.stopPropagation();
                      const ok = await onCopyText(fullCmd || item.detail || "");
                      flash(ok ? "已复制命令" : "复制失败");
                    }}
                  >
                    <IconCopy size={12} stroke={1.75} />
                    <span>复制</span>
                  </button>
                </div>
                <pre className="trace-tool-pre trace-tool-cmd">{fullCmd || item.detail}</pre>
              </div>
            )}

            {hasOutput && (
              <div className="trace-tool-section">
                <div className="trace-tool-section-head">
                  <span>
                    {isDiffOutput ? "文件变更 (Diff)" : "输出"}
                    {typeof item.exitCode === "number" ? ` · exit ${item.exitCode}` : ""}
                    {outputLines > 0 ? ` · ${outputLines} 行` : ""}
                  </span>
                  <button
                    type="button"
                    className="mini-action"
                    onClick={async (e) => {
                      e.stopPropagation();
                      const ok = await onCopyText(item.output || "");
                      flash(ok ? "已复制输出" : "复制失败");
                    }}
                  >
                    <IconCopy size={12} stroke={1.75} />
                    <span>复制</span>
                  </button>
                </div>
                {renderOutputContent(item.output!.trimEnd(), isDiffOutput)}
              </div>
            )}
          </div>
        )}
      </div>
    </div>
  );
}

function TraceExploreGroup({
  group,
  onCopyText,
  flash,
}: {
  group: ExploreGroupItem;
  onCopyText: (text: string) => Promise<boolean>;
  flash: (message: string) => void;
}) {
  const [expanded, setExpanded] = useState(false);
  const summary = formatExploreSummary(group);
  const activeItem = group.items[group.items.length - 1];
  const liveSnippet =
    group.running && activeItem
      ? `${actionLabel(activeItem.action, activeItem.toolName)} ${activeItem.detail || ""}`.trim()
      : "";

  return (
    <div className={`trace-step trace-step-tool trace-step-explore ${group.running ? "is-running" : ""}`}>
      <span
        className={`trace-node tool ${group.running ? "running" : "done"}`}
        aria-hidden="true"
      >
        {group.running ? null : <IconCheck size={9} stroke={2.6} />}
      </span>
      <div className="trace-tool-col">
        <button
          type="button"
          className="trace-tool-line clickable trace-explore-trigger"
          onClick={() => setExpanded((v) => !v)}
          aria-expanded={expanded}
        >
          <IconSearch size={13} stroke={1.85} className="trace-tool-ico" />
          <span className="trace-explore-summary">{summary}</span>
          {liveSnippet && !expanded && (
            <span className="trace-tool-detail">{liveSnippet}</span>
          )}
          <IconChevronRight
            size={12}
            stroke={2}
            className={`trace-tool-chevron ${expanded ? "open" : ""}`}
          />
        </button>

        {expanded && (
          <div className="trace-explore-list">
            {group.items.map((child) => (
              <TraceToolRow
                key={child.id}
                item={child}
                compact
                onCopyText={onCopyText}
                flash={flash}
              />
            ))}
          </div>
        )}
      </div>
    </div>
  );
}

export function sameTraceBlock(a: TraceBlockData, b: TraceBlockData): boolean {
  if (a.id !== b.id || a.timestamp !== b.timestamp || a.steps.length !== b.steps.length) {
    return false;
  }
  for (let i = 0; i < a.steps.length; i++) {
    const sa = a.steps[i];
    const sb = b.steps[i];
    if (sa.kind !== sb.kind || sa.id !== sb.id) return false;
    if (sa.kind === "thinking" && sb.kind === "thinking") {
      if (sa.text !== sb.text) return false;
    } else if (sa.kind === "tool" && sb.kind === "tool") {
      if (
        sa.toolName !== sb.toolName ||
        sa.toolAction !== sb.toolAction ||
        sa.detail !== sb.detail ||
        sa.command !== sb.command ||
        sa.output !== sb.output ||
        sa.exitCode !== sb.exitCode ||
        sa.durationMs !== sb.durationMs ||
        sa.done !== sb.done ||
        sa.isError !== sb.isError
      ) {
        return false;
      }
    }
  }
  return true;
}

export const TraceBlock = React.memo(function TraceBlock({
  block,
  isLiveTail = false,
  onOpenLink,
  onCopyText,
  flash,
}: TraceBlockProps) {
  const [userExpanded, setUserExpanded] = useState<boolean | null>(null);

  const stats = useMemo(() => {
    let thoughtCount = 0;
    let thoughtChars = 0;
    let firstThought = "";
    let lastThought = "";
    for (const s of block.steps) {
      if (s.kind === "thinking") {
        thoughtCount++;
        thoughtChars += s.text.length;
        if (!firstThought) firstThought = s.text;
        lastThought = s.text;
      }
    }
    const tools = summarizeToolCounts(block.steps);
    const displayItems = groupDisplayItems(block.steps);
    return { thoughtCount, thoughtChars, firstThought, lastThought, tools, displayItems };
  }, [block.steps]);

  const isRunning = isLiveTail || stats.tools.running > 0;
  const hasError = stats.tools.errors > 0;
  const isExpanded = userExpanded ?? isRunning;
  const isSingleThought = stats.thoughtCount === 1 && stats.tools.total === 0;
  const lastStep = block.steps[block.steps.length - 1];

  // Build crisp, Codex-style semantic single-line header summary.
  let primaryLabel = "";
  let previewSnippet = "";
  if (isRunning) {
    if (lastStep?.kind === "tool" && !lastStep.done) {
      const act = resolveToolAction(lastStep.toolAction, lastStep.toolName);
      primaryLabel = actionLabel(act, lastStep.toolName, true);
      previewSnippet = stripLegacyShellWrapper(lastStep.detail) || "";
    } else if (stats.lastThought) {
      primaryLabel = "正在思考";
      previewSnippet = extractThoughtHeadline(stats.lastThought, 52);
    } else {
      primaryLabel = "正在思考与执行…";
    }
  } else if (isSingleThought) {
    primaryLabel = "思考过程";
    previewSnippet = extractThoughtHeadline(stats.firstThought, 52);
  } else if (stats.thoughtCount > 0 && stats.tools.total > 0) {
    primaryLabel = `已思考 ${stats.thoughtCount} 步 · ${stats.tools.total} 次操作`;
  } else if (stats.thoughtCount > 1) {
    primaryLabel = `已思考 ${stats.thoughtCount} 步`;
    previewSnippet = extractThoughtHeadline(stats.lastThought, 48);
  } else {
    primaryLabel = `已完成 ${stats.tools.total} 次操作`;
  }

  return (
    <div className={`trace-block ${isExpanded ? "is-open" : ""} ${isRunning ? "is-running" : ""}`}>
      <button
        type="button"
        className="trace-trigger"
        onClick={() => setUserExpanded((prev) => !(prev ?? isRunning))}
        aria-expanded={isExpanded}
      >
        <span className={`trace-trigger-ico ${isRunning ? "running" : hasError ? "error" : ""}`}>
          {isRunning ? (
            <span className="dot running" />
          ) : hasError ? (
            <IconAlertCircle size={14} stroke={1.9} />
          ) : (
            <IconSparkles size={14} stroke={1.8} />
          )}
        </span>

        <span className="trace-trigger-label">{primaryLabel}</span>

        {!isRunning && stats.tools.badges.length > 0 && (
          <span className="trace-trigger-badges">
            {stats.tools.badges.map((badge) => (
              <span key={badge} className="trace-mini-badge mono-metric">
                {badge}
              </span>
            ))}
          </span>
        )}

        {previewSnippet && (
          <span className="trace-trigger-preview">{previewSnippet}</span>
        )}

        {!isRunning && stats.thoughtChars > 0 && stats.tools.total === 0 && (
          <span className="trace-trigger-count mono-metric">{formatCharCount(stats.thoughtChars)}</span>
        )}

        <IconChevronRight size={14} stroke={1.9} className="trace-chevron" />
      </button>

      {isExpanded && (
        <div className={`trace-body ${isSingleThought ? "single-thought" : ""}`}>
          {isSingleThought ? (
            <div className="trace-single-content">
              <MarkdownView
                text={stats.firstThought}
                onOpenLink={onOpenLink}
                onCopyText={onCopyText}
              />
            </div>
          ) : (
            <div className="trace-rail">
              {stats.displayItems.map((item, idx) => {
                const isTailItem = idx === stats.displayItems.length - 1;
                if (item.kind === "thinking") {
                  return (
                    <TraceThoughtStep
                      key={item.step.id}
                      step={item.step}
                      defaultOpen={isRunning && isTailItem}
                      onOpenLink={onOpenLink}
                      onCopyText={onCopyText}
                    />
                  );
                }
                if (item.kind === "explore_group") {
                  return (
                    <TraceExploreGroup
                      key={item.id}
                      group={item}
                      onCopyText={onCopyText}
                      flash={flash}
                    />
                  );
                }
                return (
                  <TraceToolRow
                    key={item.id}
                    item={item}
                    onCopyText={onCopyText}
                    flash={flash}
                  />
                );
              })}
            </div>
          )}
        </div>
      )}
    </div>
  );
}, (prev, next) =>
  prev.isLiveTail === next.isLiveTail &&
  prev.onOpenLink === next.onOpenLink &&
  prev.onCopyText === next.onCopyText &&
  prev.flash === next.flash &&
  sameTraceBlock(prev.block, next.block)
);
