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

type layout struct {
	mu                     sync.Mutex
	workspace, half, group string
}
type panel struct {
	DeletePending                                     bool              `json:",omitempty"`
	Peers                                             map[string]string `json:",omitempty"`
	Terminal                                          string            `json:",omitempty"`
	CodexID                                           string            `json:",omitempty"`
	Assignments                                       []string          `json:",omitempty"`
	Recheck                                           bool
	Pending, Revision                                 string
	Role, Provider, Name, Workspace, Pane, State, Dir string
	path                                              string
}
type paneID struct {
	ID string `json:"pane_id"`
}
type agentInfo struct {
	Terminal   string                              `json:"terminal_id"`
	Kind       string                              `json:"agent"`
	Ready      bool                                `json:"interactive_ready"`
	Launching  bool                                `json:"launch_pending"`
	Sequence   uint64                              `json:"state_change_seq"`
	Completion uint64                              `json:"completion_seq"`
	Session    struct{ Agent, Kind, Value string } `json:"agent_session"`
	Dir        string                              `json:"cwd"`
	Name       string                              `json:"name"`
	Pane       string                              `json:"pane_id"`
	State      string                              `json:"agent_status"`
}
type response struct {
	Result struct {
		Workspace struct {
			ID string `json:"workspace_id"`
		} `json:"workspace"`
		Root  paneID    `json:"root_pane"`
		Pane  paneID    `json:"pane"`
		Agent agentInfo `json:"agent"`
		Read  struct {
			Pane string `json:"pane_id"`
			Text string `json:"text"`
		} `json:"read"`
	} `json:"result"`
}

