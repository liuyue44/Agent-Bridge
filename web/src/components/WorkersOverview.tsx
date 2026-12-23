import React, { useEffect, useState } from "react";
import {
  IconCopy,
  IconGitBranch,
  IconMessage,
  IconPlayerStop,
  IconPlus,
  IconSend,
  IconTrash,
} from "@tabler/icons-react";
import type { AgentKind, ResourcePolicy, SessionInfo, TaskRecord } from "../types";

function WaitWarning({ createdAt }: { createdAt: string }) {
  const deadline = Date.parse(createdAt) + 8000;
  const [visible, setVisible] = useState(() => Date.now() >= deadline);
  useEffect(() => {
    if (visible) return;
    const timer = setTimeout(() => setVisible(true), deadline - Date.now());
    return () => clearTimeout(timer);
  }, [deadline, visible]);
  return visible ? (
    <div className="task-notice wait-warning" role="status">主控未挂 wait · 完成后不会自动唤醒</div>
  ) : null;
}

export function TaskNotice({ task, canMessageHost }: { task?: TaskRecord; canMessageHost: boolean }) {
  if (task?.dispatchedBy !== "mcp") return null;
  if (task.status === "running" && !task.waitAttached) {
    return <WaitWarning key={task.id} createdAt={task.createdAt} />;
  }
  if ((task.status === "completed" || task.status === "failed") && !task.resultDelivered) {
    return (
      <div className="task-notice" role="status">
        主控未接取结果{canMessageHost && " · 可点「回传」发给 Gemini"}
      </div>
    );
  }
  return null;
}

interface WorkersOverviewProps {
  sessions: SessionInfo[];
  tasks: TaskRecord[];
  policy: ResourcePolicy;
  filterAgent: "all" | AgentKind;
  canMessageHost: boolean;
  onFocusSession: (sessionKey: string) => void;
  onCopySessionId: (sessionId: string) => void;
  onOpenSubagent: (agent: AgentKind, subId: string, parentTitle: string) => void;
  onAbortSession: (s: SessionInfo) => void;
  onCloseSessionProc: (s: SessionInfo) => void;
  onDeleteSession: (s: SessionInfo) => Promise<void> | void;
  onDeleteBatch: (selected: SessionInfo[]) => Promise<void> | void;
  onAbortAll: () => void;
  onBatchSendToGemini: (selected: SessionInfo[]) => void;
  onNewTask: () => void;
  shortLabel: (s: SessionInfo) => string;
}

function formatDuration(startedAt?: string, nowMs = Date.now()): string {
  if (!startedAt) return "";
  const sec = Math.max(0, Math.floor((nowMs - new Date(startedAt).getTime()) / 1000));
  const m = Math.floor(sec / 60);
  const s = sec % 60;
  return m > 0 ? `${m}m ${String(s).padStart(2, "0")}s` : `${s}s`;
}

