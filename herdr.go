package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type Layout struct {
	mutex                               sync.Mutex
	workspace, splittablePane, tabGroup string
}
type Panel struct {
	DeletePending bool              `json:",omitempty"`
	Siblings      map[string]string `json:"Peers,omitempty"`
	Decisions     []string          `json:",omitempty"`
	TerminalID    string            `json:"Terminal,omitempty"`
	CodexThreadID string            `json:"CodexID,omitempty"`
	Recheck       bool
	PendingResult string `json:"Pending"`
	BaseRevision  string `json:"Revision"`
	Role          string
	Provider      string
	AgentName     string `json:"Name"`
	Workspace     string
	PaneID        string `json:"Pane"`
	State         string
	Dir           string
	path          string
}
type PaneID struct {
	ID string `json:"pane_id"`
}
type HerdrAgent struct {
	TerminalID       string                              `json:"terminal_id"`
	Provider         string                              `json:"agent"`
	InteractiveReady bool                                `json:"interactive_ready"`
	LaunchPending    bool                                `json:"launch_pending"`
	StateChangeSeq   uint64                              `json:"state_change_seq"`
	CompletionSeq    uint64                              `json:"completion_seq"`
	Session          struct{ Agent, Kind, Value string } `json:"agent_session"`
	Dir              string                              `json:"cwd"`
	Name             string                              `json:"name"`
	PaneID           string                              `json:"pane_id"`
	Status           string                              `json:"agent_status"`
}
type HerdrResponse struct {
	Result struct {
		Workspace struct {
			ID string `json:"workspace_id"`
		} `json:"workspace"`
		Root  PaneID     `json:"root_pane"`
		Pane  PaneID     `json:"pane"`
		Agent HerdrAgent `json:"agent"`
		Read  struct {
			Pane string `json:"pane_id"`
			Text string `json:"text"`
		} `json:"read"`
	} `json:"result"`
}

