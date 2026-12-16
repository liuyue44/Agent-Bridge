package codex

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/antigravity/agent-bridge/internal/core"
	"github.com/klauspost/compress/zstd"
)

func TestResolveBinaryRegistryOverride(t *testing.T) {
	local := t.TempDir()
	old := filepath.Join(local, "OpenAI", "Codex", "cli-0.174.0", "codex.exe")
	fresh := filepath.Join(local, "cli-0.177.3", "codex.exe")
	for _, bin := range []string{old, fresh} {
		if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bin, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	original := registryCLIPaths
	t.Cleanup(func() { registryCLIPaths = original })
	registryCLIPaths = func() []string { return []string{fresh} }
	t.Setenv("LOCALAPPDATA", local)
	t.Setenv("CODEX_CLI_PATH", old)
	if path, ver, err := ResolveBinary(); err != nil || path != fresh || ver != "0.177.3" {
		t.Fatalf("expected live registry path, got %q %q %v", path, ver, err)
	}
	t.Setenv("CODEX_CLI_PATH", "")
	if path, _, err := ResolveBinary(); err != nil || path != old {
		t.Fatalf("expected standard install with overrides disabled, got %q %v", path, err)
	}
}

func TestResolveBinarySemVer(t *testing.T) {
	tmp := t.TempDir()
	for _, ver := range []string{"cli-0.160.1", "cli-0.168.0-alpha.1", "cli-0.167.2"} {
		dir := filepath.Join(tmp, "OpenAI", "Codex", ver)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "codex.exe"), []byte("bin"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CODEX_CLI_PATH", "")
	t.Setenv("LOCALAPPDATA", tmp)

	path, ver, err := ResolveBinary()
	if err != nil {
		t.Fatalf("ResolveBinary error: %v", err)
	}
	if ver != "0.167.2" || filepath.Base(filepath.Dir(path)) != "cli-0.167.2" {
		t.Fatalf("expected newest stable 0.167.2, got ver=%q path=%q", ver, path)
	}
}

func TestCatalogAndSessions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)

	catalogPath := filepath.Join(home, "custom-models.json")
	_ = os.WriteFile(catalogPath, []byte(`{"models":[{"slug":"gpt-6.2-sol","display_name":"GPT-6.2-Sol","context_window":400000,"supported_reasoning_levels":[{"effort":"high"},{"effort":"max"}]}]}`), 0o644)
	_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte("model = \"gpt-6.2-sol\"\nmodel_reasoning_effort = \"max\"\nmodel_provider = \"cpr\"\nmodel_catalog_json = \""+filepath.ToSlash(catalogPath)+"\"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(home, "session_index.jsonl"), []byte(
		`{"id":"tid-1","thread_name":"First","updated_at":"2026-11-27T08:00:00Z"}`+"\n"+
			`{"id":"tid-2","thread_name":"Second","updated_at":"2026-11-27T09:00:00Z"}`+"\n",
	), 0o644)

	ad := New()
	models, err := ad.ListModels(context.Background(), true)
	if err != nil || len(models) != 1 || !models[0].IsDefault || models[0].DefaultReasoning != "max" {
		t.Fatalf("unexpected models: %+v err=%v", models, err)
	}

	sessions, err := ad.DiscoverSessions(context.Background(), 10)
	if err != nil || len(sessions) != 2 || sessions[0].SessionID != "tid-2" {
		t.Fatalf("unexpected sessions: %+v err=%v", sessions, err)
	}
}