export function WorkersOverview({
  sessions,
  tasks,
  policy,
  filterAgent,
  canMessageHost,
  onFocusSession,
  onCopySessionId,
  onOpenSubagent,
  onAbortSession,
  onCloseSessionProc,
  onDeleteSession,
  onDeleteBatch,
  onAbortAll,
  onBatchSendToGemini,
  onNewTask,
  shortLabel,
}: WorkersOverviewProps) {
  const [selectedKeys, setSelectedKeys] = useState<Record<string, boolean>>({});
  const [confirmDeleteKey, setConfirmDeleteKey] = useState<string>("");
  const [confirmBatchDelete, setConfirmBatchDelete] = useState(false);
  const [nowMs, setNowMs] = useState(() => Date.now());

  const visible = sessions.filter((s) => {
    if (filterAgent !== "all" && s.agent !== filterAgent) return false;
    return (
      s.status === "running" ||
      s.status === "queued" ||
      s.mode === "managed" ||
      s.mode === "hot" ||
      (s.memoryMb || 0) > 0 ||
      tasks.some((t) => t.sessionKey === s.key)
    );
  });

  const running = visible.filter((s) => s.status === "running" || s.status === "queued");
  const idleOrDone = visible.filter((s) => s.status !== "running" && s.status !== "queued");

  useEffect(() => {
    if (running.length === 0) return;
    const id = setInterval(() => setNowMs(Date.now()), 1000);
    return () => clearInterval(id);
  }, [running.length]);

  useEffect(() => {
    if (!confirmDeleteKey) return;
    const t = setTimeout(() => setConfirmDeleteKey(""), 4000);
    return () => clearTimeout(t);
  }, [confirmDeleteKey]);

  useEffect(() => {
    if (!confirmBatchDelete) return;
    const t = setTimeout(() => setConfirmBatchDelete(false), 4000);
    return () => clearTimeout(t);
  }, [confirmBatchDelete]);

  const totalMemMB = visible.reduce((acc, s) => acc + (s.memoryMb || 0), 0);
  const totalProcs = visible.reduce((acc, s) => acc + (s.activeProcs || 0), 0);
  const checkedSessions = visible.filter((s) => selectedKeys[s.key]);
  const deletableChecked = checkedSessions.filter((s) => s.pluginOwned);

  const toggleCheck = (key: string) => {
    setConfirmBatchDelete(false);
    setSelectedKeys((prev) => ({ ...prev, [key]: !prev[key] }));
  };

  const renderCard = (s: SessionInfo) => {
    const latestTask = tasks.find((t) => t.sessionKey === s.key);
    const mem = s.memoryMb || 0;
    const refCap = s.memoryLimitMb || policy.hardLimitMb || policy.softWarnMb || 1536;
    const ratio = refCap > 0 ? Math.min(100, Math.round((mem / refCap) * 100)) : 0;
    const isWarn =
      (policy.softWarnMb > 0 && mem >= policy.softWarnMb) ||
      (refCap > 0 && ratio >= 80);
    const hasSubProcs = (s.activeProcs || 0) > 1;
    const subList = s.subagents || [];

    return (
      <div key={s.key} className={`worker-card ${s.status === "running" ? "is-running" : ""}`}>
        <div className="worker-head">
          <label className="worker-check-wrap" title="勾选以汇总回传">
            <input
              type="checkbox"
              checked={Boolean(selectedKeys[s.key])}
              onChange={() => toggleCheck(s.key)}
            />
          </label>
          <span className={`dot ${s.status || "completed"}`} />
          <span className={`agent-tag ${s.agent}`}>{s.agent}</span>
          {s.mode === "hot" && <span className="agent-tag hot">HOT</span>}
          <span className="worker-title" title={shortLabel(s)}>
            {shortLabel(s)}
          </span>
          {s.status === "running" && (
            <span className="mono-metric">{formatDuration(s.startedAt, nowMs)}</span>
          )}
        </div>

        <div className="worker-activity">
          <span>
            {s.lastActivity ||
              (latestTask?.status === "failed"
                ? `异常: ${latestTask.error || "failed"}`
                : latestTask?.result
                ? latestTask.result.slice(0, 96)
                : s.cwd || s.sessionId.slice(0, 16))}
          </span>
        </div>

        <TaskNotice task={latestTask} canMessageHost={canMessageHost} />

        {(mem > 0 || (s.activeProcs || 0) > 0 || (s.memoryLimitMb || 0) > 0) && (
          <div className="mem-row">
            <div className="mem-bar-track">
              <div
                className={`mem-bar-fill ${isWarn ? "warn" : ""}`}
                style={{ width: `${Math.max(mem > 0 ? 4 : 0, ratio)}%` }}
              />
            </div>
            <span className={`mono-metric ${isWarn ? "text-warn" : ""}`}>
              {mem.toFixed(0)} MB
              {s.memoryLimitMb
                ? ` / ${s.memoryLimitMb} MB 硬限`
                : policy.softWarnMb > 0
                ? ` / ${policy.softWarnMb} MB`
                : ""}
            </span>
            {hasSubProcs && <span className="proc-pill">{s.activeProcs} 进程</span>}
          </div>
        )}

        {subList.length > 0 && (
          <details className="subagent-tree">
            <summary>
              <IconGitBranch size={14} stroke={1.75} />
              <span>嵌套子代理 ({subList.length})</span>
            </summary>
            <div className="subagent-list">
              {subList.slice(0, 8).map((sub) => (
                <button
                  key={sub.id}
                  type="button"
                  className="subagent-item"
                  onClick={() => onOpenSubagent(s.agent, sub.id, shortLabel(s))}
                >
                  <span className={`dot ${sub.status || "completed"}`} />
                  <span className="subagent-role">{sub.role || "subagent"}</span>
                  <span className="subagent-title">{sub.title || sub.id.slice(0, 12)}</span>
                </button>
              ))}
            </div>
          </details>
        )}

        <div className="worker-actions">
          <button type="button" className="btn" onClick={() => onFocusSession(s.key)}>
            <IconMessage size={14} stroke={1.75} />
            <span>查看</span>
          </button>
          <button
            type="button"
            className="btn ghost"
            onClick={() => onCopySessionId(s.sessionId)}
            title={`复制完整 ID: ${s.sessionId}`}
          >
            <IconCopy size={14} stroke={1.75} />
            <span>复制 ID</span>
          </button>
          {s.status === "running" && (
            <button type="button" className="btn danger" onClick={() => onAbortSession(s)}>
              <IconPlayerStop size={14} stroke={1.75} />
              <span>中止</span>
            </button>
          )}
          {s.status !== "running" && s.mode === "managed" && s.agent !== "codex" && (s.activeProcs || 0) > 0 && (
            <button type="button" className="btn" onClick={() => onCloseSessionProc(s)}>
              <IconTrash size={14} stroke={1.75} />
              <span>释放进程</span>
            </button>
          )}
          {canMessageHost && latestTask && (
            <button type="button" className="btn ghost" onClick={() => onBatchSendToGemini([s])}>
              <IconSend size={14} stroke={1.75} />
              <span>回传</span>
            </button>
          )}
          {s.pluginOwned && (
            confirmDeleteKey === s.key ? (
              <button
                type="button"
                className="btn danger"
                style={{ marginLeft: "auto" }}
                onClick={async () => {
                  setConfirmDeleteKey("");
                  setSelectedKeys((prev) => {
                    const next = { ...prev };
                    delete next[s.key];
                    return next;
                  });
                  await onDeleteSession(s);
                }}
              >
                <IconTrash size={14} stroke={1.9} />
                <span>确认删除?</span>
              </button>
            ) : (
              <button
                type="button"
                className="btn ghost danger-ghost"
                style={{ marginLeft: "auto" }}
                title="永久删除该插件拉起的对话"
                onClick={() => setConfirmDeleteKey(s.key)}
              >
                <IconTrash size={14} stroke={1.75} />
                <span>删除</span>
              </button>
            )
          )}
        </div>
      </div>
    );
  };

  return (
    <div className="workers-view">
      <div className="telemetry-strip">
        <div className="metric-box">
          <span className="metric-label">进行中</span>
          <span className="metric-val mono-metric">{running.length}</span>
        </div>
        <div className="metric-box">
          <span className="metric-label">活跃树内存</span>
          <span className="metric-val mono-metric">{totalMemMB.toFixed(0)} MB</span>
        </div>
        <div className="metric-box">
          <span className="metric-label">子进程数</span>
          <span className="metric-val mono-metric">{totalProcs}</span>
        </div>
      </div>

      <div className="workers-toolbar">
        <button type="button" className="btn primary" onClick={onNewTask}>
          <IconPlus size={14} stroke={2} />
          <span>并发派发</span>
        </button>
        {running.length > 0 && (
          <button type="button" className="btn danger" onClick={onAbortAll}>
            <IconPlayerStop size={14} stroke={1.75} />
            <span>全部中止 ({running.length})</span>
          </button>
        )}
        {canMessageHost && checkedSessions.length > 0 && (
          <button
            type="button"
            className="btn"
            onClick={() => {
              onBatchSendToGemini(checkedSessions);
              setSelectedKeys({});
            }}
          >
            <IconSend size={14} stroke={1.75} />
            <span>汇总回传 ({checkedSessions.length})</span>
          </button>
        )}
        {deletableChecked.length > 0 && (
          confirmBatchDelete ? (
            <>
              <button
                type="button"
                className="btn danger"
                onClick={async () => {
                  setConfirmBatchDelete(false);
                  const targets = [...deletableChecked];
                  setSelectedKeys({});
                  await onDeleteBatch(targets);
                }}
              >
                <IconTrash size={14} stroke={1.9} />
                <span>确认删除 ({deletableChecked.length})?</span>
              </button>
              <button
                type="button"
                className="btn ghost"
                onClick={() => setConfirmBatchDelete(false)}
              >
                取消
              </button>
            </>
          ) : (
            <button
              type="button"
              className="btn danger"
              title="仅删除所选中由本插件拉起的对话"
              onClick={() => setConfirmBatchDelete(true)}
            >
              <IconTrash size={14} stroke={1.75} />
              <span>删除选中 ({deletableChecked.length})</span>
            </button>
          )
        )}
      </div>

      {visible.length === 0 ? (
        <div className="empty-state">
          <strong>当前无运行中子代理</strong>
          <div>点击「并发派发」同时运行多个 Codex / OMP / Pi 任务，或在顶栏打开「会话」预览并续聊历史对话。</div>
        </div>
      ) : (
        <div className="workers-scroll">
          {running.length > 0 && (
            <>
              <div className="sess-group-title">正在运行 ({running.length})</div>
              {running.map(renderCard)}
            </>
          )}
          {idleOrDone.length > 0 && (
            <>
              <div className="sess-group-title">最近托管 / 已完成 ({idleOrDone.length})</div>
              {idleOrDone.map(renderCard)}
            </>
          )}
        </div>
      )}
    </div>
  );
}