func herdr(ctx context.Context, a ...string) (HerdrResponse, error) {
	var r HerdrResponse
	if os.Getenv("HERDR_ENV") != "1" {
		return r, errors.New("start Herdr first, then run kitchen inside a Herdr pane")
	}
	raw, e := runCommand(ctx, ".", append([]string{envOr("HERDR_BIN_PATH", "herdr")}, a...)...)
	if e != nil {
		return r, e
	}
	switch a[0] + " " + a[1] {
	case "workspace create", "tab create", "pane split", "agent get", "agent prompt", "agent read":
		if e = json.Unmarshal([]byte(raw), &r); e != nil {
			return r, fmt.Errorf("Herdr %s %s: %w", a[0], a[1], e)
		}
	}
	return r, nil
}
func checkHerdr(ctx context.Context) error { _, e := herdr(ctx, "workspace", "list"); return e }
func (j *Run) openPanel(ctx context.Context, dir string, p *Panel) error {
	l := &j.layout
	l.mutex.Lock()
	defer l.mutex.Unlock()
	label := p.Role + " · " + p.Provider
	if len(j.Repositories) > 0 && filepath.Dir(dir) != j.path("trees") {
		label = p.Role + " · " + filepath.Base(dir) + " · " + p.Provider
	}
	group := "Integration"
	switch {
	case p.Role == "designer":
		group = "Design"
	case isWorker(p.Role):
		group = "Workers"
	case isCheck(p.Role):
		group = fmt.Sprintf("Checks %d.%d", j.BaseUpdates, j.Round+1)

	}
	switch {
	case l.workspace == "":
		title := fmt.Sprintf("Kitchen · %s · %s", filepath.Base(j.Dir), j.ID[len(j.ID)-8:])
		r, e := herdr(ctx, "workspace", "create", "--label", title, "--cwd", dir, "--no-focus")
		if e != nil {
			return e
		}
		l.workspace = r.Result.Workspace.ID
		p.PaneID = r.Result.Root.ID
		l.splittablePane = p.PaneID
		l.tabGroup = group
		fmt.Printf("  %s  [%s]\n", title, l.workspace)
	case l.splittablePane != "" && group == l.tabGroup:
		r, e := herdr(ctx, "pane", "split", l.splittablePane, "--direction", "right", "--cwd", dir, "--no-focus")
		if e != nil {
			return e
		}
		p.PaneID = r.Result.Pane.ID
		l.splittablePane = ""
	default:
		r, e := herdr(ctx, "tab", "create", "--workspace", l.workspace, "--label", group+" · "+label, "--cwd", dir, "--no-focus")
		if e != nil {
			return e
		}
		p.PaneID = r.Result.Root.ID
		l.splittablePane = p.PaneID
		l.tabGroup = group
	}
	p.Workspace = l.workspace
	if p.Workspace == "" || p.PaneID == "" {
		return errors.New("Herdr did not return workspace and pane IDs")
	}
	_, e := herdr(ctx, "pane", "rename", p.PaneID, label)
	return e
}
func (p *Panel) herdrAgent(ctx context.Context) (HerdrAgent, error) {
	r, e := herdr(ctx, "agent", "get", p.AgentName)
	if e != nil {
		return HerdrAgent{}, e
	}
	a := r.Result.Agent
	return a, p.confirmIdentity(a)
}
func (p *Panel) confirmIdentity(a HerdrAgent) error {
	if a.PaneID != p.PaneID || a.Name != p.AgentName || a.Provider != p.Provider || (p.TerminalID != "" && a.TerminalID != p.TerminalID) ||
		(p.Dir != "" && a.Dir != "" && !sameDir(a.Dir, p.Dir)) {
		return fmt.Errorf("Herdr agent identity changed for %s", p.AgentName)
	}
	p.TerminalID = a.TerminalID
	if s := a.Session; p.Provider == "codex" && s.Agent == "codex" && s.Kind == "id" && s.Value != "" {
		if p.CodexThreadID != "" && p.CodexThreadID != s.Value {
			return fmt.Errorf("Codex session changed for %s", p.AgentName)
		}
		p.CodexThreadID = s.Value
	}
	return nil
}
func (p *Panel) agentStatus(ctx context.Context) (string, error) {
	a, e := p.herdrAgent(ctx)
	return a.Status, e
}
func (p *Panel) interrupt() {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if s, e := p.agentStatus(ctx); e == nil && s == "working" {
		_, _ = herdr(ctx, "agent", "send-keys", p.AgentName, "esc")
	}
}
func openPanels(j *Run) []Panel {
	return panelRecords(j, false)
}
func panelRecords(j *Run, closed bool) []Panel {
	paths, _ := filepath.Glob(j.path("panel-*.json"))
	var result []Panel
	for _, path := range paths {
		var p Panel
		if b, e := os.ReadFile(path); e == nil && json.Unmarshal(b, &p) == nil && (p.State == "closed") == closed {
			p.path = path
			result = append(result, p)
		}
	}
	return result
}
func printPanels(j *Run) {
	for _, p := range openPanels(j) {
		fmt.Printf("  %-19s %-6s %-12s %-12s %s\n", p.Role, p.Provider, p.PaneID, p.State, j.roleLabel(p.Role)+p.AgentName)
	}
}
func focusAgent(ctx context.Context, id, role string) error {
	j, e := loadRun(id)
	if e != nil {
		return e
	}
	ps := openPanels(j)
	for i := len(ps) - 1; i >= 0; i-- {
		p := ps[i]
		if p.Role == role || p.AgentName == role {
			if _, e = p.agentStatus(ctx); e != nil {
				return e
			}
			_, e = herdr(ctx, "agent", "focus", p.AgentName)
			return e
		}
	}
	return fmt.Errorf("no panel for %s, see kitchen status %s", role, id)
}
func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

const handoffGrace = 30 * time.Second

