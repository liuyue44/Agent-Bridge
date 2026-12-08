package core

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type reuseCandidate struct {
	key             SessionKey
	sessionID       string
	alias           string
	cwd             string
	model           string
	sandbox         string
	mode            SessionMode
	pluginOwned     bool
	isImage         bool
	generatedImages []string
	hadNamedRole    bool
	hasCompleted    bool
	busy            bool
	lastActive      time.Time
	sess            *SessionInfo
}

func (c *reuseCandidate) toSessionInfo() SessionInfo {
	if c.sess != nil {
		cp := *c.sess
		if cp.Alias == "" {
			cp.Alias = c.alias
		}
		if cp.Cwd == "" {
			cp.Cwd = c.cwd
		}
		if cp.Model == "" {
			cp.Model = c.model
		}
		if cp.Sandbox == "" {
			cp.Sandbox = c.sandbox
		}
		if cp.Mode == "" {
			cp.Mode = c.mode
		}
		return cp
	}
	mode := c.mode
	if mode == "" {
		mode = ModeManaged
	}
	return SessionInfo{
		Key:         c.key,
		SessionID:   c.sessionID,
		Alias:       c.alias,
		Cwd:         c.cwd,
		Model:       c.model,
		Sandbox:     c.sandbox,
		Mode:        mode,
		PluginOwned: c.pluginOwned,
		UpdatedAt:   c.lastActive,
	}
}

func taskActivityTime(t *TaskRecord) time.Time {
	if t == nil {
		return time.Time{}
	}
	if t.FinishedAt != nil && !t.FinishedAt.IsZero() {
		return *t.FinishedAt
	}
	if !t.UpdatedAt.IsZero() {
		return t.UpdatedAt
	}
	return t.CreatedAt
}

// MatchReusableSession finds an idle plugin-owned conversation for req.Agent that
// safely continues the same job in the same workspace without re-reading the codebase.
//
// Invariants:
// - When ReuseWindowSec < 0 (disabled in Settings) and !req.AttachHot, no implicit reuse occurs.
// - Non-hot implicit reuse strictly requires PluginOwned == true, Mode != ModeHot, and verified matching Cwd.
// - Live session aliases come exclusively from s.sessions / s.aliases (never resurrected from old TaskRecords).
// - Named roles and unnamed sessions never cross-bleed (`stemE == stemR`).
func (s *Store) MatchReusableSession(req DispatchRequest, now time.Time) (SessionInfo, bool, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.matchReusableSessionLocked(req, now)
}

func (s *Store) reuseWindowLocked() time.Duration {
	if s.policy.ReuseWindowSec < 0 {
		return 0
	}
	if s.policy.ReuseWindowSec == 0 {
		return time.Duration(DefaultSessionReuseSec) * time.Second
	}
	return time.Duration(s.policy.ReuseWindowSec) * time.Second
}