func TestWatchRolloutTurn(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "rollout-2026-11-27-tid-watch.jsonl")
	if err := os.WriteFile(p, []byte(`{"type":"session_meta","payload":{"id":"tid-watch"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(p)

	go func() {
		time.Sleep(60 * time.Millisecond)
		f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		defer f.Close()
		_, _ = f.WriteString(`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"DONE_FROM_CODEX"}]}}` + "\n")
		_, _ = f.WriteString(`{"type":"event_msg","payload":{"type":"task_complete"}}` + "\n")
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	var seen int
	text, err := WatchRolloutTurn(ctx, p, info.Size(), "tid-watch", func(core.Event) { seen++ })
	if err != nil {
		t.Fatalf("WatchRolloutTurn error: %v", err)
	}
	if text != "DONE_FROM_CODEX" || seen == 0 {
		t.Fatalf("unexpected result text=%q seen=%d", text, seen)
	}
}

func TestParseExecEventLine(t *testing.T) {
	var events []core.Event
	emit := func(ev core.Event) { events = append(events, ev) }

	sid, _, err := parseExecEventLine([]byte(`{"type":"thread.started","thread_id":"th-99"}`), "", emit)
	if err != nil || sid != "th-99" {
		t.Fatalf("expected th-99, got %q err=%v", sid, err)
	}
	_, msg, err := parseExecEventLine([]byte(`{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"All green"}}`), sid, emit)
	if err != nil || msg != "All green" || len(events) != 2 {
		t.Fatalf("unexpected parse: msg=%q events=%d err=%v", msg, len(events), err)
	}
}

func TestReadRolloutHistory(t *testing.T) {
	p := filepath.Join(t.TempDir(), "rollout-2026-11-27-tid-h1.jsonl")
	lines := `{"timestamp":"2026-11-27T10:00:00Z","type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"sys"}]}}` + "\n" +
		`{"timestamp":"2026-11-27T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"你好 Codex"}]}}` + "\n" +
		`{"timestamp":"2026-11-27T10:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"你好，有什么可以帮你？"}]}}` + "\n"
	_ = os.WriteFile(p, []byte(lines), 0o644)

	msgs, err := readRolloutHistory(context.Background(), p, 20, core.DefaultRenderMaxKB<<10)
	if err != nil || len(msgs) != 2 || msgs[0].Role != "user" || msgs[1].Text != "你好，有什么可以帮你？" {
		t.Fatalf("unexpected rollout history: %+v err=%v", msgs, err)
	}
}

func TestDiscoverSkipsArchivedAndGuardian(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)

	sessDir := filepath.Join(home, "sessions", "2026", "11", "27")
	archDir := filepath.Join(home, "archived_sessions")
	_ = os.MkdirAll(sessDir, 0o755)
	_ = os.MkdirAll(archDir, 0o755)

	_ = os.WriteFile(filepath.Join(home, "session_index.jsonl"), []byte(
		`{"id":"tid-active","thread_name":"Active chat","updated_at":"2026-11-27T10:00:00Z"}`+"\n"+
			`{"id":"tid-arch","thread_name":"Archived chat","updated_at":"2026-11-27T11:00:00Z"}`+"\n"+
			`{"id":"tid-guard","thread_name":"Guardian review","updated_at":"2026-11-27T12:00:00Z"}`+"\n",
	), 0o644)
	_ = os.WriteFile(filepath.Join(sessDir, "rollout-2026-11-27T10-00-00-tid-active.jsonl"), []byte(
		`{"type":"session_meta","payload":{"id":"tid-active","cwd":"E:\\work"}}`+"\n",
	), 0o644)
	_ = os.WriteFile(filepath.Join(sessDir, "rollout-2026-11-27T12-00-00-tid-guard.jsonl"), []byte(
		`{"type":"session_meta","payload":{"id":"tid-guard","thread_source":"guardian_review","source":{"subagent":{"other":"guardian"}}}}`+"\n",
	), 0o644)
	_ = os.WriteFile(filepath.Join(archDir, "rollout-2026-11-27T11-00-00-tid-arch.jsonl"), []byte(
		`{"type":"session_meta","payload":{"id":"tid-arch","cwd":"E:\\old"}}`+"\n",
	), 0o644)

	list, err := New().DiscoverSessions(context.Background(), 20)
	if err != nil || len(list) != 1 || list[0].SessionID != "tid-active" || list[0].Title != "Active chat" || list[0].Cwd != `E:\work` {
		t.Fatalf("expected only active non-guardian session, got %+v err=%v", list, err)
	}
}

