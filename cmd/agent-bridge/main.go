package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/antigravity/agent-bridge/internal/adapter/codex"
	"github.com/antigravity/agent-bridge/internal/adapter/pifamily"
	"github.com/antigravity/agent-bridge/internal/core"
	"github.com/antigravity/agent-bridge/internal/envpath"
	"github.com/antigravity/agent-bridge/internal/extmgr"
	"github.com/antigravity/agent-bridge/internal/ipc"
	"github.com/antigravity/agent-bridge/internal/mcp"
	"github.com/antigravity/agent-bridge/internal/ui"
	"github.com/antigravity/agent-bridge/internal/updater"
)

const version = "0.3.15"

func main() {
	args := os.Args[1:]
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "hook":
			os.Exit(runHook(args[1:]))
		case "wait":
			os.Exit(runWait(args[1:]))
		case "ext":
			os.Exit(runExt(args[1:]))
		case "models":
			os.Exit(runModels(args[1:]))
		case "health":
			os.Exit(runHealth())
		case "update":
			os.Exit(runUpdate(args[1:]))
		case "version", "-v", "--version":
			fmt.Printf("v%s\n", version)
			os.Exit(0)
		case "serve-mcp":
			args = args[1:]
		}
	}
	os.Exit(runServeMCP(args))
}

func runServeMCP(args []string) (code int) {
	envpath.Ensure()
	// Keep the long-lived MCP bridge bounded without triggering aggressive GC on burst output.
	debug.SetGCPercent(75)
	if mb, err := strconv.ParseUint(os.Getenv("AGENT_BRIDGE_MEM_LIMIT_MB"), 10, 43); err == nil && mb > 0 {
		debug.SetMemoryLimit(int64(mb) << 20)
	} else if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(256 << 20)
	}

	fs := flag.NewFlagSet("serve-mcp", flag.ExitOnError)
	dataDir := fs.String("data-dir", os.Getenv("AGENT_BRIDGE_DATA_DIR"), "persistent data directory")
	pipeAddr := fs.String("pipe", ipc.DefaultEndpoint(), "local Named Pipe / Unix socket endpoint")
	_ = fs.Parse(args)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	stopRead := context.AfterFunc(ctx, func() { _ = os.Stdin.Close() })
	defer stopRead()

	store := core.NewStore(*dataDir)
	defer func() {
		if err := store.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "[agent-bridge] save state on exit: %v\n", err)
			code = 1
		}
	}()
	reg := core.NewRegistry()
	hub := core.NewHub(reg, store)

	ipcSrv := ipc.NewServer(store)
	endpoint := *pipeAddr
	if endpoint == "" {
		endpoint = ipc.DefaultEndpoint()
	}
	err := ipcSrv.Start(endpoint)
	if err != nil && (os.IsExist(err) || os.IsPermission(err) || errors.Is(err, syscall.EADDRINUSE)) {
		// Another MCP process can own the shared endpoint but not this store.
		endpoint = fmt.Sprintf("%s-%d", endpoint, os.Getpid())
		err = ipcSrv.Start(endpoint)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "[agent-bridge] ipc listen warning: %v\n", err)
	} else {
		defer ipcSrv.Close()
		hub.SetHotBridge(ipcSrv)
	}

	reg.Register(codex.NewWithDiagnostics(*dataDir))
	reg.Register(pifamily.NewOMP(ipcSrv))
	reg.Register(pifamily.NewPI(ipcSrv))
	defer reg.CloseAll()
	defer hub.Close()

	srv := mcp.NewServer("antigravity-agent-bridge", version, ui.HTML)
	if err != nil {
		srv.WaitUnavailable = true
	} else if endpoint != ipc.DefaultEndpoint() || os.Getenv("AGENT_BRIDGE_PIPE") != "" {
		srv.WaitEndpoint = endpoint
	}
	if pluginDir, err := updater.ResolvePluginDir("", ""); err == nil {
		updater.CleanupOldArtifacts(pluginDir)
	}
	upd := updater.NewManager(updater.Options{CurrentVersion: version})
	mcp.RegisterBridgeTools(srv, hub, upd)

	if err := srv.Serve(ctx, os.Stdin, os.Stdout); err != nil && ctx.Err() == nil {
		fmt.Fprintf(os.Stderr, "[agent-bridge] mcp error: %v\n", err)
		return 1
	}
	return 0
}