func (s *Store) matchReusableSessionLocked(req DispatchRequest, now time.Time) (SessionInfo, bool, bool) {
	if req.Agent == "" {
		return SessionInfo{}, false, false
	}
	window := s.reuseWindowLocked()
	if window <= 0 && !req.AttachHot {
		return SessionInfo{}, false, false
	}

	cands := make(map[SessionKey]*reuseCandidate)
	ensureCand := func(key SessionKey) *reuseCandidate {
		agentStr, sid, ok := strings.Cut(string(key), ":")
		if !ok || AgentKind(agentStr) != req.Agent || sid == "" || strings.HasPrefix(sid, "pending-") {
			return nil
		}
		if c, exists := cands[key]; exists {
			return c
		}
		c := &reuseCandidate{
			key:       key,
			sessionID: sid,
		}
		cands[key] = c
		return c
	}

	for key, sess := range s.sessions {
		c := ensureCand(key)
		if c == nil {
			continue
		}
		c.sess = sess
		c.alias = sess.Alias
		c.cwd = sess.Cwd
		c.model = sess.Model
		c.sandbox = sess.Sandbox
		c.mode = sess.Mode
		c.lastActive = sess.UpdatedAt
		if sess.Status == TaskRunning || sess.Status == TaskQueued || sess.ActiveTask != "" {
			c.busy = true
		}
		if sess.Status == TaskCompleted {
			c.hasCompleted = true
		}
	}

	newestTask := make(map[SessionKey]*TaskRecord)
	for _, t := range s.tasks {
		if t.Agent != req.Agent && t.SessionKey == "" {
			continue
		}
		c := ensureCand(t.SessionKey)
		if c == nil {
			continue
		}
		if !isTerminal(t.Status) {
			c.busy = true
		}
		if t.Status == TaskCompleted {
			c.hasCompleted = true
		}
		prev := newestTask[t.SessionKey]
		if prev == nil || taskActivityTime(t).After(taskActivityTime(prev)) {
			newestTask[t.SessionKey] = t
		}
	}

	for key, t := range newestTask {
		c := cands[key]
		if c == nil {
			continue
		}
		// Never resurrect cleared aliases from historical TaskRecord.Alias; live aliases live in s.sessions / s.aliases.
		if canonicalRoleStem(t.Alias) != "" {
			c.hadNamedRole = true
		}
		if c.cwd == "" && t.Cwd != "" {
			c.cwd = t.Cwd
		}
		if c.model == "" && t.Model != "" {
			c.model = t.Model
		}
		if t.Sandbox != "" {
			c.sandbox = t.Sandbox
		}
		if c.mode == "" && t.Mode != "" {
			c.mode = t.Mode
		}
		if t.IsImage || len(t.GeneratedImages) > 0 {
			c.isImage = true
			c.generatedImages = t.GeneratedImages
		}
		if ts := taskActivityTime(t); !ts.IsZero() {
			c.lastActive = ts
		}
	}

	for key, alias := range s.aliases {
		c := ensureCand(key)
		if c == nil {
			continue
		}
		if c.alias == "" {
			c.alias = alias
		}
		if c.cwd == "" {
			c.cwd = s.aliasCwds[key]
		}
		if c.mode == "" {
			c.mode = ModeHistory
		}
	}

	for key, c := range cands {
		c.pluginOwned = s.isOwnedLocked(key, c.sess)
	}

	reqCwd := strings.TrimSpace(req.Cwd)

	// Tier 1: Exact alias match.
	if reqAlias := strings.TrimSpace(req.Alias); reqAlias != "" {
		var best *reuseCandidate
		for _, c := range cands {
			if c.busy || c.alias == "" || !strings.EqualFold(c.alias, reqAlias) {
				continue
			}
			if req.AttachHot {
				if c.mode != ModeHot {
					continue
				}
				if reqCwd != "" && c.cwd != "" && !sameWorkspacePath(reqCwd, c.cwd) {
					continue
				}
			} else {
				if !c.pluginOwned || c.mode == ModeHot {
					continue
				}
				if !workspacesVerifiedMatch(reqCwd, c.cwd) {
					continue
				}
			}
			if best == nil || candidateOutranks(c, false, false, best, false, false) {
				best = c
			}
		}
		if best != nil {
			info := best.toSessionInfo()
			info.Agent = req.Agent
			return info, best.mode != ModeHot, true
		}
	}

	if req.AttachHot || window <= 0 || reqCwd == "" {
		return SessionInfo{}, false, false
	}

	// Tier 2: Short-window same-workspace auto-reuse for the same job stream.
	reqIsImage := isImageDispatchRequest(req)
	reqSandbox := normalizeSandbox(req.Sandbox)
	reqRole := canonicalRoleStem(req.Alias)

	var best *reuseCandidate
	var bestStem, bestExactSandbox bool

	for _, c := range cands {
		if c.busy || !c.pluginOwned || !c.hasCompleted || c.mode == ModeHot {
			continue
		}
		if c.alias == "" && c.hadNamedRole {
			// Session's named role alias was cleared/superseded by a newer session; do not impersonate an unnamed stream.
			continue
		}
		if c.sess != nil && c.sess.Mode == ModeHistory && c.sess.Source == "exec" {
			continue
		}
		if c.cwd == "" || !sameWorkspacePath(reqCwd, c.cwd) {
			continue
		}
		if c.lastActive.IsZero() || now.Sub(c.lastActive) > window {
			continue
		}
		if req.Model != "" && c.model != "" && !strings.EqualFold(req.Model, c.model) {
			continue
		}

		stemMatch, aliasCompat := aliasesCompatibleForReuse(c.alias, req.Alias)
		if !aliasCompat {
			continue
		}

		if reqIsImage != c.isImage {
			if c.isImage && !reqIsImage && reqSandbox == "read-only" &&
				(stemMatch || (reqRole == "" && (looksLikeImageEditPrompt(req.Prompt) || sharesImageAttachment(req.Images, c.generatedImages)))) {
				// Allow natural follow-up tweak to a recent image-generation thread.
			} else {
				continue
			}
		}

		candSandbox := normalizeSandbox(c.sandbox)
		exactSandbox := candSandbox == reqSandbox
		if !sandboxTransitionCompatible(candSandbox, reqSandbox, stemMatch, c.alias, reqRole) {
			continue
		}

		if best == nil || candidateOutranks(c, stemMatch, exactSandbox, best, bestStem, bestExactSandbox) {
			best = c
			bestStem = stemMatch
			bestExactSandbox = exactSandbox
		}
	}

	if best == nil {
		return SessionInfo{}, false, false
	}
	info := best.toSessionInfo()
	info.Agent = req.Agent
	return info, true, true
}