func TestDiscoverAndReadZstRollout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)

	sessDir := filepath.Join(home, "sessions", "2026", "11", "15")
	_ = os.MkdirAll(sessDir, 0o755)
	_ = os.WriteFile(filepath.Join(home, "session_index.jsonl"), []byte(
		`{"id":"tid-zst","thread_name":"整理 SDR 资料","updated_at":"2026-11-15T10:00:00Z"}`+"\n",
	), 0o644)

	raw := `{"type":"session_meta","payload":{"id":"tid-zst","cwd":"E:\\sdr"}}` + "\n" +
		`{"timestamp":"2026-11-15T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"整理 SDR"}]}}` + "\n" +
		`{"timestamp":"2026-11-15T10:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"已整理完成"}]}}` + "\n"
	enc, _ := zstd.NewWriter(nil)
	compressed := enc.EncodeAll([]byte(raw), nil)
	_ = enc.Close()
	_ = os.WriteFile(filepath.Join(sessDir, "rollout-2026-11-15T10-00-00-tid-zst.jsonl.zst"), compressed, 0o644)

	ad := New()
	list, err := ad.DiscoverSessions(context.Background(), 20)
	if err != nil || len(list) != 1 || list[0].SessionID != "tid-zst" || list[0].Title != "整理 SDR 资料" {
		t.Fatalf("expected zst session discovered, got %+v err=%v", list, err)
	}
	msgs, err := ad.LoadHistory(context.Background(), "tid-zst", 20, core.DefaultRenderMaxKB<<10)
	if err != nil || len(msgs) != 2 || msgs[1].Text != "已整理完成" {
		t.Fatalf("expected zst history loaded, got %+v err=%v", msgs, err)
	}
}

func TestDiscoverSourceAndSubagents(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)

	sessDir := filepath.Join(home, "sessions", "2026", "11", "27")
	_ = os.MkdirAll(sessDir, 0o755)
	_ = os.WriteFile(filepath.Join(home, "session_index.jsonl"), []byte(
		`{"id":"tid-parent","thread_name":"Desktop 主会话","updated_at":"2026-11-27T08:00:00Z"}`+"\n"+
			`{"id":"tid-exec1","thread_name":"Exec 1","updated_at":"2026-11-27T10:00:00Z"}`+"\n"+
			`{"id":"tid-exec2","thread_name":"Exec 2","updated_at":"2026-11-27T11:00:00Z"}`+"\n",
	), 0o644)

	pParent := filepath.Join(sessDir, "rollout-2026-11-27T08-00-00-tid-parent.jsonl")
	pSub := filepath.Join(sessDir, "rollout-2026-11-27T08-30-00-tid-sub.jsonl")
	pExec1 := filepath.Join(sessDir, "rollout-2026-11-27T10-00-00-tid-exec1.jsonl")
	pExec2 := filepath.Join(sessDir, "rollout-2026-11-27T11-00-00-tid-exec2.jsonl")

	_ = os.WriteFile(pParent, []byte(`{"type":"session_meta","payload":{"id":"tid-parent","cwd":"E:\\sdr","source":"vscode"}}`+"\n"), 0o644)
	_ = os.WriteFile(pSub, []byte(`{"type":"session_meta","payload":{"id":"tid-sub","cwd":"E:\\sdr","source":{"subagent":{"thread_spawn":{"parent_thread_id":"tid-parent","agent_nickname":"Dewey","agent_path":"/root/researcher"}}}}}`+"\n"), 0o644)
	_ = os.WriteFile(pExec1, []byte(`{"type":"session_meta","payload":{"id":"tid-exec1","cwd":"E:\\tmp","source":"exec"}}`+"\n"), 0o644)
	_ = os.WriteFile(pExec2, []byte(`{"type":"session_meta","payload":{"id":"tid-exec2","cwd":"E:\\tmp","source":"exec"}}`+"\n"), 0o644)

	tOld := time.Date(2026, 11, 27, 8, 0, 0, 0, time.UTC)
	tNew := time.Date(2026, 11, 27, 11, 0, 0, 0, time.UTC)
	_ = os.Chtimes(pParent, tOld, tOld)
	_ = os.Chtimes(pExec1, tNew, tNew)
	_ = os.Chtimes(pExec2, tNew.Add(time.Minute), tNew.Add(time.Minute))

	// Even with limit=2 and newer exec runs, interactive vscode parent must be preserved with its nested subagent.
	list, err := New().DiscoverSessions(context.Background(), 2)
	if err != nil || len(list) != 2 {
		t.Fatalf("expected 2 sessions (interactive + 1 exec), got %+v err=%v", list, err)
	}
	var foundParent *core.SessionInfo
	for i := range list {
		if list[i].SessionID == "tid-parent" {
			foundParent = &list[i]
		}
	}
	if foundParent == nil || foundParent.Source != "vscode" || len(foundParent.Subagents) != 1 ||
		foundParent.Subagents[0].Title != "Dewey" || foundParent.Subagents[0].Role != "researcher" {
		t.Fatalf("unexpected parent/subagent result: %+v", foundParent)
	}
}