const (
	defaultWaitTimeoutSec     = 1800
	defaultWaitMaxResultChars = core.DefaultWaitMaxResultChars
)

type waitTaskOutput struct {
	ID              string          `json:"id"`
	Agent           core.AgentKind  `json:"agent"`
	SessionKey      core.SessionKey `json:"sessionKey"`
	SessionID       string          `json:"sessionId,omitempty"`
	Alias           string          `json:"alias,omitempty"`
	Status          core.TaskStatus `json:"status"`
	Prompt          string          `json:"prompt,omitempty"`
	Result          string          `json:"result,omitempty"`
	LastActivity    string          `json:"lastActivity,omitempty"`
	LastEventAt     time.Time       `json:"lastEventAt,omitempty,omitzero"`
	IdleSec         int64           `json:"idleSec,omitempty"`
	ResultTruncated bool            `json:"resultTruncated,omitempty"`
	GeneratedImages []string        `json:"generatedImages,omitempty"`
	Error           string          `json:"error,omitempty"`
}

type waitCLIOutput struct {
	Tasks    []waitTaskOutput `json:"tasks"`
	TimedOut bool             `json:"timedOut,omitempty"`
	Error    string           `json:"error,omitempty"`
}

func truncateHeadTailRunes(s string, maxChars int) (string, bool) {
	if maxChars <= 0 {
		return s, false
	}
	total := utf8.RuneCountInString(s)
	if total <= maxChars {
		return s, false
	}
	r := []rune(s)
	tail := maxChars / 4
	if tail > 3000 {
		tail = 3000
	}
	head := maxChars - tail
	if head <= 0 {
		return string(r[:maxChars]), true
	}
	omitted := total - head - tail
	return fmt.Sprintf("%s\n...[truncated %d chars; call agent_get_task(task_id) for full output]...\n%s",
		string(r[:head]), omitted, string(r[total-tail:])), true
}

func formatWaitOutput(resp *ipc.WaitResponse, includePrompt bool, maxResultChars int) waitCLIOutput {
	out := waitCLIOutput{
		Tasks:    make([]waitTaskOutput, 0, len(resp.Tasks)),
		TimedOut: resp.TimedOut,
		Error:    resp.Error,
	}
	for _, t := range resp.Tasks {
		if t == nil {
			continue
		}
		res, truncated := truncateHeadTailRunes(t.Result, maxResultChars)
		item := waitTaskOutput{
			ID:              t.ID,
			Agent:           t.Agent,
			SessionKey:      t.SessionKey,
			SessionID:       t.SessionID,
			Alias:           t.Alias,
			Status:          t.Status,
			LastActivity:    t.LastActivity,
			LastEventAt:     t.LastEventAt,
			IdleSec:         core.IdleSeconds(t.Status, t.LastEventAt),
			Result:          res,
			ResultTruncated: truncated,
			GeneratedImages: t.GeneratedImages,
			Error:           t.Error,
		}
		if includePrompt {
			item.Prompt = t.Prompt
		}
		out.Tasks = append(out.Tasks, item)
	}
	return out
}

// The command returned by dispatch already ends in an ID. Accept options
// appended to it as well as options before the first ID.
func parseWaitArgs(fs *flag.FlagSet, args []string) []string {
	var ids []string
	for len(args) > 0 {
		_ = fs.Parse(args)
		if fs.NArg() == 0 {
			break
		}
		ids = append(ids, fs.Arg(0))
		args = fs.Args()[1:]
	}
	return ids
}

