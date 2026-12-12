// Antigravity Agent Bridge — Optional Hot-Attach Extension for __AGENT_KIND__
// Connects an active TUI session to the Antigravity Agent Bridge over local Named Pipe / Unix Socket.
// Silent when the bridge is not running; never interrupts normal interactive usage.

import net from "node:net";
import os from "node:os";
import path from "node:path";

const AGENT_KIND = "__AGENT_KIND__";
function defaultUnixPipe(): string {
  const uid = typeof process.getuid === "function" ? process.getuid() : os.userInfo().uid;
  return `/tmp/antigravity-agent-bridge-${uid}.sock`;
}

const DEFAULT_PIPE =
  process.platform === "win32"
    ? "\\\\.\\pipe\\antigravity-agent-bridge"
    : defaultUnixPipe();

function pipeEndpoint(): string {
  return process.env.AGENT_BRIDGE_PIPE || DEFAULT_PIPE;
}

function extractText(content: any): string {
  if (typeof content === "string") return content;
  if (!Array.isArray(content)) return "";
  return content
    .map((part: any) => {
      if (typeof part === "string") return part;
      if (part?.type === "text" && typeof part.text === "string") return part.text;
      return "";
    })
    .filter(Boolean)
    .join("");
}

export default function (pi: any) {
  let socket: net.Socket | null = null;
  let reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  let closed = false;
  let currentCtx: any = null;
  let activeTaskId = "";
  let lastAssistantText = "";
  let lineBuf = "";

  function sessionMeta() {
    const sm = currentCtx?.sessionManager;
    const sessionFile = typeof sm?.getSessionFile === "function" ? sm.getSessionFile() || "" : "";
    const sessionId =
      (typeof sm?.getSessionId === "function" ? sm.getSessionId() : "") ||
      path.basename(sessionFile, ".jsonl") ||
      `live-${process.pid}`;
    const cwd = currentCtx?.cwd || process.cwd();
    const model = currentCtx?.model?.id || "";
    return { sessionId, sessionFile, cwd, model };
  }

  function sendFrame(frame: Record<string, any>) {
    if (!socket || socket.destroyed || !socket.writable) return;
    try {
      socket.write(JSON.stringify(frame) + "\n");
    } catch {
      // ignore transient broken pipe
    }
  }

  function registerSession() {
    const meta = sessionMeta();
    sendFrame({
      type: "hot_register",
      agent: AGENT_KIND,
      sessionId: meta.sessionId,
      sessionFile: meta.sessionFile,
      cwd: meta.cwd,
      model: meta.model,
      title: `${AGENT_KIND.toUpperCase()} TUI (${path.basename(meta.cwd)})`,
    });
  }

  function handleFrame(msg: any) {
    if (!msg || typeof msg !== "object") return;
    if (msg.type === "hot_prompt") {
      activeTaskId = String(msg.taskId || "");
      lastAssistantText = "";
      const deliverAs = msg.deliverAs || "followUp";
      try {
        if (typeof pi.sendUserMessage === "function") {
          pi.sendUserMessage(String(msg.message || ""), { deliverAs });
        } else if (typeof pi.sendMessage === "function") {
          pi.sendMessage({ content: String(msg.message || ""), display: true }, { deliverAs });
        }
      } catch (err: any) {
        const meta = sessionMeta();
        sendFrame({
          type: "hot_done",
          agent: AGENT_KIND,
          sessionId: meta.sessionId,
          taskId: activeTaskId,
          error: String(err?.message || err),
        });
        activeTaskId = "";
      }
      return;
    }

    if (msg.type === "hot_control") {
      const action = String(msg.action || "");
      if (action === "abort" && typeof currentCtx?.abort === "function") {
        currentCtx.abort();
      } else if ((action === "steer" || action === "follow_up") && msg.message) {
        const deliverAs = action === "steer" ? "steer" : "followUp";
        if (typeof pi.sendUserMessage === "function") {
          pi.sendUserMessage(String(msg.message), { deliverAs });
        }
      } else if (action === "set_model") {
        if (msg.model && typeof pi.setModel === "function" && typeof currentCtx?.modelRegistry?.find === "function") {
          const raw = String(msg.model);
          const slash = raw.indexOf("/");
          const found =
            slash > 0
              ? currentCtx.modelRegistry.find(raw.slice(0, slash), raw.slice(slash + 1))
              : undefined;
          if (found) {
            void Promise.resolve(pi.setModel(found)).catch(() => {});
          }
        }
        if (msg.reasoning && typeof pi.setThinkingLevel === "function") {
          try {
            pi.setThinkingLevel(String(msg.reasoning));
          } catch {
            // ignore unsupported level
          }
        }
      }
    }
  }

  function scheduleReconnect() {
    if (closed || reconnectTimer) return;
    reconnectTimer = setTimeout(() => {
      reconnectTimer = null;
      connect();
    }, 3000);
    if (typeof (reconnectTimer as any).unref === "function") {
      (reconnectTimer as any).unref();
    }
  }

  function connect() {
    if (closed || socket) return;
    const sock = net.createConnection(pipeEndpoint());
    sock.setEncoding("utf8");
    socket = sock;
    lineBuf = "";

    sock.on("connect", () => {
      registerSession();
    });

    sock.on("data", (chunk) => {
      lineBuf += typeof chunk === "string" ? chunk : chunk.toString("utf8");
      let idx = lineBuf.indexOf("\n");
      while (idx >= 0) {
        const raw = lineBuf.slice(0, idx).trim();
        lineBuf = lineBuf.slice(idx + 1);
        if (raw) {
          try {
            handleFrame(JSON.parse(raw));
          } catch {
            // ignore malformed frame
          }
        }
        idx = lineBuf.indexOf("\n");
      }
    });

    sock.on("error", () => {
      // silent retry when Antigravity bridge is offline
    });

    sock.on("close", () => {
      if (socket === sock) socket = null;
      scheduleReconnect();
    });
  }

  pi.on("session_start", async (_event: any, ctx: any) => {
    // Only attach interactive TUI sessions; never let managed RPC/print/json runs register as hot TUI sessions.
    if (ctx?.mode && ctx.mode !== "tui") return;
    currentCtx = ctx;
    closed = false;
    if (socket && !socket.destroyed) {
      registerSession();
    } else {
      connect();
    }
  });

  pi.on("message_update", async (event: any) => {
    if (!activeTaskId) return;
    const ev = event?.assistantMessageEvent || event;
    const evType = String(ev?.type || "");
    const delta = typeof ev?.delta === "string" ? ev.delta : "";
    if (!delta) return;
    let kind: "delta" | "thinking" | "" = "";
    if (!evType || evType === "text_delta") {
      kind = "delta";
    } else if (evType === "thinking_delta" || evType.includes("thinking")) {
      kind = "thinking";
    }
    if (!kind) return;
    if (kind === "delta") lastAssistantText += delta;
    const meta = sessionMeta();
    sendFrame({
      type: "hot_event",
      agent: AGENT_KIND,
      sessionId: meta.sessionId,
      taskId: activeTaskId,
      kind,
      role: "assistant",
      text: delta,
    });
  });

  pi.on("tool_execution_start", async (event: any) => {
    if (!activeTaskId) return;
    const meta = sessionMeta();
    sendFrame({
      type: "hot_event",
      agent: AGENT_KIND,
      sessionId: meta.sessionId,
      taskId: activeTaskId,
      kind: "tool_start",
      toolName: String(event?.toolName || event?.name || "tool"),
      toolCallId: String(event?.toolCallId || ""),
    });
  });

  pi.on("tool_execution_end", async (event: any) => {
    if (!activeTaskId) return;
    const meta = sessionMeta();
    sendFrame({
      type: "hot_event",
      agent: AGENT_KIND,
      sessionId: meta.sessionId,
      taskId: activeTaskId,
      kind: "tool_end",
      toolName: String(event?.toolName || event?.name || "tool"),
      toolCallId: String(event?.toolCallId || ""),
      isError: Boolean(event?.isError),
    });
  });

  function extractFinalAssistant(messages: any): string {
    if (!Array.isArray(messages)) return "";
    for (let i = messages.length - 1; i >= 0; i--) {
      if (messages[i]?.role === "assistant") {
        const t = extractText(messages[i].content);
        if (t) return t;
      }
    }
    return "";
  }

  function finishHotTask(finalText: string, errMsg = "") {
    if (!activeTaskId) return;
    const meta = sessionMeta();
    sendFrame({
      type: "hot_done",
      agent: AGENT_KIND,
      sessionId: meta.sessionId,
      taskId: activeTaskId,
      text: finalText,
      ...(errMsg ? { error: errMsg } : {}),
    });
    activeTaskId = "";
    lastAssistantText = "";
  }

  pi.on("agent_end", async (event: any) => {
    if (!activeTaskId) return;
    const extracted = extractFinalAssistant(event?.messages);
    if (extracted) lastAssistantText = extracted;
    if (AGENT_KIND !== "pi") {
      finishHotTask(lastAssistantText);
    }
  });

  pi.on("agent_settled", async (event: any) => {
    if (!activeTaskId) return;
    finishHotTask(lastAssistantText, event?.aborted ? "aborted" : "");
  });

  pi.on("session_shutdown", async () => {
    closed = true;
    if (reconnectTimer) {
      clearTimeout(reconnectTimer);
      reconnectTimer = null;
    }
    if (socket) {
      socket.destroy();
      socket = null;
    }
  });
}
