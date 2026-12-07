import React, { useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import {
  IconArrowUp,
  IconBrain,
  IconCheck,
  IconChevronDown,
  IconCornerDownRight,
  IconLock,
  IconPlayerStop,
  IconSearch,
  IconShield,
} from "@tabler/icons-react";
import type { AgentKind, ModelInfo } from "../types";

const IS_MAC =
  typeof navigator !== "undefined" &&
  /Mac|iPhone|iPad|iPod/i.test(navigator.platform || navigator.userAgent);
const SEND_SHORTCUT = IS_MAC ? "⌘+Enter" : "Ctrl+Enter";

export type SandboxMode = "read-only" | "workspace-write";
export type DeliverMode = "" | "steer" | "followUp";

interface ComposerProps {
  agent: AgentKind;
  sessionLabel: string;
  isRunning: boolean;
  busy: boolean;
  draft: string;
  onDraftChange: (value: string) => void;
  models: ModelInfo[];
  selectedModel: string;
  onSelectModel: (value: string) => void;
  efforts: string[];
  selectedEffort: string;
  onSelectEffort: (value: string) => void;
  sandbox: SandboxMode;
  onSelectSandbox: (value: SandboxMode) => void;
  deliverMode: DeliverMode;
  onSelectDeliverMode: (value: DeliverMode) => void;
  onSend: () => void;
  onAbort: () => void;
}

type OpenMenu = "none" | "model" | "effort" | "sandbox" | "deliver";

const EFFORT_LABELS: Record<string, { label: string; desc?: string }> = {
  off: { label: "Off", desc: "关闭思考" },
  minimal: { label: "Minimal", desc: "极简思考" },
  low: { label: "Low", desc: "轻量快速" },
  medium: { label: "Medium", desc: "均衡模式" },
  high: { label: "High", desc: "深度推理" },
  xhigh: { label: "XHigh", desc: "超高深度" },
  max: { label: "Max", desc: "最高强度" },
  ultra: { label: "Ultra", desc: "极限推理" },
  persistent: { label: "Persistent", desc: "持久深度" },
  auto: { label: "Auto", desc: "自动调节" },
};

function formatEffort(lv: string): string {
  return EFFORT_LABELS[lv.toLowerCase()]?.label || lv;
}

function formatEffortDesc(lv: string): string | undefined {
  return EFFORT_LABELS[lv.toLowerCase()]?.desc;
}

function formatCtx(ctx?: number): string {
  if (!ctx || ctx <= 0) return "";
  if (ctx >= 1000000) return `${(ctx / 1000000).toFixed(ctx % 1000000 === 0 ? 0 : 1)}M`;
  if (ctx >= 1000) return `${Math.round(ctx / 1000)}k`;
  return String(ctx);
}

export function Composer({
  agent,
  sessionLabel,
  isRunning,
  busy,
  draft,
  onDraftChange,
  models,
  selectedModel,
  onSelectModel,
  efforts,
  selectedEffort,
  onSelectEffort,
  sandbox,
  onSelectSandbox,
  deliverMode,
  onSelectDeliverMode,
  onSend,
  onAbort,
}: ComposerProps) {
  const [openMenu, setOpenMenu] = useState<OpenMenu>("none");
  const [menuAlignRight, setMenuAlignRight] = useState(false);
  const [query, setQuery] = useState("");

  const rootRef = useRef<HTMLDivElement>(null);
  const textareaRef = useRef<HTMLTextAreaElement>(null);
  const searchRef = useRef<HTMLInputElement>(null);

  // Auto-resize textarea cleanly between 42px and 168px
  useLayoutEffect(() => {
    const el = textareaRef.current;
    if (!el) return;
    el.style.height = "0px";
    const next = Math.max(42, Math.min(el.scrollHeight, 168));
    el.style.height = `${next}px`;
  }, [draft]);

  // Close popover on outside pointerdown or Escape
  useEffect(() => {
    if (openMenu === "none") return;
    const onPointerDown = (e: PointerEvent) => {
      if (rootRef.current && !rootRef.current.contains(e.target as Node)) {
        setOpenMenu("none");
      }
    };
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault();
        setOpenMenu("none");
        textareaRef.current?.focus();
      }
    };
    document.addEventListener("pointerdown", onPointerDown);
    document.addEventListener("keydown", onKeyDown);
    return () => {
      document.removeEventListener("pointerdown", onPointerDown);
      document.removeEventListener("keydown", onKeyDown);
    };
  }, [openMenu]);

  useEffect(() => {
    if (openMenu === "model") {
      setQuery("");
      requestAnimationFrame(() => searchRef.current?.focus());
    }
  }, [openMenu]);

  const defaultModel = useMemo(() => models.find((m) => m.isDefault), [models]);

  const activeModelObj = useMemo(() => {
    if (!selectedModel) return defaultModel;
    return models.find((m) => m.selector === selectedModel || m.id === selectedModel);
  }, [models, selectedModel, defaultModel]);

  const modelTriggerLabel = useMemo(() => {
    if (selectedModel) {
      return activeModelObj?.displayName || activeModelObj?.id || selectedModel;
    }
    if (defaultModel) {
      return defaultModel.displayName || defaultModel.id;
    }
    return "默认模型";
  }, [selectedModel, activeModelObj, defaultModel]);

  const effectiveDefaultEffort = activeModelObj?.defaultReasoning || defaultModel?.defaultReasoning || "";

  const effortTriggerLabel = useMemo(() => {
    if (selectedEffort) return formatEffort(selectedEffort);
    if (effectiveDefaultEffort) return formatEffort(effectiveDefaultEffort);
    return "默认思考";
  }, [selectedEffort, effectiveDefaultEffort]);

  const filteredModels = useMemo(() => {
    const q = query.trim().toLowerCase();
    if (!q) return models;
    return models.filter(
      (m) =>
        m.selector.toLowerCase().includes(q) ||
        (m.displayName || "").toLowerCase().includes(q) ||
        (m.provider || "").toLowerCase().includes(q)
    );
  }, [models, query]);

  const toggleMenu = (target: OpenMenu, btnEl: HTMLButtonElement | null, menuMinWidth: number) => {
    if (openMenu === target) {
      setOpenMenu("none");
      return;
    }
    if (btnEl && rootRef.current) {
      const btnRect = btnEl.getBoundingClientRect();
      const rootRect = rootRef.current.getBoundingClientRect();
      setMenuAlignRight(rootRect.right - btnRect.left < menuMinWidth + 12);
    } else {
      setMenuAlignRight(false);
    }
    setOpenMenu(target);
  };

  const canSend = !busy && draft.trim().length > 0;
  const showStopButton = isRunning && draft.trim().length === 0;

  return (
    <div className="composer" ref={rootRef}>
      {/* Unified VS Code Codex-style Composer Card */}
      <div className="composer-card">
        <textarea
          ref={textareaRef}
          className="composer-input"
          rows={1}
          placeholder={`向 ${sessionLabel} 发送指令…`}
          value={draft}
          onChange={(e) => onDraftChange(e.target.value)}
          onKeyDown={(e) => {
            if ((e.ctrlKey || e.metaKey) && e.key === "Enter") {
              e.preventDefault();
              if (canSend) onSend();
            }
          }}
        />

        {/* Inside-Bottom Inline Bar: Model + Effort on left, Circular Send/Stop on right */}
        <div className="composer-inner-bar">
          <div className="composer-inline-controls">
            {/* Model Picker */}
            <div className="picker-wrap">
              <button
                type="button"
                className={`picker-trigger ${openMenu === "model" ? "open" : ""}`}
                aria-haspopup="listbox"
                aria-expanded={openMenu === "model"}
                title={selectedModel ? `当前模型: ${modelTriggerLabel}` : `默认模型: ${modelTriggerLabel}`}
                onClick={(e) => toggleMenu("model", e.currentTarget, 240)}
              >
                <span className="picker-label picker-label-model">{modelTriggerLabel}</span>
                <IconChevronDown size={12} stroke={2} className="picker-caret" />
              </button>

              {openMenu === "model" && (
                <div
                  className={`composer-popover composer-popover-wide ${menuAlignRight ? "align-right" : ""}`}
                  role="listbox"
                  aria-label="选择模型"
                >
                  <div className="popover-head">选择模型</div>
                  {models.length >= 6 && (
                    <div className="popover-search">
                      <IconSearch size={13} stroke={1.8} />
                      <input
                        ref={searchRef}
                        type="text"
                        placeholder="搜索模型或提供方…"
                        value={query}
                        onChange={(e) => setQuery(e.target.value)}
                      />
                    </div>
                  )}
                  <div className="popover-list">
                    <button
                      type="button"
                      role="option"
                      aria-selected={selectedModel === ""}
                      className={`popover-item ${selectedModel === "" ? "selected" : ""}`}
                      onClick={() => {
                        onSelectModel("");
                        setOpenMenu("none");
                      }}
                    >
                      <div className="popover-item-main">
                        <span className="popover-item-title">沿用默认</span>
                        {defaultModel && (
                          <span className="popover-item-sub">
                            {defaultModel.displayName || defaultModel.id}
                          </span>
                        )}
                      </div>
                      {selectedModel === "" && <IconCheck size={14} stroke={2.2} className="popover-check" />}
                    </button>

                    {filteredModels.map((m) => {
                      const isSel = selectedModel === m.selector;
                      const ctxLabel = formatCtx(m.contextWindow);
                      return (
                        <button
                          key={m.selector}
                          type="button"
                          role="option"
                          aria-selected={isSel}
                          className={`popover-item ${isSel ? "selected" : ""}`}
                          onClick={() => {
                            onSelectModel(m.selector);
                            setOpenMenu("none");
                          }}
                        >
                          <div className="popover-item-main">
                            <span className="popover-item-title">{m.displayName || m.id}</span>
                            {(m.provider || ctxLabel || m.isDefault) && (
                              <span className="popover-item-sub">
                                {[m.provider, ctxLabel, m.isDefault ? "默认" : ""].filter(Boolean).join(" · ")}
                              </span>
                            )}
                          </div>
                          {isSel && <IconCheck size={14} stroke={2.2} className="popover-check" />}
                        </button>
                      );
                    })}

                    {selectedModel && !models.some((m) => m.selector === selectedModel) && (
                      <button
                        type="button"
                        role="option"
                        aria-selected={true}
                        className="popover-item selected"
                        onClick={() => setOpenMenu("none")}
                      >
                        <div className="popover-item-main">
                          <span className="popover-item-title">{selectedModel}</span>
                        </div>
                        <IconCheck size={14} stroke={2.2} className="popover-check" />
                      </button>
                    )}

                    {filteredModels.length === 0 && query.trim() !== "" && (
                      <div className="popover-empty">无匹配模型</div>
                    )}
                  </div>
                </div>
              )}
            </div>

            {/* Reasoning Effort Picker */}
            <div className="picker-wrap">
              <button
                type="button"
                className={`picker-trigger ${openMenu === "effort" ? "open" : ""}`}
                aria-haspopup="listbox"
                aria-expanded={openMenu === "effort"}
                title={`推理强度: ${effortTriggerLabel}`}
                onClick={(e) => toggleMenu("effort", e.currentTarget, 176)}
              >
                <IconBrain size={13} stroke={1.8} className="picker-icon" />
                <span className="picker-label">{effortTriggerLabel}</span>
                <IconChevronDown size={12} stroke={2} className="picker-caret" />
              </button>

              {openMenu === "effort" && (
                <div
                  className={`composer-popover ${menuAlignRight ? "align-right" : ""}`}
                  role="listbox"
                  aria-label="选择推理强度"
                >
                  <div className="popover-head">推理强度</div>
                  <div className="popover-list">
                    <button
                      type="button"
                      role="option"
                      aria-selected={selectedEffort === ""}
                      className={`popover-item ${selectedEffort === "" ? "selected" : ""}`}
                      onClick={() => {
                        onSelectEffort("");
                        setOpenMenu("none");
                      }}
                    >
                      <div className="popover-item-main">
                        <span className="popover-item-title">沿用默认</span>
                        {effectiveDefaultEffort && (
                          <span className="popover-item-sub">{formatEffort(effectiveDefaultEffort)}</span>
                        )}
                      </div>
                      {selectedEffort === "" && <IconCheck size={14} stroke={2.2} className="popover-check" />}
                    </button>

                    {efforts.map((lv) => {
                      const isSel = selectedEffort === lv;
                      const desc = formatEffortDesc(lv);
                      return (
                        <button
                          key={lv}
                          type="button"
                          role="option"
                          aria-selected={isSel}
                          className={`popover-item ${isSel ? "selected" : ""}`}
                          onClick={() => {
                            onSelectEffort(lv);
                            setOpenMenu("none");
                          }}
                        >
                          <div className="popover-item-main">
                            <span className="popover-item-title">{formatEffort(lv)}</span>
                            {desc && <span className="popover-item-sub">{desc}</span>}
                          </div>
                          {isSel && <IconCheck size={14} stroke={2.2} className="popover-check" />}
                        </button>
                      );
                    })}
                  </div>
                </div>
              )}
            </div>
          </div>

          {/* Right Circular Action Button (Stop when running & empty, else Send ArrowUp) */}
          {showStopButton ? (
            <button
              type="button"
              className="composer-action-btn stop"
              aria-label="中止当前任务"
              title="中止当前任务"
              onClick={onAbort}
            >
              <IconPlayerStop size={14} stroke={2.2} />
            </button>
          ) : (
            <button
              type="button"
              className={`composer-action-btn send ${canSend ? "ready" : ""}`}
              disabled={!canSend}
              aria-label="发送指令"
              title={`发送指令 (${SEND_SHORTCUT})`}
              onClick={onSend}
            >
              <IconArrowUp size={16} stroke={2.3} />
            </button>
          )}
        </div>
      </div>

      {/* Outside-Bottom Context Strip (VS Code Codex permission bar + shortcut hint) */}
      <div className="composer-subbar">
        <div className="composer-subbar-left">
          {/* Sandbox Permission Picker */}
          <div className="picker-wrap">
            <button
              type="button"
              className={`picker-trigger subtle ${openMenu === "sandbox" ? "open" : ""}`}
              aria-haspopup="listbox"
              aria-expanded={openMenu === "sandbox"}
              title={`沙箱权限: ${sandbox}`}
              onClick={(e) => toggleMenu("sandbox", e.currentTarget, 210)}
            >
              {sandbox === "read-only" ? (
                <IconLock size={12} stroke={1.9} className="picker-icon" />
              ) : (
                <IconShield size={12} stroke={1.9} className="picker-icon sandbox-write" />
              )}
              <span className="picker-label">
                {sandbox === "read-only" ? "只读模式" : "工作区可写"}
              </span>
              <IconChevronDown size={11} stroke={2} className="picker-caret" />
            </button>

            {openMenu === "sandbox" && (
              <div
                className={`composer-popover composer-popover-mid ${menuAlignRight ? "align-right" : ""}`}
                role="listbox"
                aria-label="选择沙箱权限"
              >
                <div className="popover-head">沙箱权限</div>
                <div className="popover-list">
                  <button
                    type="button"
                    role="option"
                    aria-selected={sandbox === "read-only"}
                    className={`popover-item ${sandbox === "read-only" ? "selected" : ""}`}
                    onClick={() => {
                      onSelectSandbox("read-only");
                      setOpenMenu("none");
                    }}
                  >
                    <div className="popover-item-main">
                      <span className="popover-item-title">只读模式</span>
                      <span className="popover-item-sub">read-only · 仅阅读分析，不改文件</span>
                    </div>
                    {sandbox === "read-only" && <IconCheck size={14} stroke={2.2} className="popover-check" />}
                  </button>
                  <button
                    type="button"
                    role="option"
                    aria-selected={sandbox === "workspace-write"}
                    className={`popover-item ${sandbox === "workspace-write" ? "selected" : ""}`}
                    onClick={() => {
                      onSelectSandbox("workspace-write");
                      setOpenMenu("none");
                    }}
                  >
                    <div className="popover-item-main">
                      <span className="popover-item-title">工作区可写</span>
                      <span className="popover-item-sub">workspace-write · 允许编辑工作区</span>
                    </div>
                    {sandbox === "workspace-write" && <IconCheck size={14} stroke={2.2} className="popover-check" />}
                  </button>
                </div>
              </div>
            )}
          </div>

          {/* Deliver Mode Picker (OMP / Pi only) */}
          {agent !== "codex" && (
            <div className="picker-wrap">
              <button
                type="button"
                className={`picker-trigger subtle ${openMenu === "deliver" ? "open" : ""}`}
                aria-haspopup="listbox"
                aria-expanded={openMenu === "deliver"}
                title="投递方式"
                onClick={(e) => toggleMenu("deliver", e.currentTarget, 190)}
              >
                <IconCornerDownRight size={12} stroke={1.9} className="picker-icon" />
                <span className="picker-label">
                  {deliverMode === "steer"
                    ? "中途纠偏"
                    : deliverMode === "followUp"
                      ? "排队追加"
                      : "标准发送"}
                </span>
                <IconChevronDown size={11} stroke={2} className="picker-caret" />
              </button>

              {openMenu === "deliver" && (
                <div
                  className={`composer-popover composer-popover-mid ${menuAlignRight ? "align-right" : ""}`}
                  role="listbox"
                  aria-label="选择投递方式"
                >
                  <div className="popover-head">投递方式</div>
                  <div className="popover-list">
                    {(
                      [
                        { value: "", title: "标准发送", desc: "正常开启或继续对话" },
                        { value: "steer", title: "中途纠偏", desc: "steer · 实时插入运行中会话" },
                        { value: "followUp", title: "排队追加", desc: "followUp · 本轮结束后执行" },
                      ] as const
                    ).map((opt) => (
                      <button
                        key={opt.value || "std"}
                        type="button"
                        role="option"
                        aria-selected={deliverMode === opt.value}
                        className={`popover-item ${deliverMode === opt.value ? "selected" : ""}`}
                        onClick={() => {
                          onSelectDeliverMode(opt.value);
                          setOpenMenu("none");
                        }}
                      >
                        <div className="popover-item-main">
                          <span className="popover-item-title">{opt.title}</span>
                          <span className="popover-item-sub">{opt.desc}</span>
                        </div>
                        {deliverMode === opt.value && <IconCheck size={14} stroke={2.2} className="popover-check" />}
                      </button>
                    ))}
                  </div>
                </div>
              )}
            </div>
          )}
        </div>

        <span className="composer-hint">{SEND_SHORTCUT} 发送</span>
      </div>
    </div>
  );
}
