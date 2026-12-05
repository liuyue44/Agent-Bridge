import React, { useMemo, useState } from "react";
import {
  IconAlertCircle,
  IconCheck,
  IconChevronRight,
  IconCopy,
  IconFileCode,
  IconSearch,
  IconSparkles,
  IconTerminal2,
  IconTool,
  IconX,
} from "@tabler/icons-react";
import { MarkdownView } from "./MarkdownView";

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
      detail?: string;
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

type DisplayItem =
  | {
      kind: "thinking";
      step: Extract<TraceStep, { kind: "thinking" }>;
    }
  | {
      kind: "tool";
      id: string;
      toolName: string;
      detail?: string;
      count: number;
      done: boolean;
      isError?: boolean;
      timestamp?: string;
    };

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
    counts.set(step.toolName, (counts.get(step.toolName) || 0) + 1);
  }
  const badges = [...counts.entries()]
    .slice(0, 3)
    .map(([name, c]) => (c > 1 ? `${name} ×${c}` : name));
  return { total, running, errors, badges };
}

function groupDisplayItems(steps: TraceStep[]): DisplayItem[] {
  const out: DisplayItem[] = [];
  for (const step of steps) {
    if (step.kind === "thinking") {
      out.push({ kind: "thinking", step });
      continue;
    }
    const prev = out[out.length - 1];
    // Only collapse adjacent identical tools when neither carries a distinct command/path detail.
    if (
      prev &&
      prev.kind === "tool" &&
      !prev.detail &&
      !step.detail &&
      prev.toolName === step.toolName &&
      prev.done === step.done &&
      Boolean(prev.isError) === Boolean(step.isError)
    ) {
      prev.count += 1;
      continue;
    }
    out.push({
      kind: "tool",
      id: step.id,
      toolName: step.toolName,
      detail: step.detail,
      count: 1,
      done: step.done,
      isError: step.isError,
      timestamp: step.timestamp,
    });
  }
  return out;
}

function renderToolIcon(name: string) {
  const lower = name.toLowerCase();
  if (
    lower.includes("bash") ||
    lower.includes("shell") ||
    lower.includes("exec") ||
    lower.includes("command") ||
    lower.includes("terminal")
  ) {
    return <IconTerminal2 size={13} stroke={1.8} className="trace-tool-ico" />;
  }
  if (
    lower.includes("search") ||
    lower.includes("grep") ||
    lower.includes("find") ||
    lower.includes("glob") ||
    lower.includes("web")
  ) {
    return <IconSearch size={13} stroke={1.8} className="trace-tool-ico" />;
  }
  if (
    lower.includes("read") ||
    lower.includes("write") ||
    lower.includes("edit") ||
    lower.includes("patch") ||
    lower.includes("file") ||
    lower.includes("view")
  ) {
    return <IconFileCode size={13} stroke={1.8} className="trace-tool-ico" />;
  }
  return <IconTool size={13} stroke={1.8} className="trace-tool-ico" />;
}

function formatCharCount(n: number): string {
  if (n >= 1000) return `${(n / 1000).toFixed(1)}k 字`;
  return `${n} 字`;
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
  const isShort = step.text.length <= 200 && step.text.split("\n").length <= 4;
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
  onCopyText,
  flash,
}: {
  item: Extract<DisplayItem, { kind: "tool" }>;
  onCopyText: (text: string) => Promise<boolean>;
  flash: (message: string) => void;
}) {
  const [expanded, setExpanded] = useState(false);
  const canExpand = Boolean(item.detail && item.detail.length > 68);

  return (
    <div className={`trace-step trace-step-tool ${!item.done ? "is-running" : item.isError ? "is-error" : ""}`}>
      <span className={`trace-node tool ${!item.done ? "running" : item.isError ? "error" : "done"}`} aria-hidden="true">
        {!item.done ? null : item.isError ? (
          <IconX size={9} stroke={2.6} />
        ) : (
          <IconCheck size={9} stroke={2.6} />
        )}
      </span>
      <div className="trace-tool-col">
        <div
          className={`trace-tool-line ${canExpand ? "clickable" : ""}`}
          onClick={canExpand ? () => setExpanded((v) => !v) : undefined}
          title={item.detail || item.toolName}
        >
          {renderToolIcon(item.toolName)}
          <span className="trace-tool-name">{item.toolName}</span>
          {item.count > 1 && <span className="trace-tool-count mono-metric">×{item.count}</span>}
          {item.detail && <span className="trace-tool-detail">{item.detail}</span>}
          {!item.done && <span className="trace-tool-state running">运行中</span>}
          {item.done && item.isError && <span className="trace-tool-state error">失败</span>}
          {canExpand && (
            <IconChevronRight
              size={12}
              stroke={2}
              className={`trace-tool-chevron ${expanded ? "open" : ""}`}
            />
          )}
        </div>
        {expanded && item.detail && (
          <div className="trace-tool-full">
            <code>{item.detail}</code>
            <button
              type="button"
              className="mini-action"
              onClick={async () => {
                const ok = await onCopyText(item.detail || "");
                flash(ok ? "已复制命令参数" : "复制失败");
              }}
            >
              <IconCopy size={12} stroke={1.75} />
              <span>复制</span>
            </button>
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
        sa.detail !== sb.detail ||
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

  // Build crisp, plugin-style single-line header summary.
  let primaryLabel = "";
  let previewSnippet = "";
  if (isRunning) {
    if (lastStep?.kind === "tool" && !lastStep.done) {
      primaryLabel = `正在执行 ${lastStep.toolName}`;
      previewSnippet = lastStep.detail || "";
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
    primaryLabel = `已思考 ${stats.thoughtCount} 步 · ${stats.tools.total} 次工具`;
  } else if (stats.thoughtCount > 1) {
    primaryLabel = `已思考 ${stats.thoughtCount} 步`;
    previewSnippet = extractThoughtHeadline(stats.lastThought, 48);
  } else {
    primaryLabel = `已完成 ${stats.tools.total} 次工具调用`;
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