func TestDefaultWorkspaceAndCollectGeneratedImages(t *testing.T) {
	home := t.TempDir()
	_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte("model = \"gpt-6.2-sol\"\n[desktop]\nprojectlessWorkspaceRoot = 'E:\\codex'\n"), 0o644)
	if got := DefaultWorkspace(home); got != `E:\codex` {
		t.Fatalf("expected E:\\codex, got %q", got)
	}

	sid := "tid-img"
	imgDir := filepath.Join(home, "generated_images", sid)
	_ = os.MkdirAll(imgDir, 0o755)
	oldImg := filepath.Join(imgDir, "old.png")
	_ = os.WriteFile(oldImg, []byte("old"), 0o644)
	before := snapshotGeneratedImages(home, sid)

	newImg := filepath.Join(imgDir, "diagram.png")
	_ = os.WriteFile(newImg, []byte("pngdata"), 0o644)

	ws := t.TempDir()
	got := collectGeneratedImages(home, sid, before, nil, "", "", ws)
	want := filepath.Join(ws, "generated_images", "diagram.png")
	if len(got) != 1 || got[0] != want {
		t.Fatalf("expected auto-collected into workspace/generated_images, got %+v", got)
	}
	data, err := os.ReadFile(want)
	if err != nil || string(data) != "pngdata" {
		t.Fatalf("expected copied image bytes, got %q err=%v", string(data), err)
	}
}

func TestExpandTildeAndConfigModelFallback(t *testing.T) {
	userHome, err := os.UserHomeDir()
	if err != nil || userHome == "" {
		t.Skip("no user home dir")
	}
	if got := expandTilde("~/codex-work"); got != filepath.Join(userHome, "codex-work") {
		t.Fatalf("expandTilde(~/codex-work) = %q, want %q", got, filepath.Join(userHome, "codex-work"))
	}

	// Even without models_cache.json, model_catalog_json, or a codex binary on PATH,
	// the configured default model in config.toml must still appear.
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	t.Setenv("CODEX_CLI_PATH", "")
	t.Setenv("LOCALAPPDATA", "")
	t.Setenv("PATH", t.TempDir())
	_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte("model = \"custom-proxy-model\"\nmodel_reasoning_effort = \"high\"\n"), 0o644)

	models, err := New().ListModels(context.Background(), true)
	if err != nil || len(models) != 1 || models[0].ID != "custom-proxy-model" || !models[0].IsDefault || models[0].DefaultReasoning != "high" {
		t.Fatalf("expected fallback config model, got %+v err=%v", models, err)
	}
}

