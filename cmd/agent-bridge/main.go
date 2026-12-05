package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/antigravity/agent-bridge/internal/adapter/codex"
	"github.com/antigravity/agent-bridge/internal/adapter/pifamily"
	"github.com/antigravity/agent-bridge/internal/core"
	"github.com/antigravity/agent-bridge/internal/extmgr"
	"github.com/antigravity/agent-bridge/internal/ipc"
	"github.com/antigravity/agent-bridge/internal/mcp"
	"github.com/antigravity/agent-bridge/internal/ui"
)

const version = "0.2.0"

func main() {
	args := os.Args[1:]
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "wait":
			os.Exit(runWait(args[1:]))
		case "ext":
			os.Exit(runExt(args[1:]))
		case "models":
			os.Exit(runModels(args[1:]))
		case "health":
			os.Exit(runHealth())
		case "serve-mcp":
			args = args[1:]
		}
	}
	os.Exit(runServeMCP(args))
}

func runServeMCP(args []string) (code int) {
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
	if err := ipcSrv.Start(*pipeAddr); err != nil {
		fmt.Fprintf(os.Stderr, "[agent-bridge] ipc listen warning: %v\n", err)
	} else {
		defer ipcSrv.Close()
		hub.SetHotBridge(ipcSrv)
	}

	reg.Register(codex.New())
	reg.Register(pifamily.NewOMP(ipcSrv))
	reg.Register(pifamily.NewPI(ipcSrv))
	defer reg.CloseAll()
	defer hub.Close()

	srv := mcp.NewServer("antigravity-agent-bridge", version, ui.HTML)
	mcp.RegisterBridgeTools(srv, hub)

	if err := srv.Serve(ctx, os.Stdin, os.Stdout); err != nil && ctx.Err() == nil {
		fmt.Fprintf(os.Stderr, "[agent-bridge] mcp error: %v\n", err)
		return 1
	}
	return 0
}

func runWait(args []string) int {
	fs := flag.NewFlagSet("wait", flag.ExitOnError)
	mode := fs.String("mode", "all", "wait mode: all or any")
	timeoutSec := fs.Int("timeout", 600, "timeout in seconds")
	pipeAddr := fs.String("pipe", ipc.DefaultEndpoint(), "local Named Pipe / Unix socket endpoint")
	_ = fs.Parse(args)

	ids := fs.Args()
	if len(ids) == 0 {
		fmt.Fprintln(os.Stderr, "usage: agent-bridge wait [--mode all|any] [--timeout 600] <task_id> [task_id...]")
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(*timeoutSec)*time.Second)
	defer cancel()

	resp, err := ipc.WaitTasks(ctx, *pipeAddr, ids, *mode, time.Duration(*timeoutSec)*time.Second)
	if err != nil {
		fmt.Fprintf(os.Stderr, "wait failed: %v\n", err)
		return 1
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(resp)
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