func herdr(ctx context.Context, a ...string) (response, error) {
	var r response
	if os.Getenv("HERDR_ENV") != "1" {
		return r, errors.New("start Herdr first, then run kitchen inside a Herdr pane")
	}
	raw, e := command(ctx, ".", append([]string{env("HERDR_BIN_PATH", "herdr")}, a...)...)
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
func (j *Job) openPanel(ctx context.Context, dir string, p *panel) error {
	l := &j.panes
	l.mu.Lock()
	defer l.mu.Unlock()
	label := p.Role + " · " + p.Provider
	if len(j.Repositories) > 0 && filepath.Dir(dir) != j.path("trees") {
		label = p.Role + " · " + filepath.Base(dir) + " · " + p.Provider
	}
	group := "Integration"
	switch {
	case p.Role == "designer":
		group = "Design"
	case strings.HasPrefix(p.Role, "worker-"):
		group = "Workers"
	case strings.HasPrefix(p.Role, "r"):
		group = fmt.Sprintf("Checks %d.%d", j.Refreshes, j.Round+1)

	}
	switch {
	case l.workspace == "":
		title := fmt.Sprintf("Kitchen · %s · %s", filepath.Base(j.Repo), j.ID[len(j.ID)-8:])
		r, e := herdr(ctx, "workspace", "create", "--label", title, "--cwd", dir, "--no-focus")
		if e != nil {
			return e
		}
		l.workspace = r.Result.Workspace.ID
		p.Pane = r.Result.Root.ID
		l.half = p.Pane
		l.group = group
		fmt.Printf("  %s  [%s]\n", title, l.workspace)
	case l.half != "" && group == l.group:
		r, e := herdr(ctx, "pane", "split", l.half, "--direction", "right", "--cwd", dir, "--no-focus")
		if e != nil {
			return e
		}
		p.Pane = r.Result.Pane.ID
		l.half = ""
	default:
		r, e := herdr(ctx, "tab", "create", "--workspace", l.workspace, "--label", group+" · "+label, "--cwd", dir, "--no-focus")
		if e != nil {
			return e
		}
		p.Pane = r.Result.Root.ID
		l.half = p.Pane
		l.group = group
	}
	p.Workspace = l.workspace
	if p.Workspace == "" || p.Pane == "" {
		return errors.New("Herdr did not return workspace and pane IDs")
	}
	_, e := herdr(ctx, "pane", "rename", p.Pane, label)
	return e
}
func (p *panel) inspect(ctx context.Context) (agentInfo, error) {
	r, e := herdr(ctx, "agent", "get", p.Name)
	if e != nil {
		return agentInfo{}, e
	}
	a := r.Result.Agent
	return a, p.identify(a)
}
func (p *panel) identify(a agentInfo) error {
	if a.Pane != p.Pane || a.Name != p.Name || a.Kind != p.Provider || (p.Terminal != "" && a.Terminal != p.Terminal) ||
		(p.Dir != "" && a.Dir != "" && !sameDir(a.Dir, p.Dir)) {
		return fmt.Errorf("Herdr agent identity changed for %s", p.Name)
	}
	p.Terminal = a.Terminal
	if s := a.Session; p.Provider == "codex" && s.Agent == "codex" && s.Kind == "id" && s.Value != "" {
		if p.CodexID != "" && p.CodexID != s.Value {
			return fmt.Errorf("Codex session changed for %s", p.Name)
		}
		p.CodexID = s.Value
	}
	return nil
}
func (p *panel) observe(ctx context.Context) (string, error) {
	a, e := p.inspect(ctx)
	return a.State, e
}
func (p *panel) interrupt() {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if s, e := p.observe(ctx); e == nil && s == "working" {
		_, _ = herdr(ctx, "agent", "send-keys", p.Name, "esc")
	}
}
func panels(j *Job) []panel {
	return panelRecords(j, false)
}
func panelRecords(j *Job, closed bool) []panel {
	paths, _ := filepath.Glob(j.path("panel-*.json"))
	var result []panel
	for _, path := range paths {
		var p panel
		if b, e := os.ReadFile(path); e == nil && json.Unmarshal(b, &p) == nil && (p.State == "closed") == closed {
			p.path = path
			result = append(result, p)
		}
	}
	return result
}
func printPanels(j *Job) {
	for _, p := range panels(j) {
		fmt.Printf("  %-19s %-6s %-12s %-12s %s\n", p.Role, p.Provider, p.Pane, p.State, j.roleLabel(p.Role)+p.Name)
	}
}
func focus(ctx context.Context, id, role string) error {
	j, e := load(id)
	if e != nil {
		return e
	}
	ps := panels(j)
	for i := len(ps) - 1; i >= 0; i-- {
		p := ps[i]
		if p.Role == role || p.Name == role {
			if _, e = p.observe(ctx); e != nil {
				return e
			}
			_, e = herdr(ctx, "agent", "focus", p.Name)
			return e
		}
	}
	return fmt.Errorf("no panel for %s, see kitchen status %s", role, id)
}
func delay(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
func (j *Job) agentTurn(ctx context.Context, dir, name, provider, effort, prompt, schema string, out any, session *panel) (err error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(j.Config.Minutes)*time.Minute)
	defer cancel()
	var b [6]byte
	if _, e := rand.Read(b[:]); e != nil {
		return e
	}

	key := hex.EncodeToString(b[:])
	p := panel{Role: name, Provider: provider, Name: "k-" + name + "-" + key}
	if len(p.Name) > 32 {
		p.Name = "k-" + key
	}
	stem := fmt.Sprintf("%d-%s-%s", time.Now().UnixNano(), name, key)
	path := j.path("panel-" + stem + ".json")
	task := j.path(stem + ".md")
	result := j.path(stem + ".json")
	// The TUI's final screen and the ready state alone cannot prove completion.
	instructions := rules + prompt + fmt.Sprintf(`

Keep this interactive session updated with short progress messages. When finished, write exactly one JSON object matching this schema to the absolute path below. This external Kitchen handoff is required even for read-only roles. Write it as the last action, then give a brief visible summary and wait. Do not type commands in other panes.
Schema: %s
Result file: %s
`, schema, result)
	if e := os.WriteFile(task, []byte(instructions), 0600); e != nil {
		return e
	}
	var flags []string
	switch provider {
	case "claude":
		model := j.Config.Claude

		flags = []string{"--dangerously-skip-permissions", "--model", model, "--effort", effort}
	case "codex":
		flags = []string{"--dangerously-bypass-approvals-and-sandbox", "--model", j.Config.Codex, "-c", "model_reasoning_effort=" + effort}
	default:
		return errors.New("invalid agent provider")
	}
	p.Dir = dir
	reuse := false
	if old, ok := j.reusable(ctx, name, dir); ok && old.Provider == provider {
		if session.Name != "" && (old.Name != session.Name || old.Pane != session.Pane) {
			return errors.New("original agent changed during decision")
		}
		p = old
		path = old.path
		reuse = true
	} else if session.Name != "" {
		return errors.New("original worker unavailable, refusing to replace an agent during a decision")
	} else if e := j.openPanel(ctx, dir, &p); e != nil {
		return e
	}
	p.Peers = session.Peers
	update := func(state string) error {
		if p.State == state {
			return nil
		}
		p.State = state
		return save(path, p)
	}
	if e := update("starting"); e != nil {
		return e
	}
	fmt.Printf("  → %-18s %s · %s · %s\n", name, provider, p.Pane, p.Name)
	submitted := false
	defer func() {
		if err != nil {
			if submitted && ctx.Err() != nil {
				p.interrupt()
			}
			_ = update("stopped")
			err = fmt.Errorf("%s in %s (%s): %w", name, p.Pane, p.Name, err)
		}
	}()
	args := append([]string{"agent", "start", p.Name, "--kind", provider, "--pane", p.Pane, "--timeout", "60000", "--"}, flags...)
	for attempt := 0; !reuse; attempt++ {
		_, e := herdr(ctx, args...)
		if e == nil {
			break
		}
		if strings.Contains(e.Error(), "agent_not_ready") {
			break
		}
		if !strings.Contains(e.Error(), "agent_pane_busy") || attempt >= 20 {
			return e
		}
		if e = delay(ctx, time.Second); e != nil {
			return e
		}
	}
	ready, e := p.waitReady(ctx, !reuse)
	if e != nil {
		return e
	}
	p.Pending = result
	p.Recheck = j.Phase == "confirming decisions"
	if strings.HasPrefix(name, "worker-") {
		p.Revision, e = git(ctx, dir, "rev-parse", "HEAD")
		if e != nil {
			return e
		}
	}
	if provider == "codex" {
		p.Assignments = append(p.Assignments, filepath.Base(task))
	}
	if e = update("submitting"); e != nil {
		return e
	}
	submitted = true
	if e = p.deliver(ctx, ready, assignmentPrompt(name, task)); e != nil {
		return e
	}
	if e = update("sent"); e != nil {
		return e
	}
	var idleSince time.Time
	for {
		state, e := p.observe(ctx)
		if e != nil {
			return e
		}
		if state == "blocked" {
			return errDialog
		}
		if e = update(state); e != nil {
			return e
		}
		if state == "idle" || state == "done" {
			data, e := os.ReadFile(result)
			if e == nil {
				if e = decode(data, out); e != nil {
					return fmt.Errorf("invalid handoff %s: %w", result, e)
				}
				p.Pending = ""
				p.path = path
				*session = p
				if status, _ := handoff(out); status == "ASK" && strings.Contains(schema, `"ASK"`) {
					return update("waiting-chef")
				}
				return update("finished")
			}
			if !os.IsNotExist(e) {
				return e
			}
			if idleSince.IsZero() {
				idleSince = time.Now()
			} else if time.Since(idleSince) >= 30*time.Second {
				return errors.New("agent settled without a handoff. Orchestrator must inspect before using resume --retry-missing")
			}
		} else {
			idleSince = time.Time{}
		}
		if e = delay(ctx, 1500*time.Millisecond); e != nil {
			return e
		}
	}
}

func (j *Job) closePanels(ctx context.Context, discard bool) error {
	for _, p := range panels(j) {
		if e := j.closePanel(ctx, &p, discard); e != nil {
			return e
		}
	}
	return nil
}

func (j *Job) reusable(ctx context.Context, role, dir string) (panel, bool) {
	ps := panels(j)
	for i := len(ps) - 1; i >= 0; i-- {
		p := ps[i]
		if p.Pending != "" || p.Role != role || p.Dir == "" || j.treeRoot(p.Dir) == "" || (dir != "" && dir != p.Dir) {
			continue
		}
		if s, e := p.observe(ctx); e == nil && (s == "idle" || s == "done") {
			return p, true
		}
	}
	return panel{}, false
}
func (j target) taskTree(ctx context.Context, role, sha string) (string, error) {
	if p, ok := j.reusable(ctx, role, ""); ok && j.owns(p.Dir) {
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
	return j.tree(ctx, role, sha)
}