func workspacesVerifiedMatch(reqCwd, candCwd string) bool {
	reqCwd = strings.TrimSpace(reqCwd)
	candCwd = strings.TrimSpace(candCwd)
	if reqCwd == "" || candCwd == "" {
		return false
	}
	return sameWorkspacePath(reqCwd, candCwd)
}

func candidateOutranks(a *reuseCandidate, aStem, aSandbox bool, b *reuseCandidate, bStem, bSandbox bool) bool {
	if aStem != bStem {
		return aStem
	}
	if aSandbox != bSandbox {
		return aSandbox
	}
	if !a.lastActive.Equal(b.lastActive) {
		return a.lastActive.After(b.lastActive)
	}
	return a.key > b.key
}

func normalizeSandbox(sb string) string {
	sb = strings.ToLower(strings.TrimSpace(sb))
	if sb == "" {
		return "read-only"
	}
	return sb
}

func sandboxTransitionCompatible(prevSandbox, nextSandbox string, stemMatch bool, prevAlias, nextRole string) bool {
	if prevSandbox == nextSandbox {
		return true
	}
	// Diagnose/read-only -> edit/workspace-write escalation keeps loaded repo context.
	if prevSandbox == "read-only" && nextSandbox == "workspace-write" {
		return nextRole != "role:review"
	}
	// Coding -> read-only: keep independent review clean-room unless explicitly continuing the same stem or both unnamed.
	if prevSandbox == "workspace-write" && nextSandbox == "read-only" {
		if nextRole == "role:review" && !stemMatch {
			return false
		}
		return stemMatch || (canonicalRoleStem(prevAlias) == "" && nextRole == "")
	}
	return stemMatch
}

func isImageDispatchRequest(req DispatchRequest) bool {
	if strings.TrimSpace(req.OutputDir) != "" || strings.TrimSpace(req.OutputFile) != "" {
		return true
	}
	return canonicalRoleStem(req.Alias) == "role:image"
}