func TestParseAppServerModelList(t *testing.T) {
	raw := []byte(`{"data":[` +
		`{"id":"gpt-6-astra","model":"gpt-6-astra","displayName":"GPT-6-Astra","hidden":false,"isDefault":true,"defaultReasoningEffort":"medium","supportedReasoningEfforts":[{"reasoningEffort":"low"},{"reasoningEffort":"high"},{"reasoningEffort":"max"}]},` +
		`{"id":"internal-hidden","model":"internal-hidden","displayName":"Hidden","hidden":true,"isDefault":false},` +
		`{"id":"gpt-5.4","model":"gpt-5.4","displayName":"GPT-5.4","hidden":false,"isDefault":false,"defaultReasoningEffort":"medium","supportedReasoningEfforts":[{"reasoningEffort":"low"},{"reasoningEffort":"high"}]}` +
		`]}`)

	models, err := parseAppServerModelList(raw, codexConfig{model: "gpt-5.4", reasoning: "high"})
	if err != nil {
		t.Fatalf("parseAppServerModelList: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("expected 2 visible models (hidden skipped), got %+v", models)
	}
	if models[0].ID != "gpt-6-astra" || models[0].IsDefault || len(models[0].ReasoningLevels) != 3 {
		t.Fatalf("unexpected first model: %+v", models[0])
	}
	if models[1].ID != "gpt-5.4" || !models[1].IsDefault || models[1].DefaultReasoning != "high" {
		t.Fatalf("expected cfg.model/cfg.reasoning to override default, got %+v", models[1])
	}
}

func TestCopyFileSamePathDoesNotTruncate(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "gen.png")
	want := []byte("real-png-binary-content")
	if err := os.WriteFile(img, want, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(img, img); err != nil {
		t.Fatalf("copyFile same path: %v", err)
	}
	got, err := os.ReadFile(img)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("same-path copy corrupted file: got %q, want %q", string(got), string(want))
	}
}

func TestReadRolloutHistoryUTF8SafeTruncation(t *testing.T) {
	dir := t.TempDir()
	rollout := filepath.Join(dir, "rollout-2026-12-07T00-00-00-11111111-1111-1111-1111-111111111111.jsonl")
	const maxText = 16 << 10 // falls inside a three-byte rune
	longText := strings.Repeat("汉", 6000)
	line := `{"timestamp":"2026-12-07T00:00:00Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"` + longText + `"}]}}` + "\n"
	if err := os.WriteFile(rollout, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	msgs, err := readRolloutHistory(context.Background(), rollout, 20, maxText)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("readRolloutHistory: len=%d err=%v", len(msgs), err)
	}
	if !utf8.ValidString(msgs[0].Text) {
		t.Fatalf("truncated rollout history produced invalid UTF-8")
	}
	if msgs[0].Text != longText[:maxText-1]+"\n… [truncated]" {
		t.Fatalf("unexpected truncated length: %d", len(msgs[0].Text))
	}
	msgs, err = readRolloutHistory(context.Background(), rollout, 20, 0)
	if err != nil || len(msgs) != 1 || msgs[0].Text != longText {
		t.Fatalf("expected full rollout text, len=%d err=%v", len(msgs), err)
	}
}

func TestModelCacheUsesShortCooldownWhenRPCFails(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	t.Setenv("CODEX_CLI_PATH", "")
	t.Setenv("LOCALAPPDATA", "")
	t.Setenv("PATH", t.TempDir())
	_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte("model = \"custom-model\"\n"), 0o644)

	ad := New()
	models, err := ad.ListModels(context.Background(), true)
	if err != nil || len(models) != 1 {
		t.Fatalf("ListModels fallback: models=%+v err=%v", models, err)
	}
	ttlRemaining := time.Until(ad.models.expires)
	if ttlRemaining > modelCacheTTL+time.Minute {
		t.Fatalf("failed RPC fallback must not lock 60m cache, got TTL %v", ttlRemaining)
	}
}