func (p *Panel) setState(state string) error {
	if p.State == state {
		return nil
	}
	p.State = state
	return saveJSON(p.path, p)
}

func (j *Run) agentFlags(provider, effort string) ([]string, error) {
	switch provider {
	case "claude":
		return []string{"--dangerously-skip-permissions", "--model", j.Config.ClaudeModel, "--effort", effort}, nil
	case "codex":
		return []string{"--dangerously-bypass-approvals-and-sandbox", "--model", j.Config.CodexModel, "-c", "model_reasoning_effort=" + effort}, nil
	}
	return nil, errors.New("invalid agent provider")
}

func handoffInstructions(schema, result string) string {
	// The TUI's final screen and the ready state alone cannot prove completion.
	return fmt.Sprintf(`

Keep this interactive session updated with short progress messages. When finished, write exactly one JSON object matching this schema to the absolute path below. This external Kitchen handoff is required even for read-only roles. Write it as the last action, then give a brief visible summary and wait. Do not type commands in other panes.
Schema: %s
Result file: %s
`, schema, result)
}

func (j *Run) claimPanel(ctx context.Context, dir, role, provider, key, stem string, session Panel) (p Panel, reused bool, err error) {
	if old, ok := j.reusablePanel(ctx, role, dir); ok && old.Provider == provider {
		if session.AgentName != "" && (old.AgentName != session.AgentName || old.PaneID != session.PaneID) {
			return p, false, errors.New("original agent changed during decision")
		}
		return old, true, nil
	}
	if session.AgentName != "" {
		return p, false, errors.New("original worker unavailable, refusing to replace an agent during a decision")
	}
	p = Panel{Role: role, Provider: provider, AgentName: "k-" + role + "-" + key, Dir: dir, path: j.path("panel-" + stem + ".json")}
	if len(p.AgentName) > 32 {
		p.AgentName = "k-" + key
	}
	return p, false, j.openPanel(ctx, dir, &p)
}

func (p *Panel) startAgent(ctx context.Context, flags []string) error {
	args := append([]string{"agent", "start", p.AgentName, "--kind", p.Provider, "--pane", p.PaneID, "--timeout", "60000", "--"}, flags...)
	for attempt := 0; ; attempt++ {
		_, err := herdr(ctx, args...)
		if err == nil {
			return nil
		}
		startedButBlocked := strings.Contains(err.Error(), "agent_not_ready")
		paneBusy := strings.Contains(err.Error(), "agent_pane_busy")
		if startedButBlocked {
			return nil
		}
		if !paneBusy || attempt >= 20 {
			return err
		}
		if err = sleep(ctx, time.Second); err != nil {
			return err
		}
	}
}

func (p *Panel) awaitHandoff(ctx context.Context, out any) error {
	var idleSince time.Time
	for {
		state, err := p.agentStatus(ctx)
		if err != nil {
			return err
		}
		if state == "blocked" {
			return errDialog
		}
		if err = p.setState(state); err != nil {
			return err
		}
		if state != "idle" && state != "done" {
			idleSince = time.Time{}
		} else {
			data, err := os.ReadFile(p.PendingResult)
			if err == nil {
				if err = decodeStrict(data, out); err != nil {
					return fmt.Errorf("invalid handoff %s: %w", p.PendingResult, err)
				}
				return nil
			}
			if !os.IsNotExist(err) {
				return err
			}
			if idleSince.IsZero() {
				idleSince = time.Now()
			} else if time.Since(idleSince) >= handoffGrace {
				return errors.New("agent settled without a handoff. Orchestrator must inspect before using resume --retry-missing")
			}
		}
		if err = sleep(ctx, 1500*time.Millisecond); err != nil {
			return err
		}
	}
}

