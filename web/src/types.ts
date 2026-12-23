export type AgentKind = "codex" | "omp" | "pi";
export type SessionMode = "managed" | "hot" | "history";
export type TaskStatus = "queued" | "running" | "completed" | "failed" | "aborted";

export interface ResourcePolicy {
  softWarnMb: number;
  hardLimitMb: number;
  idleTimeoutSec?: number;
  waitTimeoutSec?: number;
  waitMaxResultChars?: number;
  reuseWindowSec?: number;
  renderMaxKb?: number;
}

export interface SubagentInfo {
  id: string;
  parentId: string;
  role?: string;
  title?: string;
  status: TaskStatus;
  updatedAt?: string;
}

export interface SessionInfo {
  key: string;
  agent: AgentKind;
  sessionId: string;
  alias?: string;
  title?: string;
  mode: SessionMode;
  status: TaskStatus;
  cwd?: string;
  model?: string;
  thinking?: string;
  sandbox?: string;
  sessionFile?: string;
  source?: string;
  originator?: string;
  pluginOwned?: boolean;
  activeTaskId?: string;
  lastActivity?: string;
  lastEventAt?: string;
  liveStatus?: string;
  startedAt?: string;
  memoryMb?: number;
  peakMemoryMb?: number;
  memoryLimitMb?: number;
  activeProcs?: number;
  subagents?: SubagentInfo[];
  updatedAt: string;
}

export interface TaskRecord {
  id: string;
  dispatchedBy?: "mcp" | "ui";
  waitAttached?: boolean;
  resultDelivered?: boolean;
  agent: AgentKind;
  sessionKey: string;
  sessionId: string;
  alias?: string;
  mode: SessionMode;
  prompt: string;
  model?: string;
  reasoning?: string;
  sandbox?: string;
  cwd?: string;
  status: TaskStatus;
  lastActivity?: string;
  lastEventAt?: string;
  result?: string;
  generatedImages?: string[];
  reusedSession?: boolean;
  autoReused?: boolean;
  error?: string;
  createdAt: string;
  updatedAt: string;
  finishedAt?: string;
}

export interface ModelInfo {
  agent: AgentKind;
  provider?: string;
  id: string;
  selector: string;
  displayName?: string;
  contextWindow?: number;
  reasoningLevels?: string[];
  defaultReasoning?: string;
  isDefault?: boolean;
}

export interface BridgeEvent {
  seq: number;
  timestamp: string;
  kind:
    | "session_update"
    | "task_started"
    | "delta"
    | "thinking"
    | "tool_start"
    | "tool_output"
    | "tool_end"
    | "message"
    | "task_done"
    | "task_error"
    | "task_delivered"
    | "status";
  agent: AgentKind;
  sessionKey?: string;
  sessionId?: string;
  taskId?: string;
  role?: string;
  text?: string;
  toolName?: string;
  toolAction?: string;
  toolCallId?: string;
  command?: string;
  output?: string;
  exitCode?: number;
  durationMs?: number;
  images?: string[];
  isError?: boolean;
}

export interface AgentHealth {
  agent: AgentKind;
  displayName: string;
  available: boolean;
  version?: string;
  path?: string;
  error?: string;
}

export interface ExtStatus {
  agent: AgentKind;
  installed: boolean;
  path: string;
}

export interface UpdateStatus {
  repo: string;
  currentVersion: string;
  latestVersion?: string;
  hasUpdate: boolean;
  releaseUrl?: string;
  assetName?: string;
  publishedAt?: string;
  notes?: string;
  appliedVersion?: string;
  restartRequired?: boolean;
  checkedAt?: string;
  error?: string;
}

export interface HistoryMessage {
  role: "user" | "assistant" | "thinking" | "tool";
  text: string;
  toolName?: string;
  toolAction?: string;
  command?: string;
  output?: string;
  isError?: boolean;
  timestamp?: string;
}

export interface SnapshotPayload {
  instanceId?: string;
  focusSessionKey?: string;
  seq?: number;
  cursor?: number;
  stateVersion?: number;
  sessions?: SessionInfo[];
  tasks?: TaskRecord[];
  policy?: ResourcePolicy;
  models?: Partial<Record<AgentKind, ModelInfo[]>>;
  health?: AgentHealth[];
  extensions?: ExtStatus[];
  update?: UpdateStatus;
  exePath?: string;
  onboardingSeen?: boolean;
}