func TestAppDiagnosticsRotation(t *testing.T) {
	dir := t.TempDir()
	a := NewWithDiagnostics(dir)
	path := filepath.Join(dir, "codex-diagnostic.log")
	if err := os.WriteFile(path, make([]byte, diagnosticLimit), 0o600); err != nil {
		t.Fatal(err)
	}
	a.diag.finish("tsk_0123456789ab", context.Canceled, "HTTP 503 Retry-After: 300\n"+strings.Repeat("x", 600))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	line := string(data)
	if !strings.Contains(line, "task=tsk_0123456789ab") || !strings.Contains(line, "abort") ||
		!strings.Contains(line, "503") || len(line) > 500 {
		t.Fatalf("unexpected diagnostic line: %s", line)
	}
	if info, err := os.Stat(path + ".1"); err != nil || info.Size() != diagnosticLimit {
		t.Fatalf("missing rotation: %v", err)
	}
}

func TestAppServerRetryStatus(t *testing.T) {
	var events []core.Event
	emit := func(ev core.Event) { events = append(events, ev) }
	st := newAppStreamState()
	params := []byte(`{"willRetry":true,"error":{"message":"503 Service Unavailable"}}`)
	for range 2 {
		if handleAppServerNotification("error", params, "s1", "t1", emit, st) || st.streamErr != nil {
			t.Fatalf("retry ended the turn: %v", st.streamErr)
		}
	}
	if len(events) != 2 || st.retryCount != 2 || !strings.Contains(events[1].Text, "第 2 次") || events[0].Kind != core.EventStatus || events[0].SessionID != "s1" || !strings.Contains(events[0].Text, "503") {
		t.Fatalf("expected numbered retry statuses, got %+v", events)
	}
	handleAppServerNotification("item/agentMessage/delta", []byte(`{"threadId":"s1","turnId":"t1","delta":"ok"}`), "s1", "t1", emit, st)
	if st.retryCount != 0 {
		t.Fatalf("expected retry count reset after item progress, got %d", st.retryCount)
	}
}

func TestAppServerTurnIsolation(t *testing.T) {
	st := newAppStreamState()
	emit := func(ev core.Event) { t.Fatalf("unexpected event: %+v", ev) }
	st.pendingOutItemID = "cmd"
	st.pendingOutBuf.WriteString("pending")
	before := st.lastFrame
	for _, tc := range []struct{ method, params string }{
		{"item/agentMessage/delta", `{"threadId":"child","delta":"leak"}`},
		{"item/agentMessage/delta", `{"threadId":"s","turnId":"old","delta":"leak"}`},
		{"item/completed", `{"threadId":"child","item":{"type":"agentMessage","text":"leak"}}`},
		{"error", `{"threadId":"child","error":{"message":"fatal"}}`},
		{"error", `{"threadId":"child","willRetry":true,"error":{"message":"retry"}}`},
		{"turn/completed", `{"threadId":"child","turn":{"id":"t","status":"completed"}}`},
		{"turn/completed", `{"threadId":"s","turn":{"id":"old","status":"completed"}}`},
		{"turn/completed", `{"turn":`},
		{"turn/completed", `{}`},
		{"turn/completed", `{"turn":{"status":"completed"}}`},
		{"turn/completed", `{"turn":{"id":"t","status":"inProgress"}}`},
	} {
		if handleAppServerNotification(tc.method, []byte(tc.params), "s", "t", emit, st) {
			t.Fatalf("unexpected completion: %s", tc.params)
		}
	}
	if st.streamErr != nil || st.lastMsg != "" || st.deltaBuf.Len() != 0 || st.retryCount != 0 || st.lastFrame != before || !st.hasPendingOutput() {
		t.Fatal("unrelated notification changed stream state")
	}
	if !handleAppServerNotification("turn/completed", []byte(`{"threadId":"s","turn":{"id":"t","status":"failed","error":{"message":"failure"}}}`), "s", "t", nil, st) || st.streamErr == nil {
		t.Fatal("target failure not recognized")
	}
}

