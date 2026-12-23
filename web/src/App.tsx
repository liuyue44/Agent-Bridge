import React, { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import {
  App,
  applyDocumentTheme,
  applyHostStyleVariables,
} from "@modelcontextprotocol/ext-apps";
import {
  IconAdjustmentsHorizontal,
  IconCheck,
  IconCopy,
  IconCpu,
  IconGitBranch,
  IconLayoutGrid,
  IconLayoutSidebar,
  IconMessage,
  IconPhoto,
  IconPlayerStop,
  IconPlus,
  IconRefresh,
  IconSend,
  IconTrash,
  IconX,
} from "@tabler/icons-react";
import { Composer } from "./components/Composer";
import { MarkdownView } from "./components/MarkdownView";
import {
  TraceBlock,
  sameTraceBlock,
  type TraceBlockData,
  type TraceStep,
} from "./components/TraceBlock";
import { TaskNotice, WorkersOverview } from "./components/WorkersOverview";
import type {
  AgentHealth,
  AgentKind,
  BridgeEvent,
  ExtStatus,
  HistoryMessage,
  ModelInfo,
  ResourcePolicy,
  SessionInfo,
  SnapshotPayload,
  TaskRecord,
  UpdateStatus,
} from "./types";

type StreamBlock =
  | {
      id: string;
      kind: "user" | "assistant" | "error";
      title?: string;
      text: string;
      images?: string[];
      taskId?: string;
      timestamp: string;
    }
  | TraceBlockData;

// Keep the block key stable when later deltas advance the sequence.
type StreamEvent = BridgeEvent & { firstSeq?: number };

const IS_MAC =
  typeof navigator !== "undefined" &&
  /Mac|iPhone|iPad|iPod/i.test(navigator.platform || navigator.userAgent);
const IS_WINDOWS =
  typeof navigator !== "undefined" &&
  /Win/i.test(navigator.platform || navigator.userAgent);

const MANUAL_DISPATCH_RULE =
  "除非我明确点名要求使用 Codex、OMP 或 Pi，否则所有编码、排查与修改任务都由你直接完成，不要主动调用 `agent_dispatch`。";

const DEFAULT_EFFORTS: Record<AgentKind, string[]> = {
  codex: ["low", "medium", "high", "xhigh", "max", "ultra", "persistent"],
  omp: ["off", "minimal", "low", "medium", "high", "xhigh", "max", "auto"],
  pi: ["off", "minimal", "low", "medium", "high", "xhigh", "max"],
};

function cleanTitle(s: string): string {
  return s.replace(/[\uE000-\uF8FF]|\uDB80[\uDC00-\uDFFF]|[\uDB81-\uDBFF][\uDC00-\uDFFF]/g, "").trim();
}

function shortLabel(s: SessionInfo): string {
  if (s.alias) return cleanTitle(s.alias);
  if (s.title) return cleanTitle(s.title);
  return s.sessionId.slice(0, 12);
}

function lastPathSegment(p?: string): string {
  if (!p) return "";
  const cleaned = p.replace(/[\\/]+$/, "");
  const parts = cleaned.split(/[\\/]/);
  return parts[parts.length - 1] || cleaned;
}

function pushTraceStep(
  blocks: StreamBlock[],
  step: TraceStep,
  timestamp: string,
  taskId?: string,
  mergeThinking = false
) {
  const prev = blocks[blocks.length - 1];
  if (prev && prev.kind === "trace" && prev.taskId === taskId) {
    if (mergeThinking && step.kind === "thinking") {
      const tail = prev.steps[prev.steps.length - 1];
      if (tail && tail.kind === "thinking") {
        tail.text += step.text;
        return;
      }
    }
    prev.steps.push(step);
    return;
  }
  blocks.push({
    id: `tr-${step.id}`,
    kind: "trace",
    steps: [step],
    taskId,
    timestamp,
  });
}

function remapEventsByTaskMap(
  prev: Record<string, StreamEvent[]>,
  taskKeyMap: Record<string, string>
): Record<string, StreamEvent[]> {
  let next: Record<string, StreamEvent[]> | null = null;
  for (const [bucketKey, list] of Object.entries(prev)) {
    if (!list || list.length === 0) continue;
    let movedAny = false;
    const stay: StreamEvent[] = [];
    for (const ev of list) {
      const targetKey = ev.taskId ? taskKeyMap[ev.taskId] : "";
      if (targetKey && targetKey !== bucketKey) {
        movedAny = true;
        next ??= { ...prev };
        const dst = next[targetKey] === prev[targetKey] ? [...(next[targetKey] || [])] : next[targetKey] || [];
        const seen = new Set(dst.map((e) => e.seq));
        if (!seen.has(ev.seq)) {
          dst.push({ ...ev, sessionKey: targetKey });
          dst.sort((a, b) => a.seq - b.seq);
          if (dst.length > 400) dst.splice(0, dst.length - 400);
        }
        next[targetKey] = dst;
      } else {
        stay.push(ev);
      }
    }
    if (movedAny && next) {
      if (stay.length === 0 && bucketKey.includes(":pending-")) {
        delete next[bucketKey];
      } else {
        next[bucketKey] = stay;
      }
    }
  }
  return next ?? prev;
}

function appendEvents(
  prev: Record<string, StreamEvent[]>,
  events: BridgeEvent[],
  taskKeyMap: Record<string, string>
) {
  let learned = false;
  for (const ev of events) {
    const rawKey = ev.sessionKey || `${ev.agent}:${ev.sessionId}`;
    if (ev.taskId && rawKey && !rawKey.includes(":pending-") && taskKeyMap[ev.taskId] !== rawKey) {
      taskKeyMap[ev.taskId] = rawKey;
      learned = true;
    }
  }
  const base = learned ? remapEventsByTaskMap(prev, taskKeyMap) : prev;
  const next = { ...base };
  for (const ev of events) {
    const mappedKey = ev.taskId ? taskKeyMap[ev.taskId] : "";
    const key = mappedKey || ev.sessionKey || `${ev.agent}:${ev.sessionId}`;
    const existing = next[key];
    const tail = existing?.at(-1);
    if (tail && ev.seq <= tail.seq) continue;
    const bucket = existing === base[key] ? [...(existing || [])] : existing;
    const canMergeStream =
      ((ev.kind === "delta" || ev.kind === "thinking") && tail?.kind === ev.kind && tail.taskId === ev.taskId) ||
      (ev.kind === "tool_output" &&
        tail?.kind === "tool_output" &&
        tail.taskId === ev.taskId &&
        tail.toolCallId === ev.toolCallId);
    if (canMergeStream && tail) {
      let mergedText = (tail.text || "") + (ev.text || "");
      if (ev.kind === "tool_output" && mergedText.length > 16384) {
        mergedText = mergedText.slice(0, 16384) + "\n… [truncated]";
      }
      bucket[bucket.length - 1] = {
        ...tail,
        seq: ev.seq,
        firstSeq: tail.firstSeq ?? tail.seq,
        text: mergedText,
      };
    } else {
      bucket.push(mappedKey ? { ...ev, sessionKey: mappedKey } : ev);
      if (bucket.length > 400) bucket.splice(0, bucket.length - 400);
    }
    next[key] = bucket;
  }
  return next;
}

function foldEventsToBlocks(
  history: HistoryMessage[],
  events: StreamEvent[],
  tasks: TaskRecord[]
): StreamBlock[] {
  const blocks: StreamBlock[] = [];

  for (let i = 0; i < history.length; i++) {
    const h = history[i];
    if (h.role === "thinking") {
      const trimmed = (h.text || "").trim();
      if (!trimmed) continue;
      pushTraceStep(
        blocks,
        {
          id: `hist-th-${i}`,
          kind: "thinking",
          text: trimmed,
          timestamp: h.timestamp || "",
        },
        h.timestamp || ""
      );
    } else if (h.role === "tool") {
      pushTraceStep(
        blocks,
        {
          id: `hist-t-${i}`,
          kind: "tool",
          toolName: h.toolName || "tool",
          toolAction: h.toolAction || undefined,
          detail: h.text || undefined,
          command: h.command || undefined,
          output: h.output || undefined,
          done: true,
          isError: h.isError || undefined,
          timestamp: h.timestamp || "",
        },
        h.timestamp || ""
      );
    } else {
      blocks.push({
        id: `hist-${i}`,
        kind: h.role === "user" ? "user" : "assistant",
        title: h.role === "user" ? "历史指令" : undefined,
        text: h.text,
        timestamp: h.timestamp || "",
      });
    }
  }

  for (const ev of events) {
    if (ev.kind === "task_started") {
      blocks.push({
        id: `u-${ev.seq}`,
        kind: "user",
        title: ev.taskId || "dispatch",
        text: ev.text || "",
        taskId: ev.taskId,
        timestamp: ev.timestamp,
      });
    } else if (ev.kind === "thinking") {
      if (!ev.text) continue;
      const prev = blocks[blocks.length - 1];
      const canMerge =
        prev &&
        prev.kind === "trace" &&
        prev.taskId === ev.taskId &&
        prev.steps[prev.steps.length - 1]?.kind === "thinking";
      const text = canMerge ? ev.text : ev.text.trimStart();
      if (!text) continue;
      pushTraceStep(
        blocks,
        {
          id: `th-${ev.firstSeq ?? ev.seq}`,
          kind: "thinking",
          text,
          timestamp: ev.timestamp,
        },
        ev.timestamp,
        ev.taskId,
        true
      );
    } else if (ev.kind === "delta") {
      const prev = blocks[blocks.length - 1];
      if (prev && prev.kind === "assistant" && prev.taskId === ev.taskId) {
        prev.text += ev.text || "";
      } else {
        blocks.push({
          id: `a-${ev.firstSeq ?? ev.seq}`,
          kind: "assistant",
          text: ev.text || "",
          taskId: ev.taskId,
          timestamp: ev.timestamp,
        });
      }
    } else if (ev.kind === "tool_start") {
      pushTraceStep(
        blocks,
        {
          id: ev.toolCallId || `s-${ev.seq}`,
          kind: "tool",
          toolName: ev.toolName || "tool",
          toolAction: ev.toolAction || undefined,
          detail: ev.text || undefined,
          command: ev.command || undefined,
          output: ev.output || undefined,
          done: false,
          timestamp: ev.timestamp,
        },
        ev.timestamp,
        ev.taskId
      );
    } else if (ev.kind === "tool_output") {
      if (!ev.text) continue;
      for (let bi = blocks.length - 1; bi >= 0; bi--) {
        const blk = blocks[bi];
        if (blk.kind !== "trace") continue;
        let matched = false;
        for (let si = blk.steps.length - 1; si >= 0; si--) {
          const st = blk.steps[si];
          if (st.kind === "tool" && (!ev.toolCallId || st.id === ev.toolCallId)) {
            const nextOut = (st.output || "") + ev.text;
            st.output = nextOut.length > 16384 ? nextOut.slice(0, 16384) + "\n… [truncated]" : nextOut;
            matched = true;
            break;
          }
        }
        if (matched) break;
      }
    } else if (ev.kind === "tool_end") {
      let updated = false;
      for (let bi = blocks.length - 1; bi >= 0 && !updated; bi--) {
        const blk = blocks[bi];
        if (blk.kind !== "trace") continue;
        for (let si = blk.steps.length - 1; si >= 0; si--) {
          const st = blk.steps[si];
          if (st.kind === "tool" && !st.done && (!ev.toolCallId || st.id === ev.toolCallId)) {
            st.done = true;
            st.isError = ev.isError;
            if (ev.toolAction) {
              st.toolAction = ev.toolAction;
              if (ev.toolName) st.toolName = ev.toolName;
            }
            if (ev.text) st.detail = ev.text;
            if (ev.command) st.command = ev.command;
            if (ev.output) st.output = ev.output;
            if (typeof ev.exitCode === "number") st.exitCode = ev.exitCode;
            if (typeof ev.durationMs === "number" && ev.durationMs > 0) st.durationMs = ev.durationMs;
            updated = true;
            break;
          }
        }
      }
      if (!updated) {
        pushTraceStep(
          blocks,
          {
            id: ev.toolCallId || `e-${ev.seq}`,
            kind: "tool",
            toolName: ev.toolName || "tool",
            toolAction: ev.toolAction || undefined,
            detail: ev.text || undefined,
            command: ev.command || undefined,
            output: ev.output || undefined,
            exitCode: ev.exitCode,
            durationMs: ev.durationMs,
            done: true,
            isError: ev.isError,
            timestamp: ev.timestamp,
          },
          ev.timestamp,
          ev.taskId
        );
      }
    } else if (
      (ev.kind === "message" && ev.role === "assistant" && ev.text) ||
      (ev.kind === "task_done" && (ev.text || ev.images?.length))
    ) {
      const prev = blocks[blocks.length - 1];
      if (prev && prev.kind === "assistant" && prev.taskId === ev.taskId) {
        if (ev.text && !(ev.text.length < prev.text.length && ev.text.endsWith("… [truncated]"))) {
          prev.text = ev.text;
        }
        if (ev.images && ev.images.length > 0) prev.images = ev.images;
      } else {
        blocks.push({
          id: `${ev.kind === "message" ? "m" : "done"}-${ev.seq}`,
          kind: "assistant",
          text: ev.text || "",
          images: ev.images,
          taskId: ev.taskId,
          timestamp: ev.timestamp,
        });
      }
    } else if (ev.kind === "task_error") {
      blocks.push({
        id: `err-${ev.seq}`,
        kind: "error",
        text: ev.text || "Task failed",
        taskId: ev.taskId,
        timestamp: ev.timestamp,
      });
    }
  }

  if (blocks.length === 0 && tasks.length > 0) {
    for (const t of [...tasks].reverse()) {
      blocks.push({
        id: `tu-${t.id}`,
        kind: "user",
        title: t.id,
        text: t.prompt,
        taskId: t.id,
        timestamp: t.createdAt,
      });
      if (t.result || (t.generatedImages && t.generatedImages.length > 0)) {
        blocks.push({
          id: `ta-${t.id}`,
          kind: "assistant",
          text: t.result || "",
          images: t.generatedImages,
          taskId: t.id,
          timestamp: t.finishedAt || t.updatedAt,
        });
      }
      if (t.error) {
        blocks.push({
          id: `te-${t.id}`,
          kind: "error",
          text: t.error,
          taskId: t.id,
          timestamp: t.finishedAt || t.updatedAt,
        });
      }
    }
  }
  return blocks;
}

interface TimelineActions {
  onOpenLink: (url: string) => void;
  copyText: (text: string) => Promise<boolean>;
  flash: (message: string) => void;
  onSendBack?: (text: string) => void;
}

function sameBlock(a: StreamBlock, b: StreamBlock): boolean {
  if (a.kind === "trace" && b.kind === "trace") {
    return sameTraceBlock(a, b);
  }
  return a.kind !== "trace" && b.kind !== "trace" && a.kind === b.kind &&
    a.title === b.title && a.text === b.text && a.timestamp === b.timestamp && a.images === b.images;
}

const MessageBlock = React.memo(function MessageBlock({
  block: b, agent, isLiveTail, onOpenLink, copyText, flash, onSendBack,
}: TimelineActions & { block: StreamBlock; agent: AgentKind; isLiveTail?: boolean }) {
  if (b.kind === "trace") {
    return (
      <TraceBlock
        block={b}
        isLiveTail={isLiveTail}
        onOpenLink={onOpenLink}
        onCopyText={copyText}
        flash={flash}
      />
    );
  }
  if (b.kind === "user") {
    return (
      <div className="msg-block msg-user">
        <div className="msg-head">
          <span className="msg-head-left">指令 · {b.title || "用户"}</span>
          <span className="mono-metric">
            {b.timestamp ? new Date(b.timestamp).toLocaleTimeString() : ""}
          </span>
        </div>
        <MarkdownView text={b.text} onOpenLink={onOpenLink} onCopyText={copyText} />
      </div>
    );
  }
  if (b.kind === "error") {
    return (
      <div className="msg-block msg-error">
        <div className="msg-head">
          <span className="msg-head-left" style={{ color: "var(--err)" }}>
            执行异常
          </span>
          <span className="mono-metric">
            {b.timestamp ? new Date(b.timestamp).toLocaleTimeString() : ""}
          </span>
        </div>
        <div className="thinking-body" style={{ marginTop: 2, color: "var(--fg-1)" }}>
          {b.text}
        </div>
      </div>
    );
  }
  return (
    <div className="msg-block msg-assistant">
      <div className="msg-head">
        <span className="msg-head-left">
          <span className={`agent-tag ${agent}`}>{agent}</span>
          <span>回复</span>
        </span>
        <div className="msg-head-right">
          <span className="mono-metric">
            {b.timestamp ? new Date(b.timestamp).toLocaleTimeString() : ""}
          </span>
          <button
            type="button"
            className="mini-action"
            onClick={async () => {
              const ok = await copyText(b.text);
              flash(ok ? "已复制该回复" : "复制失败");
            }}
          >
            <IconCopy size={13} stroke={1.75} />
            <span>复制</span>
          </button>
          {onSendBack && (
            <button
              type="button"
              className="mini-action"
              onClick={() => onSendBack(b.text)}
            >
              <IconSend size={13} stroke={1.75} />
              <span>回传</span>
            </button>
          )}
        </div>
      </div>
      <MarkdownView text={b.text} onOpenLink={onOpenLink} onCopyText={copyText} />
      {b.images && b.images.length > 0 && (
        <div className="gen-images-list">
          {b.images.map((imgPath) => (
            <button
              key={imgPath}
              type="button"
              className="gen-image-chip"
              title={`点击复制路径: ${imgPath}`}
              onClick={async () => {
                const ok = await copyText(imgPath);
                flash(ok ? "已复制图片路径" : "复制失败");
              }}
            >
              <IconPhoto size={14} stroke={1.75} />
              <span className="gen-image-name">{lastPathSegment(imgPath)}</span>
              <span className="gen-image-path">{imgPath}</span>
              <IconCopy size={12} stroke={1.75} />
            </button>
          ))}
        </div>
      )}
    </div>
  );
}, (prev, next) =>
  prev.agent === next.agent && prev.isLiveTail === next.isLiveTail &&
  prev.onOpenLink === next.onOpenLink && prev.copyText === next.copyText &&
  prev.flash === next.flash && prev.onSendBack === next.onSendBack &&
  sameBlock(prev.block, next.block)
);

const TIMELINE_PAGE_SIZE = 60;

function ChatTimeline({
  session, blocks, loading, ...actions
}: TimelineActions & { session: SessionInfo; blocks: StreamBlock[]; loading: boolean }) {
  const [visibleCount, setVisibleCount] = useState(TIMELINE_PAGE_SIZE);
  const timelineRef = useRef<HTMLDivElement>(null);
  const stickBottomRef = useRef(true);
  const remaining = Math.max(0, blocks.length - visibleCount);
  const visibleBlocks = blocks.slice(remaining);
  const tailBlock = visibleBlocks[visibleBlocks.length - 1];
  const tailStep =
    tailBlock?.kind === "trace" ? tailBlock.steps[tailBlock.steps.length - 1] : undefined;
  const tailSignal =
    tailBlock?.kind === "trace"
      ? `${tailBlock.steps.length}:${
          tailStep?.kind === "thinking"
            ? tailStep.text.length
            : `${tailStep?.done ? "1" : "0"}:${tailStep?.output?.length ?? 0}`
        }`
      : tailBlock?.text?.length ?? 0;

  useEffect(() => {
    const el = timelineRef.current;
    if (el && stickBottomRef.current) el.scrollTop = el.scrollHeight;
  }, [blocks.length, tailSignal, session.status, session.lastActivity]);

  const isRunning = session.status === "running" || session.status === "queued";
  const hasLiveTrace = isRunning && tailBlock?.kind === "trace";

  return (
    <div
      className="timeline"
      ref={timelineRef}
      onScroll={(e) => {
        const el = e.currentTarget;
        stickBottomRef.current = el.scrollHeight - el.scrollTop - el.clientHeight < 48;
      }}
    >
      {blocks.length === 0 && !isRunning ? (
        loading ? (
          <div className="empty-state">正在加载历史聊天记录…</div>
        ) : (
          <div className="empty-state">
            <div>
              已选中 {session.agent.toUpperCase()} 会话（{session.mode} 模式），暂无历史对话文本。
            </div>
            <div>在下方输入消息即可在该会话上继续对话。</div>
          </div>
        )
      ) : (
        <>
          {remaining > 0 && (
            <button
              type="button"
              className="btn ghost"
              style={{ alignSelf: "center", flexShrink: 0 }}
              onClick={() => setVisibleCount((count) => count + TIMELINE_PAGE_SIZE)}
            >
              加载更早消息（剩余 {remaining} 条）
            </button>
          )}
          {visibleBlocks.map((block, idx) => (
            <MessageBlock
              key={block.id}
              block={block}
              agent={session.agent}
              isLiveTail={isRunning && idx === visibleBlocks.length - 1}
              {...actions}
            />
          ))}
          {isRunning && (!hasLiveTrace || session.liveStatus) && (
            <div className="live-activity-bar">
              <span className="dot running" />
              <span>{session.liveStatus || session.lastActivity || "正在思考并执行中…"}</span>
            </div>
          )}
        </>
      )}
    </div>
  );
}

export function AppView() {
  const appRef = useRef<App | null>(null);
  const [connected, setConnected] = useState(false);
  const [canMessageHost, setCanMessageHost] = useState(false);
  const [canOpenLinks, setCanOpenLinks] = useState(false);

  const [sessions, setSessions] = useState<SessionInfo[]>([]);
  const [tasks, setTasks] = useState<TaskRecord[]>([]);
  const [policy, setPolicy] = useState<ResourcePolicy>({
    softWarnMb: 1536,
    hardLimitMb: 0,
    idleTimeoutSec: 0,
    waitTimeoutSec: 1800,
    waitMaxResultChars: 12000,
    reuseWindowSec: 1800,
    renderMaxKb: 64,
  });
  const [modelsByAgent, setModelsByAgent] = useState<Partial<Record<AgentKind, ModelInfo[]>>>({});
  const [health, setHealth] = useState<AgentHealth[]>([]);
  const [extensions, setExtensions] = useState<ExtStatus[]>([]);
  const [updateInfo, setUpdateInfo] = useState<UpdateStatus | null>(null);
  const [exePath, setExePath] = useState("");
  const [updatingPlugin, setUpdatingPlugin] = useState(false);
  const [eventsBySession, setEventsBySession] = useState<Record<string, StreamEvent[]>>({});
  const [historyBySession, setHistoryBySession] = useState<Record<string, HistoryMessage[]>>({});
  const [loadingHistoryKey, setLoadingHistoryKey] = useState<string>("");

  const [viewMode, setViewMode] = useState<"chat" | "workers">("chat");
  const [filterAgent, setFilterAgent] = useState<"all" | AgentKind>("all");
  const [showCodexExec, setShowCodexExec] = useState(false);
  const [selectedKey, setSelectedKey] = useState<string>("");
  const [transientSession, setTransientSession] = useState<SessionInfo | null>(null);
  const [drawerOpen, setDrawerOpen] = useState(false);
  const [sheet, setSheet] = useState<"none" | "new" | "settings" | "onboarding">("none");
  const [copiedId, setCopiedId] = useState("");
  const [confirmDeleteActive, setConfirmDeleteActive] = useState(false);

  const [draft, setDraft] = useState("");
  const [deliverMode, setDeliverMode] = useState<"" | "steer" | "followUp">("");
  const [sandbox, setSandbox] = useState<"read-only" | "workspace-write">("read-only");
  const [selectedModel, setSelectedModel] = useState("");
  const [selectedEffort, setSelectedEffort] = useState("");
  const [modelSearch, setModelSearch] = useState("");
  const [busyAction, setBusyAction] = useState(false);
  const [toast, setToast] = useState("");

  // New session form state
  const [newAgent, setNewAgent] = useState<AgentKind>("codex");
  const [newAlias, setNewAlias] = useState("");
  const [newCwd, setNewCwd] = useState("");
  const [newThreadId, setNewThreadId] = useState("");
  const [newAttachHot, setNewAttachHot] = useState(false);
  const [newModel, setNewModel] = useState("");
  const [newEffort, setNewEffort] = useState("");
  const [newSandbox, setNewSandbox] = useState<"read-only" | "workspace-write">("read-only");
  const [newMemLimit, setNewMemLimit] = useState<number>(0);
  const [newPrompt, setNewPrompt] = useState("");

  const instanceIdRef = useRef<string>("");
  const cursorRef = useRef<number>(0);
  const stateVerRef = useRef<number>(0);
  const receivedSnapshotRef = useRef(false);
  const hasModelsRef = useRef(false);
  const onboardingPromptedRef = useRef(false);
  const selectedKeyRef = useRef<string>("");
  const pendingFocusRef = useRef<string>("");
  const taskKeyByTaskIdRef = useRef<Record<string, string>>({});
  const sessionsRef = useRef<SessionInfo[]>([]);
  const tasksRef = useRef<TaskRecord[]>([]);
  const transientSessionRef = useRef<SessionInfo | null>(null);

  useLayoutEffect(() => {
    selectedKeyRef.current = selectedKey;
  }, [selectedKey]);

  useLayoutEffect(() => {
    sessionsRef.current = sessions;
  }, [sessions]);

  useLayoutEffect(() => {
    tasksRef.current = tasks;
  }, [tasks]);

  useLayoutEffect(() => {
    transientSessionRef.current = transientSession;
  }, [transientSession]);

  const flash = useCallback((msg: string) => {
    setToast(msg);
    setTimeout(() => setToast((cur) => (cur === msg ? "" : cur)), 2400);
  }, []);

  const callTool = useCallback(async (name: string, args: Record<string, unknown> = {}) => {
    const app = appRef.current;
    if (!app) return null;
    const res = (await app.callServerTool({ name, arguments: args })) as any;
    if (res?.isError) {
      const msg = Array.isArray(res.content)
        ? res.content
            .map((c: any) => (typeof c?.text === "string" ? c.text : ""))
            .filter(Boolean)
            .join("\n")
        : "";
      throw new Error(msg || `${name} failed`);
    }
    return res?.structuredContent ?? null;
  }, []);

  const copyText = useCallback(
    async (text: string): Promise<boolean> => {
      try {
        const res = await callTool("app_control", { action: "copy", message: text });
        if (res?.ok) return true;
      } catch {
        // fall through to browser clipboard
      }
      try {
        if (navigator.clipboard?.writeText) {
          await navigator.clipboard.writeText(text);
          return true;
        }
      } catch {
        // fall through to execCommand
      }
      try {
        const ta = document.createElement("textarea");
        ta.value = text;
        ta.style.position = "fixed";
        ta.style.opacity = "0";
        document.body.appendChild(ta);
        ta.focus();
        ta.select();
        const ok = document.execCommand("copy");
        document.body.removeChild(ta);
        return ok;
      } catch {
        return false;
      }
    },
    [callTool]
  );

  const copySessionId = useCallback(
    async (sessionId: string) => {
      const ok = await copyText(sessionId);
      if (ok) {
        setCopiedId(sessionId);
        setTimeout(() => setCopiedId((c) => (c === sessionId ? "" : c)), 1400);
        flash(`已复制对话 ID: ${sessionId.slice(0, 12)}…`);
      } else {
        flash("复制失败，请手动选中复制");
      }
    },
    [copyText, flash]
  );

  const applySnapshot = useCallback((snap: SnapshotPayload | null | undefined) => {
    if (!snap) return;
    const nextInstance = typeof snap.instanceId === "string" ? snap.instanceId : "";
    const restarted = Boolean(nextInstance && instanceIdRef.current && nextInstance !== instanceIdRef.current);
    if (nextInstance) {
      instanceIdRef.current = nextInstance;
    }
    if (restarted) {
      stateVerRef.current = 0;
      cursorRef.current =
        typeof snap.cursor === "number" ? snap.cursor : typeof snap.seq === "number" ? snap.seq : 0;
      taskKeyByTaskIdRef.current = {};
      setEventsBySession({});
    }
    const version = snap.stateVersion;
    const nextTasks =
      (typeof version !== "number" || version >= stateVerRef.current) && Array.isArray(snap.tasks)
        ? snap.tasks
        : undefined;
    const knownTasks = nextTasks ?? tasksRef.current;
    let mapUpdated = false;
    for (const t of knownTasks) {
      if (t.id && t.sessionKey && !t.sessionKey.includes(":pending-") && taskKeyByTaskIdRef.current[t.id] !== t.sessionKey) {
        taskKeyByTaskIdRef.current[t.id] = t.sessionKey;
        mapUpdated = true;
      }
    }
    if (mapUpdated) {
      setEventsBySession((evPrev) => remapEventsByTaskMap(evPrev, taskKeyByTaskIdRef.current));
    }

    const resolvePendingKey = (rawKey: string): string => {
      const pendingMarker = ":pending-";
      const pendingIdx = rawKey.indexOf(pendingMarker);
      if (pendingIdx <= 0) return "";
      const agentPart = rawKey.slice(0, pendingIdx);
      const taskId = rawKey.slice(pendingIdx + pendingMarker.length);
      const migrated = knownTasks.find(
        (t) => t.id === taskId && t.agent === agentPart && t.sessionKey && t.sessionKey !== rawKey
      );
      return migrated?.sessionKey || taskKeyByTaskIdRef.current[taskId] || "";
    };

    const mergePendingEvents = (oldKey: string, newKey: string) => {
      if (!oldKey || !newKey || oldKey === newKey) return;
      setEventsBySession((evPrev) => {
        const remapped = remapEventsByTaskMap(evPrev, taskKeyByTaskIdRef.current);
        const oldEvs = remapped[oldKey];
        if (!oldEvs || oldEvs.length === 0) return remapped;
        const nextMap = { ...remapped };
        delete nextMap[oldKey];
        const existing = nextMap[newKey] || [];
        const seenSeq = new Set(existing.map((e) => e.seq));
        nextMap[newKey] = [
          ...oldEvs.filter((e) => !seenSeq.has(e.seq)),
          ...existing,
        ].sort((a, b) => a.seq - b.seq);
        return nextMap;
      });
    };

    let resolvedFocusKey = snap.focusSessionKey || "";
    if (resolvedFocusKey) {
      const migratedFocus = resolvePendingKey(resolvedFocusKey);
      if (migratedFocus) {
        mergePendingEvents(resolvedFocusKey, migratedFocus);
        pendingFocusRef.current = "";
        resolvedFocusKey = migratedFocus;
      } else if (resolvedFocusKey.includes(":pending-")) {
        pendingFocusRef.current = resolvedFocusKey;
      } else {
        pendingFocusRef.current = "";
      }
      selectedKeyRef.current = resolvedFocusKey;
      setSelectedKey(resolvedFocusKey);
      setViewMode("chat");
    }
    if (typeof version !== "number" || version >= stateVerRef.current) {
      if (typeof version === "number") stateVerRef.current = version;
      if (snap.policy) setPolicy(snap.policy);
      const nextSessions = snap.sessions;
      if (Array.isArray(nextSessions)) {
        sessionsRef.current = nextSessions;
        setSessions(nextSessions);

        if (pendingFocusRef.current) {
          const migratedPending = resolvePendingKey(pendingFocusRef.current);
          if (migratedPending) {
            mergePendingEvents(pendingFocusRef.current, migratedPending);
            pendingFocusRef.current = "";
            if (!resolvedFocusKey) resolvedFocusKey = migratedPending;
          }
        }

        if (resolvedFocusKey && !resolvedFocusKey.includes(":pending-")) {
          // Ensure any earlier events buffered under a pending key for tasks belonging to resolvedFocusKey are swept now.
          setEventsBySession((evPrev) => remapEventsByTaskMap(evPrev, taskKeyByTaskIdRef.current));
        }

        const curKey = resolvedFocusKey || selectedKeyRef.current;
        let nextKey = curKey;
        if (curKey && !nextSessions.some((s) => s.key === curKey)) {
          const migratedKey = resolvePendingKey(curKey);
          if (migratedKey) {
            nextKey = migratedKey;
            if (pendingFocusRef.current === curKey) pendingFocusRef.current = "";
            mergePendingEvents(curKey, migratedKey);
          } else if (transientSessionRef.current?.key === curKey || pendingFocusRef.current === curKey) {
            nextKey = curKey;
          } else {
            const first = nextSessions.find(
              (s) => !(s.agent === "codex" && s.mode === "history" && s.source === "exec")
            );
            nextKey = first?.key || nextSessions[0]?.key || "";
          }
        } else if (!curKey) {
          const first = nextSessions.find(
            (s) => !(s.agent === "codex" && s.mode === "history" && s.source === "exec")
          );
          nextKey = first?.key || nextSessions[0]?.key || "";
        }
        if (nextKey && !nextKey.includes(":pending-") && nextSessions.some((s) => s.key === nextKey)) {
          pendingFocusRef.current = "";
        }
        if (nextKey !== selectedKeyRef.current) {
          selectedKeyRef.current = nextKey;
          setSelectedKey(nextKey);
        }
      }
      if (nextTasks) {
        tasksRef.current = nextTasks;
        setTasks(nextTasks);
      }
    }
    if (snap.models) {
      hasModelsRef.current = true;
      setModelsByAgent(snap.models);
    }
    if (Array.isArray(snap.health)) setHealth(snap.health);
    if (Array.isArray(snap.extensions)) setExtensions(snap.extensions);
    if (snap.update) setUpdateInfo(snap.update);
    if (typeof snap.exePath === "string" && snap.exePath) setExePath(snap.exePath);
    if (snap.onboardingSeen === true) {
      onboardingPromptedRef.current = true;
    } else if (snap.onboardingSeen === false && !onboardingPromptedRef.current) {
      onboardingPromptedRef.current = true;
      setDrawerOpen(false);
      setSheet((cur) => (cur === "none" ? "onboarding" : cur));
    }
  }, []);

  useEffect(() => {
    const app = new App({ name: "Antigravity Agent Bridge", version: "0.3.14" }, {});
    appRef.current = app;
    receivedSnapshotRef.current = false;
    let alive = true;
    let polling = false;
    let pending: BridgeEvent[] = [];
    let timer: ReturnType<typeof setTimeout> | undefined;

    const flush = () => {
      clearTimeout(timer);
      timer = undefined;
      if (pending.length === 0) return;
      const batch = pending;
      pending = [];
      setEventsBySession((prev) => appendEvents(prev, batch, taskKeyByTaskIdRef.current));
    };
    const disconnect = () => {
      if (!alive) return;
      alive = false;
      flush();
      appRef.current = null;
      setConnected(false);
    };
    const acceptSnapshot = (snap: SnapshotPayload | undefined) => {
      applySnapshot(snap);
      if (!polling && typeof snap?.seq === "number") {
        cursorRef.current = Math.max(cursorRef.current, snap.seq);
      }
    };
    app.onclose = disconnect;
    app.onteardown = () => {
      disconnect();
      return {};
    };
    app.ontoolresult = (result) => {
      if (!alive) return;
      const snap = result.structuredContent as SnapshotPayload | undefined;
      if (Array.isArray(snap?.sessions)) receivedSnapshotRef.current = true;
      acceptSnapshot(snap);
    };
    app.onhostcontextchanged = (ctx) => {
      if (!alive) return;
      if (ctx.theme) applyDocumentTheme(ctx.theme);
      if (ctx.styles?.variables) applyHostStyleVariables(ctx.styles.variables);
    };

    const loop = async () => {
      while (alive) {
        try {
          const data = await callTool("app_wait_events", {
            cursor: cursorRef.current,
            state_version: stateVerRef.current,
            timeout_ms: 12000,
          });
          if (!alive || !data) continue;
          const nextInstance = typeof data.instanceId === "string" ? data.instanceId : "";
          if (nextInstance && instanceIdRef.current && nextInstance !== instanceIdRef.current) {
            pending = [];
            clearTimeout(timer);
            timer = undefined;
          }
          applySnapshot(data);
          if (typeof data.cursor === "number" && data.cursor > cursorRef.current) {
            cursorRef.current = data.cursor;
          }
          if (!Array.isArray(data.events) || data.events.length === 0) continue;
          const events: BridgeEvent[] = data.events;
          if (!data.tasks && events.some((ev) => ev.kind === "task_delivered")) {
            const delivered = new Set(events.filter((ev) => ev.kind === "task_delivered").map((ev) => ev.taskId));
            setTasks((prev) => prev.map((t) => delivered.has(t.id) ? { ...t, resultDelivered: true } : t));
          }
          let split = events.length;
          while (
            split > 0 &&
            (events[split - 1].kind === "delta" ||
              events[split - 1].kind === "tool_output" ||
              (events[split - 1].kind === "thinking" && Boolean(events[split - 1].text)))
          ) split--;
          if (split > 0) {
            pending.push(...events.slice(0, split));
            flush();
          }
          pending.push(...events.slice(split));
          if (pending.length > 0) timer ??= setTimeout(flush, 60);
        } catch {
          flush();
          if (alive) await new Promise((r) => setTimeout(r, 1200));
        }
      }
    };

    void (async () => {
      try {
        await app.connect();
      } catch {
        return; // Standalone preview.
      }
      if (!alive) return;
      const ctx = app.getHostContext();
      if (ctx?.theme) applyDocumentTheme(ctx.theme);
      if (ctx?.styles?.variables) applyHostStyleVariables(ctx.styles.variables);
      const caps = app.getHostCapabilities();
      setCanMessageHost(Boolean(caps?.message));
      setCanOpenLinks(Boolean(caps?.openLinks));

      if (!receivedSnapshotRef.current) {
        const snap = await callTool("app_snapshot", { include_models: false }).catch(() => undefined);
        if (!alive) return;
        if (!receivedSnapshotRef.current) acceptSnapshot(snap);
      }
      setConnected(true);
      polling = true;
      void loop();

      if (!hasModelsRef.current) {
        const catalog = await callTool("app_models", { refresh: false }).catch(() => undefined);
        if (alive && !hasModelsRef.current) applySnapshot(catalog);
      }

      void callTool("app_update", { action: "check", force: false })
        .then((res) => {
          if (alive && res?.update) setUpdateInfo(res.update);
        })
        .catch(() => {});
    })();

    return () => {
      alive = false;
      flush();
      void app.close();
    };
  }, [applySnapshot, callTool]);

  const activeSession = useMemo(
    () =>
      sessions.find((s) => s.key === selectedKey) ||
      (transientSession && transientSession.key === selectedKey ? transientSession : null),
    [sessions, selectedKey, transientSession]
  );

  // Lazy-load historical transcript when switching session
  useEffect(() => {
    if (!connected || !activeSession) return;
    if (activeSession.sessionId.startsWith("pending-")) return;
    const key = activeSession.key;
    if (historyBySession[key] !== undefined) return;

    let cancelled = false;
    setLoadingHistoryKey(key);
    (async () => {
      try {
        const res = await callTool("app_history", {
          agent: activeSession.agent,
          session_id: activeSession.sessionId,
          limit: 80,
        });
        if (cancelled) return;
        const msgs = Array.isArray(res?.messages) ? (res.messages as HistoryMessage[]) : [];
        setHistoryBySession((prev) => ({ ...prev, [key]: msgs }));
      } catch {
        if (!cancelled) {
          setHistoryBySession((prev) => ({ ...prev, [key]: [] }));
        }
      } finally {
        if (!cancelled) {
          setLoadingHistoryKey((cur) => (cur === key ? "" : cur));
        }
      }
    })();

    return () => {
      cancelled = true;
    };
  }, [connected, activeSession?.key, activeSession?.agent, activeSession?.sessionId, historyBySession, callTool]);

  useEffect(() => {
    if (!activeSession) return;
    setSelectedModel(activeSession.model || "");
    setSelectedEffort(activeSession.thinking || "");
    setSandbox(activeSession.sandbox === "workspace-write" ? "workspace-write" : "read-only");
  }, [activeSession?.key, activeSession?.model, activeSession?.thinking, activeSession?.sandbox]);

  const handleOpenLink = useCallback(
    (url: string) => {
      const app = appRef.current;
      if (app && canOpenLinks) {
        void app.openLink({ url });
      } else {
        void copyText(url).then((ok) => {
          flash(ok ? "已复制链接地址" : "复制失败");
        });
      }
    },
    [canOpenLinks, copyText, flash]
  );

  // Filter out Codex headless `exec` batch records by default (Q1=A)
  const visibleCatalogSessions = useMemo(() => {
    return sessions.filter((s) => {
      if (showCodexExec) return true;
      if (s.agent === "codex" && s.mode === "history" && s.source === "exec") return false;
      return true;
    });
  }, [sessions, showCodexExec]);

  const codexExecCount = useMemo(
    () => sessions.filter((s) => s.agent === "codex" && s.mode === "history" && s.source === "exec").length,
    [sessions]
  );

  const filteredSessions = useMemo(
    () => visibleCatalogSessions.filter((s) => filterAgent === "all" || s.agent === filterAgent),
    [visibleCatalogSessions, filterAgent]
  );

  // Dock workers: running, queued, or live managed/hot sessions
  const dockWorkers = useMemo(() => {
    return sessions.filter(
      (s) =>
        s.status === "running" ||
        s.status === "queued" ||
        s.mode === "hot" ||
        (s.mode === "managed" && (s.activeProcs || 0) > 0)
    );
  }, [sessions]);

  const runningCount = useMemo(
    () => sessions.filter((s) => s.status === "running" || s.status === "queued").length,
    [sessions]
  );

  const agentCounts = useMemo(() => {
    const counts: Record<"all" | AgentKind, number> = { all: 0, codex: 0, omp: 0, pi: 0 };
    for (const s of visibleCatalogSessions) {
      counts.all++;
      counts[s.agent]++;
    }
    return counts;
  }, [visibleCatalogSessions]);

  const activeOrHotSessions = useMemo(
    () => filteredSessions.filter((s) => s.mode === "hot" || s.mode === "managed" || s.status === "running"),
    [filteredSessions]
  );

  const historySessions = useMemo(
    () => filteredSessions.filter((s) => s.mode === "history" && s.status !== "running"),
    [filteredSessions]
  );

  const activeKey = activeSession?.key;
  const activeTasks = useMemo(
    () => (activeKey ? tasks.filter((t) => t.sessionKey === activeKey) : []),
    [tasks, activeKey]
  );
  const history = activeKey ? historyBySession[activeKey] : undefined;
  const events = activeKey ? eventsBySession[activeKey] : undefined;
  const blocks = useMemo(
    () => foldEventsToBlocks(history || [], events || [], activeTasks),
    [history, events, activeTasks]
  );

  const currentAgentModels = useMemo(() => {
    const agent = activeSession?.agent;
    if (!agent) return [];
    const list = modelsByAgent[agent] || [];
    const q = modelSearch.trim().toLowerCase();
    if (!q) return list;
    return list.filter(
      (m) =>
        m.selector.toLowerCase().includes(q) ||
        (m.displayName || "").toLowerCase().includes(q) ||
        (m.provider || "").toLowerCase().includes(q)
    );
  }, [activeSession?.agent, modelsByAgent, modelSearch]);

  const newAgentModels = useMemo(() => modelsByAgent[newAgent] || [], [modelsByAgent, newAgent]);
  const codexDefaultModel = useMemo(
    () => (modelsByAgent.codex || []).find((m) => m.isDefault) || null,
    [modelsByAgent]
  );

  const handleDismissOnboarding = useCallback(
    (nextSheet: "none" | "settings" = "none") => {
      onboardingPromptedRef.current = true;
      setSheet(nextSheet);
      void callTool("app_control", { action: "dismiss_onboarding" }).catch(() => {});
    },
    [callTool]
  );

  const effortsFor = useCallback(
    (agent: AgentKind, modelSelector: string) => {
      const list = modelsByAgent[agent] || [];
      const m = modelSelector
        ? list.find((x) => x.selector === modelSelector || x.id === modelSelector)
        : list.find((x) => x.isDefault);
      if (m?.reasoningLevels && m.reasoningLevels.length > 0) return m.reasoningLevels;
      return DEFAULT_EFFORTS[agent];
    },
    [modelsByAgent]
  );

  const handleSend = async () => {
    if (!activeSession || !draft.trim() || busyAction) return;
    const text = draft.trim();
    setBusyAction(true);
    try {
      if (activeSession.status === "running" && (deliverMode === "steer" || deliverMode === "followUp")) {
        await callTool("app_control", {
          action: deliverMode === "steer" ? "steer" : "follow_up",
          agent: activeSession.agent,
          sessionId: activeSession.sessionId,
          message: text,
        });
        flash(deliverMode === "steer" ? "已发送 steer 纠偏" : "已加入 followUp 队列");
      } else {
        await callTool("app_dispatch", {
          agent: activeSession.agent,
          sessionId: activeSession.sessionId,
          alias: activeSession.alias,
          attachHot: activeSession.mode === "hot",
          resume: activeSession.mode === "history" || activeSession.mode === "hot",
          deliverAs: deliverMode,
          prompt: text,
          cwd: activeSession.cwd,
          model: selectedModel,
          reasoningEffort: selectedEffort,
          sandbox,
        });
      }
      setDraft("");
    } catch (err: any) {
      flash(`发送失败: ${err?.message || err}`);
    } finally {
      setBusyAction(false);
    }
  };

  const handleAbortSession = async (target: SessionInfo) => {
    try {
      await callTool("app_control", {
        action: "abort",
        taskId: target.activeTaskId || "",
        agent: target.agent,
        sessionId: target.sessionId,
      });
      flash(`已中止 ${shortLabel(target)}`);
    } catch (err: any) {
      flash(`中止失败: ${err?.message || err}`);
    }
  };

  const handleCloseSessionProc = async (target: SessionInfo) => {
    try {
      await callTool("app_control", {
        action: "close",
        agent: target.agent,
        sessionId: target.sessionId,
      });
      const snap = await callTool("app_snapshot", { include_models: false });
      applySnapshot(snap as SnapshotPayload);
      flash(`已释放 ${shortLabel(target)} 进程树内存`);
    } catch (err: any) {
      flash(`释放失败: ${err?.message || err}`);
    }
  };

  const handleAbortAll = async () => {
    try {
      const res = await callTool("app_control", { action: "abort_all" });
      flash(`已中止 ${res?.aborted ?? 0} 个运行中子代理`);
    } catch (err: any) {
      flash(`全部中止失败: ${err?.message || err}`);
    }
  };

  const handleCreateSession = async () => {
    if (!newPrompt.trim() || busyAction) return;
    setBusyAction(true);
    try {
      const res = await callTool("app_dispatch", {
        agent: newAgent,
        sessionId: newThreadId.trim(),
        alias: newAlias.trim(),
        newSession: !newThreadId.trim() && !newAttachHot,
        attachHot: newAttachHot,
        resume: Boolean(newThreadId.trim()),
        cwd: newCwd.trim(),
        model: newModel,
        reasoningEffort: newEffort,
        sandbox: newSandbox,
        memoryLimitMb: newMemLimit,
        prompt: newPrompt.trim(),
      });
      if (res?.task?.sessionKey) {
        transientSessionRef.current = null;
        setTransientSession(null);
        pendingFocusRef.current = res.task.sessionKey.includes(":pending-") ? res.task.sessionKey : "";
        selectedKeyRef.current = res.task.sessionKey;
        setSelectedKey(res.task.sessionKey);
        setViewMode("chat");
      }
      setNewPrompt("");
      setSheet("none");
      flash("任务已派发");
    } catch (err: any) {
      flash(`派发失败: ${err?.message || err}`);
    } finally {
      setBusyAction(false);
    }
  };

  const sendMessageBack = async (text: string, label: string) => {
    const app = appRef.current;
    if (!app) return;
    try {
      await app.sendMessage({
        role: "user",
        content: [{ type: "text", text }],
      });
      flash(label);
    } catch (err: any) {
      flash(`回传失败: ${err?.message || err}`);
    }
  };

  const handleSendBackToGemini = async (customText?: string) => {
    if (!activeSession) return;
    const latestTask = activeTasks[0];
    const lastAssistant = [...blocks].reverse().find((b) => b.kind === "assistant");
    const body =
      customText ||
      latestTask?.result ||
      (lastAssistant && lastAssistant.kind === "assistant" ? lastAssistant.text : "") ||
      latestTask?.error ||
      "(暂无输出)";
    const msg = [
      `[Agent Bridge 回传] Agent=${activeSession.agent} Session=${shortLabel(activeSession)} (${activeSession.sessionId})`,
      latestTask ? `Task=${latestTask.id} Status=${latestTask.status}` : "",
      "",
      body,
    ]
      .filter(Boolean)
      .join("\n");
    await sendMessageBack(msg, "已回传给当前 Gemini 对话");
  };
  const sendBackRef = useRef(handleSendBackToGemini);
  useLayoutEffect(() => {
    sendBackRef.current = handleSendBackToGemini;
  });
  const sendBackBlock = useCallback((text: string) => {
    void sendBackRef.current(text);
  }, []);

  const handleBatchSendToGemini = async (targets: SessionInfo[]) => {
    if (targets.length === 0) return;
    const sections = targets.map((s) => {
      const t = tasks.find((x) => x.sessionKey === s.key);
      const evs = eventsBySession[s.key] || [];
      const lastEv = [...evs].reverse().find((e) => e.kind === "task_done" || e.kind === "message");
      const body = t?.result || lastEv?.text || t?.error || "(暂无输出)";
      return [
        `### [${s.agent.toUpperCase()}] ${shortLabel(s)} (${s.sessionId})`,
        t ? `- Task: \`${t.id}\` | Status: \`${t.status}\`` : `- Status: \`${s.status}\``,
        "",
        body,
      ].join("\n");
    });
    const combined = `[Agent Bridge 并发汇总回传 · ${targets.length} 个子代理]\n\n${sections.join("\n\n---\n\n")}`;
    await sendMessageBack(combined, `已汇总回传 ${targets.length} 个子代理结果`);
  };

  const handleOpenSubagent = (agent: AgentKind, subId: string, parentTitle: string) => {
    const key = `${agent}:${subId}`;
    if (!sessionsRef.current.some((s) => s.key === key)) {
      const subSess: SessionInfo = {
        key,
        agent,
        sessionId: subId,
        title: `${parentTitle} / 子代理`,
        mode: "history",
        status: "completed",
        updatedAt: new Date().toISOString(),
      };
      transientSessionRef.current = subSess;
      setTransientSession(subSess);
    }
    pendingFocusRef.current = "";
    selectedKeyRef.current = key;
    setSelectedKey(key);
    setViewMode("chat");
  };

  const handleRefreshAll = async () => {
    setBusyAction(true);
    try {
      const snap = await callTool("app_snapshot", { include_models: true });
      applySnapshot(snap as SnapshotPayload);
      applySnapshot(await callTool("app_models", { refresh: true }));
      if (activeSession) {
        setHistoryBySession((prev) => {
          const next = { ...prev };
          delete next[activeSession.key];
          return next;
        });
      }
      flash("会话、历史、内存与模型目录已刷新");
    } finally {
      setBusyAction(false);
    }
  };

  useEffect(() => {
    setConfirmDeleteActive(false);
  }, [selectedKey]);

  useEffect(() => {
    if (!confirmDeleteActive) return;
    const t = setTimeout(() => setConfirmDeleteActive(false), 4000);
    return () => clearTimeout(t);
  }, [confirmDeleteActive]);

  const pruneDeletedLocalState = useCallback((deletedKeys: string[]) => {
    if (deletedKeys.length === 0) return;
    const removed = new Set(deletedKeys);
    const remaining = sessionsRef.current.filter((s) => !removed.has(s.key));
    sessionsRef.current = remaining;
    setSessions(remaining);
    if (transientSessionRef.current && removed.has(transientSessionRef.current.key)) {
      transientSessionRef.current = null;
      setTransientSession(null);
    }
    if (removed.has(selectedKeyRef.current)) {
      const nextKey = remaining[0]?.key || "";
      selectedKeyRef.current = nextKey;
      setSelectedKey(nextKey);
    }
    setTasks((prev) => prev.filter((t) => !removed.has(t.sessionKey)));
    setEventsBySession((prev) => {
      const next = { ...prev };
      for (const k of deletedKeys) delete next[k];
      return next;
    });
    setHistoryBySession((prev) => {
      const next = { ...prev };
      for (const k of deletedKeys) delete next[k];
      return next;
    });
  }, []);

  const handleDeleteSession = async (s: SessionInfo) => {
    if (!s.pluginOwned) {
      flash("仅限删除由插件拉起的对话");
      return;
    }
    setBusyAction(true);
    try {
      await callTool("app_control", {
        action: "delete",
        agent: s.agent,
        sessionId: s.sessionId,
      });
      pruneDeletedLocalState([s.key]);
      flash(`已删除对话: ${shortLabel(s)}`);
    } catch (err: any) {
      flash(`删除失败: ${err?.message || err}`);
    } finally {
      setBusyAction(false);
    }
  };

  const handleDeleteBatch = async (targets: SessionInfo[]) => {
    const owned = targets.filter((s) => s.pluginOwned);
    if (owned.length === 0) {
      flash("仅限删除由插件拉起的对话");
      return;
    }
    setBusyAction(true);
    try {
      const res = await callTool("app_control", {
        action: "delete_batch",
        sessionKeys: owned.map((s) => s.key),
      });
      const deleted: string[] = Array.isArray(res?.deleted) ? res.deleted : [];
      const failedCount = res?.failed ? Object.keys(res.failed).length : 0;
      pruneDeletedLocalState(deleted);
      if (failedCount > 0) {
        flash(`已删除 ${deleted.length} 个对话，${failedCount} 个失败`);
      } else {
        flash(`已删除 ${deleted.length} 个插件对话`);
      }
    } catch (err: any) {
      flash(`批量删除失败: ${err?.message || err}`);
    } finally {
      setBusyAction(false);
    }
  };

  const handleUpdatePolicy = async (next: ResourcePolicy) => {
    setPolicy(next);
    try {
      const res = await callTool("app_control", {
        action: "set_policy",
        softWarnMb: next.softWarnMb,
        hardLimitMb: next.hardLimitMb,
        idleTimeoutSec: next.idleTimeoutSec ?? 0,
        waitTimeoutSec: next.waitTimeoutSec || 1800,
        waitMaxResultChars: next.waitMaxResultChars ?? 12000,
        reuseWindowSec: next.reuseWindowSec ?? 1800,
        renderMaxKb: next.renderMaxKb ?? 64,
      });
      if (res?.policy) {
        setPolicy(res.policy);
        if (res.policy.renderMaxKb !== policy.renderMaxKb) {
          // Reload the active transcript now and other sessions on next selection.
          setHistoryBySession({});
        }
      }
      flash("运行策略已保存");
    } catch (err: any) {
      setPolicy(policy);
      flash(`策略更新失败: ${err?.message || err}`);
    }
  };

  const handleToggleExt = async (ext: ExtStatus) => {
    try {
      const res = await callTool("app_extensions", {
        action: ext.installed ? "uninstall" : "install",
        agent: ext.agent,
      });
      if (res?.extensions) setExtensions(res.extensions);
      flash(`${ext.agent.toUpperCase()} 热扩展已${ext.installed ? "卸载" : "安装"}`);
    } catch (err: any) {
      flash(`操作失败: ${err?.message || err}`);
    }
  };

  const handleCheckUpdate = async () => {
    setUpdatingPlugin(true);
    try {
      const res = await callTool("app_update", { action: "check", force: true });
      const info = res?.update as UpdateStatus | undefined;
      if (info) setUpdateInfo(info);
      if (info?.error) {
        flash(`检查更新失败: ${info.error}`);
      } else if (info?.hasUpdate && info.latestVersion) {
        flash(`发现新版本 v${info.latestVersion}`);
      } else if (info?.currentVersion) {
        flash(`已是最新版本 v${info.currentVersion}`);
      }
    } catch (err: any) {
      flash(`检查更新失败: ${err?.message || err}`);
    } finally {
      setUpdatingPlugin(false);
    }
  };

  const handleApplyUpdate = async () => {
    setUpdatingPlugin(true);
    try {
      const res = await callTool("app_update", { action: "apply", force: false });
      const info = res?.update as UpdateStatus | undefined;
      if (info) setUpdateInfo(info);
      if (res?.result?.updated) {
        flash(`已更新至 v${res.result.toVersion}，请在 Plugins 页重新开关一次以加载新进程`);
      } else {
        flash(res?.result?.message || "当前已是最新版本");
      }
    } catch (err: any) {
      flash(`自动更新失败: ${err?.message || err}`);
    } finally {
      setUpdatingPlugin(false);
    }
  };

  const renderCompactRow = (s: SessionInfo) => {
    const dir = lastPathSegment(s.cwd);
    const isCopied = copiedId === s.sessionId;
    return (
      <div key={s.key} className={`sess-item ${s.key === selectedKey ? "active" : ""}`}>
        <span className={`sess-bar-accent ${s.agent}`} />
        <button
          type="button"
          className="sess-item-btn"
          title={`${shortLabel(s)}\nID: ${s.sessionId}${s.cwd ? `\n目录: ${s.cwd}` : ""}`}
          onClick={() => {
            pendingFocusRef.current = "";
            setSelectedKey(s.key);
            setViewMode("chat");
            setDrawerOpen(false);
          }}
        >
          {s.status === "running" && <span className="dot running" />}
          <span className="sess-item-title">{shortLabel(s)}</span>
          {s.subagents && s.subagents.length > 0 && (
            <span className="proc-pill">+{s.subagents.length}</span>
          )}
          {dir && <span className="sess-item-dir">{dir}</span>}
        </button>
        <button
          type="button"
          className="icon-btn sess-item-copy"
          aria-label="复制对话 ID"
          title={`复制对话 ID: ${s.sessionId}`}
          onClick={(e) => {
            e.stopPropagation();
            copySessionId(s.sessionId);
          }}
        >
          {isCopied ? <IconCheck size={13} stroke={2} /> : <IconCopy size={13} stroke={1.75} />}
        </button>
      </div>
    );
  };

  useEffect(() => {
    if (!drawerOpen && sheet === "none") return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key !== "Escape" || e.defaultPrevented) return;
      if (sheet === "onboarding") {
        handleDismissOnboarding("none");
      } else if (sheet !== "none") {
        setSheet("none");
      } else if (drawerOpen) {
        setDrawerOpen(false);
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [drawerOpen, sheet, handleDismissOnboarding]);

  return (
    <div className="shell">
      {/* Row 1: Compact Header */}
      <header className="topbar">
        <div className="brand">
          <span className="brand-mark" />
          <span className="brand-title">Agent Bridge</span>
        </div>
        <div className="top-actions">
          <button
            type="button"
            className={`btn ghost ${drawerOpen ? "active-toggle" : ""}`}
            onClick={() => {
              if (sheet !== "none") {
                if (sheet === "onboarding") handleDismissOnboarding("none");
                else setSheet("none");
              }
              setDrawerOpen((v) => !v);
            }}
            title="展开或收起会话抽屉（先选 Agent，再选对话）"
          >
            <IconLayoutSidebar size={15} stroke={1.75} />
            <span>会话 ({visibleCatalogSessions.length})</span>
          </button>
          <button
            type="button"
            className="btn primary"
            onClick={() => {
              setDrawerOpen(false);
              setSheet("new");
            }}
            title="新建或附着会话"
          >
            <IconPlus size={14} stroke={2} />
            <span>新任务</span>
          </button>
          <button
            type="button"
            className="icon-btn"
            onClick={handleRefreshAll}
            disabled={busyAction}
            aria-label="刷新"
            title="刷新会话、历史与模型"
          >
            <IconRefresh size={15} stroke={1.75} />
          </button>
          <button
            type="button"
            className="icon-btn"
            style={{ position: "relative" }}
            onClick={() => {
              setDrawerOpen(false);
              setSheet("settings");
            }}
            aria-label="设置"
            title={
              updateInfo?.hasUpdate && updateInfo.latestVersion
                ? `发现新版本 v${updateInfo.latestVersion}（点击打开设置更新）`
                : "内存策略、内核状态、热扩展与插件更新"
            }
          >
            <IconAdjustmentsHorizontal size={15} stroke={1.75} />
            {updateInfo?.hasUpdate && (
              <span
                style={{
                  position: "absolute",
                  top: 4,
                  right: 4,
                  width: 6,
                  height: 6,
                  borderRadius: "50%",
                  background: "var(--ok, #34d399)",
                }}
              />
            )}
          </button>
        </div>
      </header>

      {/* Row 2: Dedicated Multi-Subagent Bar (Q2=A) */}
      <div className="workers-dock">
        {dockWorkers.length === 0 ? (
          <div className="workers-dock-idle">
            <IconCpu size={14} stroke={1.75} />
            <span>空闲 · 0 个运行中子代理</span>
          </div>
        ) : (
          <div className="workers-dock-strip">
            {dockWorkers.map((s) => (
              <div
                key={s.key}
                className={`worker-pill ${s.key === selectedKey && viewMode === "chat" ? "active" : ""}`}
              >
                <button
                  type="button"
                  className="worker-pill-main"
                  onClick={() => {
                    pendingFocusRef.current = "";
                    setSelectedKey(s.key);
                    setViewMode("chat");
                  }}
                  title={`${shortLabel(s)} · ${s.lastActivity || s.status}`}
                >
                  <span className={`dot ${s.status || "completed"}`} />
                  <span className={`agent-tag ${s.agent}`}>{s.agent}</span>
                  <span className="worker-pill-name">{shortLabel(s)}</span>
                  {(s.memoryMb || 0) > 0 && (
                    <span className="mono-metric">{s.memoryMb!.toFixed(0)}M</span>
                  )}
                </button>
                {s.status === "running" && (
                  <button
                    type="button"
                    className="worker-pill-stop"
                    aria-label="中止子代理"
                    title="中止该子代理"
                    onClick={() => handleAbortSession(s)}
                  >
                    <IconPlayerStop size={13} stroke={2} />
                  </button>
                )}
              </div>
            ))}
          </div>
        )}
        <div className="dock-right">
          <button
            type="button"
            className={`btn ghost ${viewMode === "workers" ? "active-toggle" : ""}`}
            style={{ padding: "3px 7px" }}
            onClick={() => setViewMode((m) => (m === "workers" ? "chat" : "workers"))}
            title="切换并发子代理总览"
          >
            {viewMode === "workers" ? (
              <>
                <IconMessage size={14} stroke={1.75} />
                <span>对话</span>
              </>
            ) : (
              <>
                <IconLayoutGrid size={14} stroke={1.75} />
                <span>总览{runningCount > 0 ? ` (${runningCount})` : ""}</span>
              </>
            )}
          </button>
        </div>
      </div>

      {/* Main Content */}
      <div className="body">
        {/* Session Drawer (mounted on demand when opened) */}
        {drawerOpen && (
          <>
            <div
              className="drawer-backdrop"
              aria-hidden="true"
              onClick={() => setDrawerOpen(false)}
            />
            <aside className="sidebar drawer-open">
              <div className="sidebar-top">
                <div className="sidebar-header-row">
                  <strong style={{ fontSize: 13 }}>选择 Agent 与对话</strong>
                  <div style={{ display: "flex", alignItems: "center", gap: 6 }}>
                    {codexExecCount > 0 && (filterAgent === "all" || filterAgent === "codex") && (
                      <label className="exec-toggle" title="显示无头 codex exec 批处理历史记录">
                        <input
                          type="checkbox"
                          checked={showCodexExec}
                          onChange={(e) => setShowCodexExec(e.target.checked)}
                        />
                        <span>含 exec ({codexExecCount})</span>
                      </label>
                    )}
                    <button
                      type="button"
                      className="icon-btn"
                      aria-label="关闭会话抽屉"
                      onClick={() => setDrawerOpen(false)}
                    >
                      <IconX size={15} stroke={1.75} />
                    </button>
                  </div>
                </div>

                <div className="sidebar-agent-tabs">
                  {(["all", "codex", "omp", "pi"] as const).map((k) => (
                    <button
                      type="button"
                      key={k}
                      className={`s-tab ${filterAgent === k ? "active" : ""}`}
                      onClick={() => setFilterAgent(k)}
                    >
                      <span>{k === "all" ? "全部" : k.toUpperCase()}</span>
                      <span className="mono-metric">{agentCounts[k]}</span>
                    </button>
                  ))}
                </div>
              </div>

              <div className="session-list">
                {activeOrHotSessions.length > 0 && (
                  <>
                    <div className="sess-group-title">活跃 / 热附着 ({activeOrHotSessions.length})</div>
                    {activeOrHotSessions.map(renderCompactRow)}
                  </>
                )}

                {historySessions.length > 0 && (
                  <>
                    <div className="sess-group-title">历史对话 ({historySessions.length})</div>
                    {historySessions.map(renderCompactRow)}
                  </>
                )}

                {filteredSessions.length === 0 && (
                  <div className="empty-state">暂无匹配对话，点击右上角「新任务」发起协作。</div>
                )}
              </div>
            </aside>
          </>
        )}

        {/* Main Panel: Workers Overview OR Focused Chat */}
        <main className="main">
          {viewMode === "workers" ? (
            <WorkersOverview
              sessions={sessions}
              tasks={tasks}
              policy={policy}
              filterAgent={filterAgent}
              canMessageHost={canMessageHost}
              onFocusSession={(k) => {
                pendingFocusRef.current = "";
                setSelectedKey(k);
                setViewMode("chat");
              }}
              onCopySessionId={copySessionId}
              onOpenSubagent={handleOpenSubagent}
              onAbortSession={handleAbortSession}
              onCloseSessionProc={handleCloseSessionProc}
              onDeleteSession={handleDeleteSession}
              onDeleteBatch={handleDeleteBatch}
              onAbortAll={handleAbortAll}
              onBatchSendToGemini={handleBatchSendToGemini}
              onNewTask={() => setSheet("new")}
              shortLabel={shortLabel}
            />
          ) : activeSession ? (
            <>
              <div className="session-bar">
                <div className="session-bar-row">
                  <div className="session-meta-top">
                    <span className={`dot ${activeSession.status || "completed"}`} />
                    <span className={`agent-tag ${activeSession.agent}`}>{activeSession.agent}</span>
                    {activeSession.mode === "hot" && <span className="agent-tag hot">HOT</span>}
                    <strong title={shortLabel(activeSession)}>{shortLabel(activeSession)}</strong>
                  </div>
                  <div className="top-actions">
                    {(activeSession.memoryMb || 0) > 0 && (
                      <span
                        className={`proc-pill ${
                          policy.softWarnMb > 0 && (activeSession.memoryMb || 0) >= policy.softWarnMb
                            ? "text-warn"
                            : ""
                        }`}
                        title={`当前进程树内存（${activeSession.activeProcs || 1} 个进程）`}
                      >
                        {activeSession.memoryMb!.toFixed(0)} MB
                        {(activeSession.activeProcs || 0) > 1 ? ` · ${activeSession.activeProcs}p` : ""}
                      </span>
                    )}
                    {activeSession.status === "running" && (
                      <button
                        type="button"
                        className="btn danger"
                        onClick={() => handleAbortSession(activeSession)}
                      >
                        <IconPlayerStop size={14} stroke={1.75} />
                        <span>中止</span>
                      </button>
                    )}
                    {canMessageHost && (
                      <button
                        type="button"
                        className="btn"
                        onClick={() => handleSendBackToGemini()}
                        title="将本轮输出发回当前 Gemini 对话"
                      >
                        <IconSend size={14} stroke={1.75} />
                        <span>回传</span>
                      </button>
                    )}
                    {activeSession.pluginOwned && (
                      confirmDeleteActive ? (
                        <button
                          type="button"
                          className="btn danger"
                          disabled={busyAction}
                          onClick={() => {
                            setConfirmDeleteActive(false);
                            void handleDeleteSession(activeSession);
                          }}
                        >
                          <IconTrash size={13} stroke={1.9} />
                          <span>确认删除?</span>
                        </button>
                      ) : (
                        <button
                          type="button"
                          className="icon-btn danger"
                          disabled={busyAction}
                          aria-label="删除该插件对话"
                          title="永久删除该插件拉起的对话"
                          onClick={() => setConfirmDeleteActive(true)}
                        >
                          <IconTrash size={14} stroke={1.75} />
                        </button>
                      )
                    )}
                  </div>
                </div>

                <TaskNotice task={activeTasks[0]} canMessageHost={canMessageHost} />
                <div className="session-meta-line">
                  <button
                    type="button"
                    className="id-copy-chip"
                    onClick={() => copySessionId(activeSession.sessionId)}
                    title={`点击复制完整对话 ID: ${activeSession.sessionId}`}
                  >
                    {copiedId === activeSession.sessionId ? (
                      <IconCheck size={13} stroke={2} />
                    ) : (
                      <IconCopy size={13} stroke={1.75} />
                    )}
                    <span>{activeSession.sessionId.slice(0, 12)}</span>
                  </button>
                  {activeSession.cwd && (
                    <span className="session-cwd" title={activeSession.cwd}>
                      {activeSession.cwd}
                    </span>
                  )}
                </div>

                {activeSession.subagents && activeSession.subagents.length > 0 && (
                  <details className="subagent-tree">
                    <summary>
                      <IconGitBranch size={14} stroke={1.75} />
                      <span>嵌套子代理 ({activeSession.subagents.length})</span>
                    </summary>
                    <div className="subagent-list">
                      {activeSession.subagents.map((sub) => (
                        <button
                          type="button"
                          key={sub.id}
                          className="subagent-item"
                          onClick={() =>
                            handleOpenSubagent(activeSession.agent, sub.id, shortLabel(activeSession))
                          }
                        >
                          <span className={`dot ${sub.status || "completed"}`} />
                          <span className="subagent-role">{sub.role || "subagent"}</span>
                          <span className="subagent-title">{sub.title || sub.id.slice(0, 14)}</span>
                        </button>
                      ))}
                    </div>
                  </details>
                )}
              </div>

              <ChatTimeline
                key={activeSession.key}
                session={activeSession}
                blocks={blocks}
                loading={loadingHistoryKey === activeSession.key}
                onOpenLink={handleOpenLink}
                copyText={copyText}
                flash={flash}
                onSendBack={canMessageHost ? sendBackBlock : undefined}
              />

              {/* Bottom Composer (VS Code Codex style) */}
              <Composer
                agent={activeSession.agent}
                sessionLabel={shortLabel(activeSession)}
                isRunning={activeSession.status === "running" || activeSession.status === "queued"}
                busy={busyAction}
                draft={draft}
                onDraftChange={setDraft}
                models={currentAgentModels}
                selectedModel={selectedModel}
                onSelectModel={setSelectedModel}
                efforts={effortsFor(activeSession.agent, selectedModel)}
                selectedEffort={selectedEffort}
                onSelectEffort={setSelectedEffort}
                sandbox={sandbox}
                onSelectSandbox={setSandbox}
                deliverMode={deliverMode}
                onSelectDeliverMode={setDeliverMode}
                onSend={() => void handleSend()}
                onAbort={() => void handleAbortSession(activeSession)}
              />
            </>
          ) : (
            <div className="empty-state">
              <strong>Antigravity Agent Bridge</strong>
              <div>在右上角「会话」先选 Agent 再选对话，或点「新任务」启动多个并发子代理。</div>
              <button type="button" className="btn primary" onClick={() => setSheet("new")}>
                <IconPlus size={14} stroke={2} />
                <span>新建或附着会话</span>
              </button>
            </div>
          )}

          {/* New Session / Attach Sheet */}
          {sheet === "new" && (
            <div className="sheet" onClick={() => setSheet("none")}>
              <div className="sheet-card" onClick={(e) => e.stopPropagation()}>
                <div className="sheet-title">
                  <span>新建任务 / 附着会话</span>
                  <button
                    type="button"
                    className="icon-btn"
                    aria-label="关闭"
                    onClick={() => setSheet("none")}
                  >
                    <IconX size={16} stroke={1.75} />
                  </button>
                </div>

                <div className="control-row">
                  <div className="field" style={{ flex: 1 }}>
                    <label>目标 Agent</label>
                    <select
                      className="select"
                      value={newAgent}
                      onChange={(e) => {
                        setNewAgent(e.target.value as AgentKind);
                        setNewModel("");
                        setNewEffort("");
                      }}
                    >
                      <option value="codex">Codex</option>
                      <option value="omp">Oh My Pi (omp)</option>
                      <option value="pi">Pi</option>
                    </select>
                  </div>
                  <div className="field" style={{ flex: 1 }}>
                    <label>会话别名 (并发区分)</label>
                    <input
                      className="input"
                      placeholder="如 codex-api"
                      value={newAlias}
                      onChange={(e) => setNewAlias(e.target.value)}
                    />
                  </div>
                </div>

                <div className="control-row">
                  <div className="field" style={{ flex: 2 }}>
                    <label>模型 ({newAgentModels.length} 个可选)</label>
                    <select
                      className="select"
                      value={newModel}
                      onChange={(e) => setNewModel(e.target.value)}
                    >
                      <option value="">沿用 Agent 默认配置</option>
                      {newAgentModels.map((m) => (
                        <option key={m.selector} value={m.selector}>
                          {m.provider ? `[${m.provider}] ` : ""}
                          {m.displayName || m.id}
                          {m.isDefault ? " (默认)" : ""}
                        </option>
                      ))}
                    </select>
                  </div>
                  <div className="field" style={{ flex: 1 }}>
                    <label>思考强度</label>
                    <select
                      className="select"
                      value={newEffort}
                      onChange={(e) => setNewEffort(e.target.value)}
                    >
                      <option value="">默认</option>
                      {effortsFor(newAgent, newModel).map((lv) => (
                        <option key={lv} value={lv}>
                          {lv}
                        </option>
                      ))}
                    </select>
                  </div>
                </div>

                <div className="control-row">
                  <div className="field" style={{ flex: 1 }}>
                    <label>权限沙箱</label>
                    <select
                      className="select"
                      value={newSandbox}
                      onChange={(e) => setNewSandbox(e.target.value as any)}
                    >
                      <option value="read-only">read-only (只读)</option>
                      <option value="workspace-write">workspace-write (工作区可写)</option>
                    </select>
                  </div>
                  <div className="field" style={{ flex: 1 }}>
                    <label>单会话内存硬上限</label>
                    <select
                      className="select"
                      value={newMemLimit}
                      onChange={(e) => setNewMemLimit(Number(e.target.value))}
                    >
                      <option value={0}>沿用全局策略</option>
                      <option value={1024}>1024 MB</option>
                      <option value={2048}>2048 MB</option>
                      <option value={4096}>4096 MB</option>
                    </select>
                  </div>
                </div>

                <div className="control-row">
                  <div className="field" style={{ flex: 1 }}>
                    <label>已有 Session / Thread ID (留空新建)</label>
                    <input
                      className="input"
                      placeholder="粘贴对话 ID"
                      value={newThreadId}
                      onChange={(e) => setNewThreadId(e.target.value)}
                    />
                  </div>
                  <div className="field" style={{ flex: 1 }}>
                    <label>工作目录 (可选)</label>
                    <input
                      className="input"
                      placeholder={
                        IS_MAC
                          ? "如 /Users/you/my-project"
                          : IS_WINDOWS
                            ? "如 E:\\my-project"
                            : "如 /home/you/my-project"
                      }
                      value={newCwd}
                      onChange={(e) => setNewCwd(e.target.value)}
                    />
                  </div>
                </div>

                <label style={{ display: "flex", alignItems: "center", gap: 6, fontSize: 13 }}>
                  <input
                    type="checkbox"
                    checked={newAttachHot}
                    onChange={(e) => setNewAttachHot(e.target.checked)}
                  />
                  热附着已打开的桌面端 / TUI 会话
                </label>

                <div className="field">
                  <label>任务指令</label>
                  <textarea
                    className="textarea"
                    placeholder="输入交给该 Agent 执行的任务…"
                    value={newPrompt}
                    onChange={(e) => setNewPrompt(e.target.value)}
                  />
                </div>

                <div className="composer-foot">
                  <button type="button" className="btn" onClick={() => setSheet("none")}>
                    取消
                  </button>
                  <button
                    type="button"
                    className="btn primary"
                    disabled={busyAction || !newPrompt.trim()}
                    onClick={handleCreateSession}
                  >
                    立即派发
                  </button>
                </div>
              </div>
            </div>
          )}

          {/* Settings Sheet */}
          {sheet === "settings" && (
            <div className="sheet" onClick={() => setSheet("none")}>
              <div className="sheet-card" onClick={(e) => e.stopPropagation()}>
                <div className="sheet-title">
                  <span>资源策略、内核与热扩展</span>
                  <button
                    type="button"
                    className="icon-btn"
                    aria-label="关闭"
                    onClick={() => setSheet("none")}
                  >
                    <IconX size={16} stroke={1.75} />
                  </button>
                </div>

                <div className="sess-group-title" style={{ paddingLeft: 0 }}>
                  插件版本与上游更新（GitHub Releases）
                </div>
                <div className="status-row">
                  <div style={{ minWidth: 0 }}>
                    <div style={{ display: "flex", alignItems: "center", gap: 6, flexWrap: "wrap" }}>
                      <span
                        className={`dot ${
                          updateInfo?.error
                            ? "failed"
                            : updateInfo?.hasUpdate
                              ? "running"
                              : "completed"
                        }`}
                      />
                      <strong>v{updateInfo?.currentVersion || "0.3.14"}</strong>
                      {updateInfo?.restartRequired && updateInfo.appliedVersion ? (
                        <span className="mono-metric" style={{ color: "var(--ok, #34d399)" }}>
                          已安装 v{updateInfo.appliedVersion}（请开关插件重载）
                        </span>
                      ) : updateInfo?.hasUpdate && updateInfo.latestVersion ? (
                        <span className="mono-metric" style={{ color: "var(--accent)" }}>
                          可更新至 v{updateInfo.latestVersion}
                        </span>
                      ) : updateInfo?.latestVersion ? (
                        <span className="mono-metric" style={{ color: "var(--fg-2)" }}>
                          已是最新（上游 v{updateInfo.latestVersion}）
                        </span>
                      ) : (
                        <span className="mono-metric" style={{ color: "var(--fg-3)" }}>
                          {updateInfo?.error ? "检查失败" : "尚未检查"}
                        </span>
                      )}
                    </div>
                    <div
                      className="mono-metric"
                      style={{ color: "var(--fg-3)", overflow: "hidden", textOverflow: "ellipsis", whiteSpace: "nowrap" }}
                      title={updateInfo?.error || updateInfo?.repo || "liuyue44/Agent-Bridge"}
                    >
                      {updateInfo?.error || updateInfo?.repo || "liuyue44/Agent-Bridge"}
                    </div>
                  </div>
                  <div style={{ display: "flex", gap: 6, flexShrink: 0 }}>
                    {updateInfo?.releaseUrl && (
                      <button
                        type="button"
                        className="btn"
                        onClick={() => handleOpenLink(updateInfo.releaseUrl!)}
                      >
                        发布页
                      </button>
                    )}
                    <button
                      type="button"
                      className="btn"
                      disabled={updatingPlugin}
                      onClick={handleCheckUpdate}
                    >
                      {updatingPlugin ? "处理中…" : "检查更新"}
                    </button>
                    {updateInfo?.hasUpdate && (
                      <button
                        type="button"
                        className="btn primary"
                        disabled={updatingPlugin}
                        onClick={handleApplyUpdate}
                      >
                        一键更新
                      </button>
                    )}
                  </div>
                </div>
                {updateInfo?.notes && (
                  <details className="update-notes" open={Boolean(updateInfo.hasUpdate)}>
                    <summary>
                      <span>v{updateInfo.latestVersion || updateInfo.currentVersion} 更新日志</span>
                    </summary>
                    <div className="update-notes-body">
                      <MarkdownView
                        text={updateInfo.notes}
                        onOpenLink={handleOpenLink}
                        onCopyText={copyText}
                      />
                    </div>
                  </details>
                )}

                <div className="sess-group-title" style={{ paddingLeft: 0 }}>
                  会话进程树内存与 wait 等待策略
                </div>
                <div className="control-row">
                  <div className="field" style={{ flex: 1 }}>
                    <label>看板软预警阈值</label>
                    <select
                      className="select"
                      value={policy.softWarnMb}
                      onChange={(e) =>
                        handleUpdatePolicy({ ...policy, softWarnMb: Number(e.target.value) })
                      }
                    >
                      <option value={0}>关闭预警</option>
                      <option value={1024}>1024 MB</option>
                      <option value={1536}>1536 MB (推荐)</option>
                      <option value={2048}>2048 MB</option>
                      <option value={4096}>4096 MB</option>
                    </select>
                  </div>
                  <div className="field" style={{ flex: 1 }}>
                    <label>单会话进程树内存硬上限</label>
                    <select
                      className="select"
                      value={policy.hardLimitMb}
                      onChange={(e) =>
                        handleUpdatePolicy({ ...policy, hardLimitMb: Number(e.target.value) })
                      }
                    >
                      <option value={0}>不硬杀（仅监控+连根清理）</option>
                      <option value={1024}>1024 MB</option>
                      <option value={2048}>2048 MB</option>
                      <option value={4096}>4096 MB</option>
                    </select>
                  </div>
                </div>
                <div className="field">
                  <label>Codex 主线程静默提醒（仅提示，不中止任务）</label>
                  <select
                    className="select"
                    value={policy.idleTimeoutSec ?? 0}
                    onChange={(e) =>
                      handleUpdatePolicy({ ...policy, idleTimeoutSec: Number(e.target.value) })
                    }
                  >
                    <option value={0}>关闭（默认）</option>
                    <option value={60}>1 分钟</option>
                    <option value={120}>2 分钟</option>
                    <option value={300}>5 分钟</option>
                    <option value={600}>10 分钟</option>
                  </select>
                </div>
                <div className="field">
                  <label>wait 默认等待超时（派发时自动附带 --timeout 并同步通知主控）</label>
                  <select
                    className="select"
                    value={policy.waitTimeoutSec || 1800}
                    onChange={(e) =>
                      handleUpdatePolicy({ ...policy, waitTimeoutSec: Number(e.target.value) })
                    }
                  >
                    <option value={300}>300 秒（5 分钟）</option>
                    <option value={600}>600 秒（10 分钟）</option>
                    <option value={1800}>1800 秒（30 分钟，默认）</option>
                    <option value={3600}>3600 秒（60 分钟）</option>
                    <option value={7200}>7200 秒（2 小时）</option>
                    <option value={14400}>14400 秒（4 小时）</option>
                  </select>
                </div>
                <div className="field">
                  <label>wait 回传主控字数上限（派发时自动附带 --max-result-chars）</label>
                  <select
                    className="select"
                    value={policy.waitMaxResultChars ?? 12000}
                    onChange={(e) =>
                      handleUpdatePolicy({ ...policy, waitMaxResultChars: Number(e.target.value) })
                    }
                  >
                    <option value={12000}>12,000 字（默认）</option>
                    <option value={24000}>24,000 字</option>
                    <option value={48000}>48,000 字</option>
                    <option value={100000}>100,000 字</option>
                    <option value={-1}>不截断（直接回传全文）</option>
                  </select>
                </div>
                <div className="field">
                  <label>短时同任务自动续接窗口（同目录空闲插件对话自动复用已读上下文）</label>
                  <select
                    className="select"
                    value={policy.reuseWindowSec ?? 1800}
                    onChange={(e) =>
                      handleUpdatePolicy({ ...policy, reuseWindowSec: Number(e.target.value) })
                    }
                  >
                    <option value={-1}>关闭自动续接（未传 session_id 时总是新建对话）</option>
                    <option value={600}>600 秒（10 分钟）</option>
                    <option value={1800}>1800 秒（30 分钟，默认）</option>
                    <option value={3600}>3600 秒（60 分钟）</option>
                    <option value={7200}>7200 秒（2 小时）</option>
                  </select>
                </div>
                <div className="field">
                  <label>单条消息渲染上限（实时消息与历史预览）</label>
                  <select
                    className="select"
                    value={policy.renderMaxKb ?? 64}
                    onChange={(e) =>
                      handleUpdatePolicy({ ...policy, renderMaxKb: Number(e.target.value) })
                    }
                  >
                    <option value={16}>16 KiB（约 5 千汉字）</option>
                    <option value={64}>64 KiB（约 2 万汉字，默认）</option>
                    <option value={128}>128 KiB（约 4 万汉字）</option>
                    <option value={256}>256 KiB（约 8 万汉字）</option>
                    <option value={512}>512 KiB（约 16 万汉字）</option>
                    <option value={-1}>不截断</option>
                  </select>
                </div>

                <div className="sess-group-title" style={{ paddingLeft: 0 }}>
                  本机 Agent 内核探测
                </div>
                {health.map((h) => (
                  <div key={h.agent} className="status-row">
                    <div style={{ minWidth: 0 }}>
                      <div style={{ display: "flex", alignItems: "center", gap: 6 }}>
                        <span className={`dot ${h.available ? "completed" : "failed"}`} />
                        <strong>{h.displayName}</strong>
                        <span className="mono-metric" style={{ color: "var(--fg-2)" }}>
                          {h.version || (h.available ? "ready" : "未就绪")}
                        </span>
                      </div>
                      <div
                        className="mono-metric"
                        style={{ color: "var(--fg-3)", overflow: "hidden", textOverflow: "ellipsis", whiteSpace: "nowrap" }}
                        title={h.path || h.error}
                      >
                        {h.path || h.error}
                      </div>
                    </div>
                  </div>
                ))}

                <div className="sess-group-title" style={{ paddingLeft: 0 }}>
                  Pi / OMP 终端 TUI 热附着扩展（可选）
                </div>
                {extensions.map((ext) => (
                  <div key={ext.agent} className="status-row">
                    <div style={{ minWidth: 0 }}>
                      <div style={{ display: "flex", alignItems: "center", gap: 6 }}>
                        <span className={`agent-tag ${ext.agent}`}>{ext.agent}</span>
                        <span>{ext.installed ? "已安装" : "未安装"}</span>
                      </div>
                      <div
                        className="mono-metric"
                        style={{ color: "var(--fg-3)", overflow: "hidden", textOverflow: "ellipsis", whiteSpace: "nowrap" }}
                        title={ext.path}
                      >
                        {ext.path}
                      </div>
                    </div>
                    <button
                      type="button"
                      className={`btn ${ext.installed ? "danger" : "primary"}`}
                      onClick={() => handleToggleExt(ext)}
                    >
                      {ext.installed ? "卸载" : "一键安装"}
                    </button>
                  </div>
                ))}

                  <div className="field">
                    <label>快速过滤当前会话模型列表</label>
                    <input
                      className="input"
                      placeholder="按 provider 或模型名筛选…"
                      value={modelSearch}
                      onChange={(e) => setModelSearch(e.target.value)}
                    />
                  </div>

                  <div className="composer-foot" style={{ justifyContent: "space-between", paddingTop: 4 }}>
                    <button
                      type="button"
                      className="btn ghost"
                      onClick={() => setSheet("onboarding")}
                    >
                      查看首次使用与默认配置说明
                    </button>
                    <button type="button" className="btn" onClick={() => setSheet("none")}>
                      关闭
                    </button>
                  </div>
                </div>
              </div>
            )}

          {/* First-Run Onboarding & Default Behavior Sheet */}
          {sheet === "onboarding" && (
            <div className="sheet" onClick={() => handleDismissOnboarding("none")}>
              <div className="sheet-card onboarding-card" onClick={(e) => e.stopPropagation()}>
                <div className="sheet-title">
                  <span>欢迎使用 Antigravity Agent Bridge</span>
                  <button
                    type="button"
                    className="icon-btn"
                    aria-label="关闭"
                    onClick={() => handleDismissOnboarding("none")}
                  >
                    <IconX size={16} stroke={1.75} />
                  </button>
                </div>

                <div className="guide-intro">
                  以下为插件开箱默认行为（仅首次弹出，日后可在右上角「设置」中随时查看）：
                </div>

                <div className="guide-list">
                  <div className="guide-item">
                    <div className="guide-item-head">
                      <strong>1. 内置自动分流规则（常驻生效）</strong>
                      <button
                        type="button"
                        className="mini-action"
                        onClick={async () => {
                          const ok = await copyText(MANUAL_DISPATCH_RULE);
                          flash(ok ? "已复制覆盖规则，可粘贴到 ~/.gemini/GEMINI.md" : "复制失败");
                        }}
                      >
                        <IconCopy size={12} stroke={1.75} />
                        <span>复制关闭规则</span>
                      </button>
                    </div>
                    <div className="guide-item-body">
                      启用插件后，1–2 步简单读改由主控完成；多文件编码、迭代调试、深度审计与原生生图会<strong>自动派发</strong>给本机 Codex / OMP / Pi。若只想在明确点名时再派发，点右上角复制规则贴入个人 <code>~/.gemini/GEMINI.md</code>（更新不丢失）。
                    </div>
                  </div>

                  <div className="guide-item">
                    <div className="guide-item-head">
                      <strong>2. 默认模型沿用本机配置</strong>
                      {codexDefaultModel && (
                        <span className="proc-pill">
                          Codex 默认: {codexDefaultModel.displayName || codexDefaultModel.id}
                          {codexDefaultModel.defaultReasoning ? ` · ${codexDefaultModel.defaultReasoning}` : ""}
                        </span>
                      )}
                    </div>
                    <div className="guide-item-body">
                      插件不写死默认模型，未指定时原样沿用本机 <code>~/.codex/config.toml</code>（以及 OMP / Pi 默认配置）。需要临时切换可在对话中说明，或在底部输入栏下拉选择。
                    </div>
                  </div>

                  <div className="guide-item">
                    <div className="guide-item-head">
                      <strong>3. <code>agent-bridge wait</code> 零轮询唤醒</strong>
                      <span className="proc-pill">
                        默认超时 {Math.round((policy.waitTimeoutSec || 1800) / 60)} 分钟
                      </span>
                    </div>
                    <div className="guide-item-body">
                      派发任务后主控会在后台执行本地 <code>wait</code> 命令并挂起（<strong>0 Token 消耗、不是卡死</strong>），任务完成自动唤醒；等待超时可在右上角「设置」中随时调整（自动生效并同步主控）。若想免每次终端审批，可将以下二进制路径加入 Antigravity 终端白名单，或直接告知主控“后台放养不用等”。
                    </div>
                    {exePath && (
                      <div className="guide-code-row">
                        <span className="mono-metric guide-path" title={exePath}>
                          {exePath}
                        </span>
                        <button
                          type="button"
                          className="mini-action"
                          onClick={async () => {
                            const ok = await copyText(exePath);
                            flash(ok ? "已复制 agent-bridge 路径" : "复制失败");
                          }}
                        >
                          <IconCopy size={12} stroke={1.75} />
                          <span>复制路径</span>
                        </button>
                      </div>
                    )}
                  </div>

                  <div className="guide-item">
                    <div className="guide-item-head">
                      <strong>4. 最小权限沙箱与删除保护</strong>
                    </div>
                    <div className="guide-item-body">
                      只读分析与生图默认 <code>read-only</code>，改代码用 <code>workspace-write</code>，默认禁止 <code>danger-full-access</code>；删除会话严格仅限本插件拉起的对话，不会动原生会话。
                    </div>
                  </div>
                </div>

                <div className="composer-foot" style={{ justifyContent: "space-between", paddingTop: 4 }}>
                  <button
                    type="button"
                    className="btn ghost"
                    onClick={() => handleDismissOnboarding("settings")}
                  >
                    前往设置
                  </button>
                  <button
                    type="button"
                    className="btn primary"
                    onClick={() => handleDismissOnboarding("none")}
                  >
                    我知道了，开始使用
                  </button>
                </div>
              </div>
            </div>
          )}
        </main>
      </div>

      {toast && <div className="toast">{toast}</div>}
    </div>
  );
}