func looksLikeImageEditPrompt(prompt string) bool {
	lower := strings.ToLower(prompt)
	for _, kw := range []string{"image_gen", "生图", "改图", "这张图", "画面", "配色", "背景", "插画", "海报", "logo", "regenerate image"} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func sharesImageAttachment(reqImages, prevGenerated []string) bool {
	if len(reqImages) == 0 || len(prevGenerated) == 0 {
		return false
	}
	for _, a := range reqImages {
		for _, b := range prevGenerated {
			if a != "" && b != "" && sameWorkspacePath(a, b) {
				return true
			}
		}
	}
	return false
}

// sameWorkspacePath verifies directory identity safely across symlinks/junctions when
// paths exist on disk (`os.SameFile` / `filepath.EvalSymlinks`), falling back to
// non-collapsing slash/case normalization for synthetic paths without folding `..`
// across unverified parent symlinks.
func sameWorkspacePath(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	if fiA, errA := os.Stat(a); errA == nil {
		if fiB, errB := os.Stat(b); errB == nil {
			return os.SameFile(fiA, fiB)
		}
	}
	na, winA := cleanSyntheticPath(a)
	nb, winB := cleanSyntheticPath(b)
	if na == "" || nb == "" {
		return false
	}
	if winA || winB || runtime.GOOS == "windows" {
		return strings.EqualFold(na, nb)
	}
	return na == nb
}

func cleanSyntheticPath(p string) (string, bool) {
	if abs, err := filepath.Abs(p); err == nil {
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			p = real
		}
	}
	isWin := runtime.GOOS == "windows" ||
		(len(p) >= 2 && ((p[0] >= 'A' && p[0] <= 'Z') || (p[0] >= 'a' && p[0] <= 'z')) && p[1] == ':') ||
		strings.HasPrefix(p, `\\`)
	if isWin {
		p = strings.ReplaceAll(p, `\`, `/`)
	}
	prefix := ""
	if strings.HasPrefix(p, "//") {
		prefix = "//"
		p = strings.TrimLeft(p, "/")
	} else if strings.HasPrefix(p, "/") {
		prefix = "/"
		p = strings.TrimLeft(p, "/")
	}
	parts := strings.Split(p, "/")
	out := parts[:0]
	for _, seg := range parts {
		if seg == "" || seg == "." {
			continue
		}
		// Keep `..` intact when EvalSymlinks could not verify intermediate directories
		// so symlinked parents (`link/..`) are never falsely folded together.
		out = append(out, seg)
	}
	res := prefix + strings.Join(out, "/")
	if res == "" && prefix != "" {
		res = prefix
	}
	return res, isWin
}

// aliasesCompatibleForReuse ensures two dispatches belong to the same task stream:
// - Both unnamed/generic (`stemE == "" && stemR == ""`) -> compatible unnamed stream.
// - Both named with matching role stem (`gpt-review-v0310` -> `gpt-review-v0310-r2` / `codex-recheck`) -> stemMatch.
// - One named role and one unnamed, or two distinct named roles -> NOT compatible (prevents context bleed).
func aliasesCompatibleForReuse(existingAlias, reqAlias string) (stemMatch bool, compatible bool) {
	ea := strings.TrimSpace(existingAlias)
	ra := strings.TrimSpace(reqAlias)
	if ea != "" && strings.EqualFold(ea, ra) {
		return true, true
	}
	stemE := canonicalRoleStem(ea)
	stemR := canonicalRoleStem(ra)
	if stemE == "" && stemR == "" {
		return false, true
	}
	if stemE == "" || stemR == "" {
		return false, false
	}
	if stemE == stemR {
		return true, true
	}
	return false, false
}

// canonicalRoleStem strips agent prefixes and version/round/retry noise from an alias
// and maps common single-word intents into canonical role buckets.
func canonicalRoleStem(alias string) string {
	s := strings.ToLower(strings.TrimSpace(alias))
	if s == "" {
		return ""
	}
	var norm strings.Builder
	prevDash := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' || c == ' ' || c == '/' || c == ':' || c == '-' {
			if !prevDash && norm.Len() > 0 {
				norm.WriteByte('-')
				prevDash = true
			}
			continue
		}
		norm.WriteByte(c)
		prevDash = false
	}
	raw := strings.Trim(norm.String(), "-")
	if raw == "" {
		return ""
	}
	tokens := strings.Split(raw, "-")
	for len(tokens) > 0 && (isGenericAgentToken(tokens[0]) || isRoundOrVersionToken(tokens[0])) {
		tokens = tokens[1:]
	}
	for len(tokens) > 0 && (isRoundOrVersionToken(tokens[len(tokens)-1]) || isAllDigits(tokens[len(tokens)-1])) {
		if len(tokens) == 1 && !isGenericAgentToken(tokens[0]) && !isRoundOrVersionToken(tokens[0]) {
			break
		}
		tokens = tokens[:len(tokens)-1]
	}
	filtered := tokens[:0]
	for _, tok := range tokens {
		if isVersionToken(tok) || isGenericAgentToken(tok) {
			continue
		}
		filtered = append(filtered, tok)
	}
	if len(filtered) == 0 {
		return ""
	}
	if len(filtered) == 1 {
		if bucket := roleBucket(filtered[0]); bucket != "" {
			return bucket
		}
	} else {
		if bucket := compoundRoleBucket(filtered); bucket != "" {
			return bucket
		}
	}
	return strings.Join(filtered, "-")
}

func isGenericAgentToken(tok string) bool {
	switch tok {
	case "codex", "gpt", "openai", "pi", "omp", "agent", "worker", "session", "task", "main", "default":
		return true
	default:
		return false
	}
}

func isVersionToken(tok string) bool {
	if len(tok) >= 2 && tok[0] == 'v' && tok[1] >= '0' && tok[1] <= '9' {
		for i := 1; i < len(tok); i++ {
			c := tok[i]
			if (c < '0' || c > '9') && c != '.' {
				return false
			}
		}
		return true
	}
	return false
}

func isRoundOrVersionToken(tok string) bool {
	if isVersionToken(tok) {
		return true
	}
	switch tok {
	case "retry", "again", "followup", "cont", "continue", "next", "second", "third", "final", "latest", "new":
		return true
	}
	for _, pfx := range []string{"r", "round", "pass", "step", "turn", "try", "retry", "part"} {
		if strings.HasPrefix(tok, pfx) && isAllDigits(tok[len(pfx):]) && len(tok) > len(pfx) {
			return true
		}
	}
	return false
}

func isAllDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func roleBucket(tok string) string {
	switch tok {
	case "review", "reviewer", "audit", "auditor", "check", "recheck", "verify", "verifier", "inspect", "qa":
		return "role:review"
	case "fix", "bugfix", "hotfix", "patch", "impl", "implement", "code", "coder", "dev", "edit", "refactor":
		return "role:code"
	case "debug", "diag", "diagnose", "investigate", "triage":
		return "role:debug"
	case "img", "image", "draw", "art", "illustrate", "genimg", "poster":
		return "role:image"
	default:
		return ""
	}
}

func compoundRoleBucket(tokens []string) string {
	last := roleBucket(tokens[len(tokens)-1])
	if last == "" {
		return ""
	}
	if len(tokens) == 2 {
		switch tokens[0] {
		case "code", "diff", "pr", "repo", "full", "quick", "strict", "deep", "bug", "hot", "live":
			if tokens[0] == "code" && last == "role:review" {
				return "role:review"
			}
			if (tokens[0] == "bug" || tokens[0] == "hot") && last == "role:code" {
				return "role:code"
			}
			if tokens[0] == "diff" || tokens[0] == "pr" || tokens[0] == "repo" ||
				tokens[0] == "full" || tokens[0] == "quick" || tokens[0] == "strict" || tokens[0] == "deep" || tokens[0] == "live" {
				return last
			}
		}
	}
	return ""
}