func TestAppServerIdleWarning(t *testing.T) {
	st := newAppStreamState()
	start := st.lastFrame
	if st.idleWarning(start.Add(time.Hour), 0) != 0 || st.idleWarning(start.Add(59*time.Second), time.Minute) != 0 {
		t.Fatal("disabled or early warning")
	}
	if st.idleWarning(start.Add(time.Minute), time.Minute) != 60 || st.idleWarning(start.Add(61*time.Second), time.Minute) != 0 ||
		st.idleWarning(start.Add(2*time.Minute), time.Minute) != 120 {
		t.Fatal("warning cadence or duration incorrect")
	}
	handleAppServerNotification("item/agentMessage/delta", []byte(`{"threadId":"s","turnId":"t","delta":"ok"}`), "s", "t", nil, st)
	if st.deltaBuf.String() != "ok" || !st.lastWarning.IsZero() || st.idleWarning(st.lastFrame.Add(time.Minute), time.Minute) != 60 {
		t.Fatal("target progress did not rearm watchdog")
	}
}

func TestAppServerSemanticToolsAndOutput(t *testing.T) {
	var events []core.Event
	emit := func(ev core.Event) { events = append(events, ev) }
	st := newAppStreamState()

	// 1. commandExecution with commandActions=["search"], outputDelta, and completed aggregatedOutput
	handleAppServerNotification("item/started", []byte(`{"item":{"id":"cmd-1","type":"commandExecution","command":"/bin/zsh -lc \"rg -n 'ass_color' CreateSomething\"","commandActions":[{"type":"search","command":"rg -n 'ass_color' CreateSomething","query":"ass_color","path":"CreateSomething"}]}}`), "s1", "t1", emit, st)
	handleAppServerNotification("item/commandExecution/outputDelta", []byte(`{"itemId":"cmd-1","delta":"Settings.swift:12: ass_color = .white\n"}`), "s1", "t1", emit, st)
	handleAppServerNotification("item/completed", []byte(`{"item":{"id":"cmd-1","type":"commandExecution","command":"/bin/zsh -lc \"rg -n 'ass_color' CreateSomething\"","commandActions":[{"type":"search","command":"rg -n 'ass_color' CreateSomething","query":"ass_color","path":"CreateSomething"}],"aggregatedOutput":"Settings.swift:12: ass_color = .white\n","exitCode":0,"durationMs":145,"status":"completed"}}`), "s1", "t1", emit, st)

	// 2. fileChange with streamed failure output + diff preserves error diagnostics
	handleAppServerNotification("item/fileChange/outputDelta", []byte(`{"itemId":"fc-1","delta":"\u001b[31"}`), "s1", "t1", emit, st)
	handleAppServerNotification("item/fileChange/outputDelta", []byte(`{"itemId":"fc-1","delta":"mpatch failed: context mismatch\u001b[0m\n"}`), "s1", "t1", emit, st)
	handleAppServerNotification("item/completed", []byte(`{"item":{"id":"fc-1","type":"fileChange","status":"failed","changes":[{"path":"Sources/Settings.swift","kind":{"type":"update"},"diff":"@@ -1 +1 @@\n-old\n+new"}]}}`), "s1", "t1", emit, st)

	// 3. reasoning fallback when no summaryTextDelta arrived
	handleAppServerNotification("item/completed", []byte(`{"item":{"id":"r-1","type":"reasoning","summary":["**Inspecting VC cache settings**"]}}`), "s1", "t1", emit, st)

	if len(events) != 6 {
		t.Fatalf("expected 6 events (start, output, end, fc-output, fileChange, reasoning), got %d: %+v", len(events), events)
	}
	if events[0].Kind != core.EventToolStart || events[0].ToolAction != "search" || events[0].ToolName != "search" || events[0].Text != "ass_color · CreateSomething" || events[0].Command != "rg -n 'ass_color' CreateSomething" {
		t.Fatalf("unexpected tool_start: %+v", events[0])
	}
	if events[1].Kind != core.EventToolOutput || events[1].ToolCallID != "cmd-1" || !strings.Contains(events[1].Text, "Settings.swift:12") {
		t.Fatalf("unexpected tool_output: %+v", events[1])
	}
	if events[2].Kind != core.EventToolEnd || events[2].Output != "Settings.swift:12: ass_color = .white" || events[2].DurationMs != 145 || events[2].IsError {
		t.Fatalf("unexpected tool_end: %+v", events[2])
	}
	if events[3].Kind != core.EventToolOutput || events[3].Text != "patch failed: context mismatch\n" {
		t.Fatalf("unexpected split-ANSI fileChange outputDelta: %+v", events[3])
	}
	if events[4].Kind != core.EventToolEnd || events[4].ToolAction != "edit" || !events[4].IsError || events[4].Text != "Sources/Settings.swift" || !strings.HasPrefix(events[4].Output, "patch failed: context mismatch") || !strings.Contains(events[4].Output, "+new") {
		t.Fatalf("unexpected fileChange event: %+v", events[4])
	}
	if events[5].Kind != core.EventThinking || events[5].Text != "**Inspecting VC cache settings**" {
		t.Fatalf("unexpected reasoning fallback event: %+v", events[5])
	}
}