func runWait(args []string) int {
	fs := flag.NewFlagSet("wait", flag.ExitOnError)
	mode := fs.String("mode", "all", "wait mode: all or any")
	timeoutSec := fs.Int("timeout", defaultWaitTimeoutSec, "timeout in seconds")
	includePrompt := fs.Bool("include-prompt", false, "include original dispatch prompt in output")
	maxResultChars := fs.Int("max-result-chars", defaultWaitMaxResultChars, "max runes per task result (0 disables truncation)")
	pipeAddr := fs.String("pipe", ipc.DefaultEndpoint(), "local Named Pipe / Unix socket endpoint")
	ids := parseWaitArgs(fs, args)
	if len(ids) == 0 {
		fmt.Fprintln(os.Stderr, "usage: agent-bridge wait [--mode all|any] [--timeout 1800] [--max-result-chars 12000] [--include-prompt] <task_id> [task_id...]")
		return 2
	}

	if *timeoutSec < 1 {
		*timeoutSec = 1
	}
	if int64(*timeoutSec) > int64((1<<63-1)/time.Second) {
		fmt.Fprintln(os.Stderr, "wait: --timeout exceeds the maximum duration")
		return 2
	}
	waitTimeout := time.Duration(*timeoutSec) * time.Second
	sigCtx, stopSig := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSig()
	resp, err := ipc.WaitTasks(sigCtx, *pipeAddr, ids, *mode, waitTimeout)
	if errors.Is(err, context.DeadlineExceeded) {
		resp = &ipc.WaitResponse{TimedOut: true}
	} else if err != nil {
		fmt.Fprintf(os.Stderr, "wait failed: %v\n", err)
		return 1
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(formatWaitOutput(resp, *includePrompt, *maxResultChars))
	if resp.TimedOut || resp.Error != "" {
		return 1
	}
	for _, t := range resp.Tasks {
		if t.Status == core.TaskFailed || t.Status == core.TaskAborted {
			return 1
		}
	}
	return 0
}

func runExt(args []string) int {
	if len(args) == 0 || args[0] == "status" {
		b, _ := json.MarshalIndent(extmgr.ListStatuses(), "", "  ")
		fmt.Println(string(b))
		return 0
	}
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: agent-bridge ext <status|install|uninstall> <pi|omp>")
		return 2
	}
	agent := core.AgentKind(args[1])
	var (
		st  extmgr.Status
		err error
	)
	switch args[0] {
	case "install":
		st, err = extmgr.Install(agent)
	case "uninstall":
		st, err = extmgr.Uninstall(agent)
	default:
		fmt.Fprintf(os.Stderr, "unknown ext action: %s\n", args[0])
		return 2
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "ext %s failed: %v\n", args[0], err)
		return 1
	}
	b, _ := json.MarshalIndent(st, "", "  ")
	fmt.Println(string(b))
	return 0
}

func runModels(args []string) int {
	envpath.Ensure()
	reg := core.NewRegistry()
	reg.Register(codex.New())
	reg.Register(pifamily.NewOMP(nil))
	reg.Register(pifamily.NewPI(nil))
	defer reg.CloseAll()

	hub := core.NewHub(reg, core.NewStore(""))
	var agent core.AgentKind
	if len(args) > 0 {
		agent = core.AgentKind(args[0])
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	b, _ := json.MarshalIndent(hub.ListModels(ctx, agent, true), "", "  ")
	fmt.Println(string(b))
	return 0
}

func runHealth() int {
	envpath.Ensure()
	reg := core.NewRegistry()
	reg.Register(codex.New())
	reg.Register(pifamily.NewOMP(nil))
	reg.Register(pifamily.NewPI(nil))
	defer reg.CloseAll()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out := make([]mcp.AgentHealth, 0, 3)
	for _, ad := range reg.All() {
		v, p, err := ad.CheckHealth(ctx)
		item := mcp.AgentHealth{Agent: ad.Kind(), DisplayName: ad.DisplayName(), Available: err == nil, Version: v, Path: p}
		if err != nil {
			item.Error = err.Error()
		}
		out = append(out, item)
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(b))
	return 0
}

func runUpdate(args []string) int {
	fs := flag.NewFlagSet("update", flag.ExitOnError)
	checkOnly := fs.Bool("check", false, "only check if an upstream update is available")
	force := fs.Bool("force", false, "reinstall latest release even when already up to date")
	repo := fs.String("repo", "", "GitHub repository in owner/name format (default "+updater.DefaultRepo+")")
	pluginDir := fs.String("plugin-dir", "", "target plugin installation directory (auto-detected when omitted)")
	timeoutSec := fs.Int("timeout", 90, "network timeout in seconds")
	_ = fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(*timeoutSec)*time.Second)
	defer cancel()

	opts := updater.Options{
		Repo:           *repo,
		CurrentVersion: version,
		PluginDir:      *pluginDir,
	}
	if *checkOnly {
		res, err := updater.Check(ctx, opts)
		if err != nil {
			fmt.Fprintf(os.Stderr, "update check failed: %v\n", err)
			return 1
		}
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(b))
		return 0
	}

	res, err := updater.Apply(ctx, opts, *force)
	if err != nil {
		fmt.Fprintf(os.Stderr, "update failed: %v\n", err)
		return 1
	}
	b, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(b))
	return 0
}