func (j *Run) agentTurn(ctx context.Context, dir, name, provider, effort, prompt, schema string, out any, session *Panel) (err error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(j.Config.TimeoutMinutes)*time.Minute)
	defer cancel()
	flags, err := j.agentFlags(provider, effort)
	if err != nil {
		return err
	}
	var random [6]byte
	if _, err = rand.Read(random[:]); err != nil {
		return err
	}
	key := hex.EncodeToString(random[:])
	stem := fmt.Sprintf("%d-%s-%s", time.Now().UnixNano(), name, key)
	task := j.path(stem + ".md")
	result := j.path(stem + ".json")
	if err = os.WriteFile(task, []byte(agentRules+prompt+handoffInstructions(schema, result)), 0600); err != nil {
		return err
	}
	p, reused, err := j.claimPanel(ctx, dir, name, provider, key, stem, *session)
	if err != nil {
		return err
	}
	p.Siblings = session.Siblings
	p.Decisions = session.Decisions
	if err = p.setState("starting"); err != nil {
		return err
	}
	fmt.Printf("  → %-18s %s · %s · %s\n", name, provider, p.PaneID, p.AgentName)
	submitted := false
	defer func() {
		if err != nil {
			if submitted && ctx.Err() != nil {
				p.interrupt()
			}
			_ = p.setState("stopped")
			err = fmt.Errorf("%s in %s (%s): %w", name, p.PaneID, p.AgentName, err)
		}
	}()
	if !reused {
		if err = p.startAgent(ctx, flags); err != nil {
			return err
		}
	}
	ready, err := p.waitReady(ctx, !reused)
	if err != nil {
		return err
	}
	p.PendingResult = result
	p.Recheck = j.Phase == "confirming decisions"
	if isWorker(name) {
		if p.BaseRevision, err = git(ctx, dir, "rev-parse", "HEAD"); err != nil {
			return err
		}
	}
	if err = p.setState("submitting"); err != nil {
		return err
	}
	submitted = true
	if err = p.deliver(ctx, ready, assignmentPrompt(name, task)); err != nil {
		return err
	}
	if err = p.setState("sent"); err != nil {
		return err
	}
	if err = p.awaitHandoff(ctx, out); err != nil {
		return err
	}
	p.PendingResult = ""
	*session = p
	if status, _ := handoffResult(out); status == "ASK" && strings.Contains(schema, `"ASK"`) {
		return p.setState("waiting-chef")
	}
	return p.setState("finished")
}

func (j *Run) closePanels(ctx context.Context, discard bool) error {
	for _, p := range openPanels(j) {
		if e := j.closePanel(ctx, &p, discard); e != nil {
			return e
		}
	}
	return nil
}

func (j *Run) reusablePanel(ctx context.Context, role, dir string) (Panel, bool) {
	ps := openPanels(j)
	for i := len(ps) - 1; i >= 0; i-- {
		p := ps[i]
		if p.PendingResult != "" || p.Role != role || p.Dir == "" || j.treeGroup(p.Dir) == "" || (dir != "" && dir != p.Dir) {
			continue
		}
		if s, e := p.agentStatus(ctx); e == nil && (s == "idle" || s == "done") {
			return p, true
		}
	}
	return Panel{}, false
}
func (j Target) workerTree(ctx context.Context, role, sha string) (string, error) {
	if p, ok := j.reusablePanel(ctx, role, ""); ok && j.owns(p.Dir) {
		dir := p.Dir
		head, e := git(ctx, dir, "rev-parse", "HEAD")
		if e == nil {
			if _, e = git(ctx, dir, "symbolic-ref", "-q", "HEAD"); e == nil {
				return "", errors.New("worker switched to a named branch")
			}
			if head == sha {
				return dir, nil
			}
			if _, e = git(ctx, dir, "merge-base", "--is-ancestor", head, sha); e == nil {
				if status, e := git(ctx, dir, "status", "--porcelain"); e == nil && status == "" {
					if _, e = git(ctx, dir, "merge", "--ff-only", sha); e != nil {
						return "", e
					}
					return dir, nil
				}
			}
		}
	}
	return j.newTree(ctx, role, sha)
}