func TestReadRolloutHistoryToolClassificationAndOutput(t *testing.T) {
	p := filepath.Join(t.TempDir(), "rollout-2026-12-08-tid-tools.jsonl")
	lines := strings.Join([]string{
		`{"timestamp":"2026-12-08T10:00:00Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"c1","arguments":"{\"cmd\":\"/bin/zsh -lc \\\"rg -n ass_color Sources\\\"\"}"}}`,
		`{"timestamp":"2026-12-08T10:00:01Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"Chunk ID: 1\nWall time: 0.05 seconds\nProcess exited with code 0\nOutput:\nSources/A.swift:4:ass_color\n"}}`,
		`{"timestamp":"2026-12-08T10:00:02Z","type":"response_item","payload":{"type":"custom_tool_call","name":"apply_patch","call_id":"c2","input":"*** Begin Patch\n*** Update File: Sources/A.swift\n@@\n-a\n+b\n*** End Patch"}}`,
		`{"timestamp":"2026-12-08T10:00:03Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"c2","output":"Exit code: 1\nOutput:\napply_patch failed: hunk mismatch"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(p, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	msgs, err := readRolloutHistory(context.Background(), p, 20, core.DefaultRenderMaxKB<<10)
	if err != nil || len(msgs) != 2 {
		t.Fatalf("expected 2 tool history entries, got %+v err=%v", msgs, err)
	}
	if msgs[0].ToolAction != "search" || msgs[0].ToolName != "search" || msgs[0].Command != "rg -n ass_color Sources" || msgs[0].Output != "Sources/A.swift:4:ass_color" || msgs[0].IsError {
		t.Fatalf("unexpected first history tool: %+v", msgs[0])
	}
	if msgs[1].ToolAction != "edit" || msgs[1].ToolName != "edit" || !msgs[1].IsError || msgs[1].Text != "Sources/A.swift" || !strings.HasPrefix(msgs[1].Output, "apply_patch failed: hunk mismatch") || !strings.Contains(msgs[1].Output, "*** Update File:") {
		t.Fatalf("unexpected apply_patch history tool: %+v", msgs[1])
	}
}

func TestTrackOwnershipAndRekeyCleanup(t *testing.T) {
	ad := New()
	_, c1 := context.WithCancel(context.Background())
	_, c2 := context.WithCancel(context.Background())
	defer c1()
	defer c2()

	h1 := ad.track("tsk_1", c1)
	ad.untrack("tsk_1", h1)
	ad.trackHandle("real-uuid", h1)
	h2 := ad.track("real-uuid", c2)

	// Stale turn finishing must not evict the newer turn's handle.
	ad.untrack("real-uuid", h1)
	if ad.active["real-uuid"] != h2 {
		t.Fatalf("expected newer turn handle to remain tracked")
	}
	ad.untrack("real-uuid", h2)
	if len(ad.active) != 0 {
		t.Fatalf("expected empty active map after cleanup, got %d entries", len(ad.active))
	}
}
