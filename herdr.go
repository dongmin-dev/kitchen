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
	Decisions                                         []string          `json:",omitempty"`
	Terminal                                          string            `json:",omitempty"`
	CodexID                                           string            `json:",omitempty"`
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
	case isWorker(p.Role):
		group = "Workers"
	case isCheck(p.Role):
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

const handoffGrace = 30 * time.Second

func (p *panel) enter(state string) error {
	if p.State == state {
		return nil
	}
	p.State = state
	return save(p.path, p)
}

func (j *Job) agentFlags(provider, effort string) ([]string, error) {
	switch provider {
	case "claude":
		return []string{"--dangerously-skip-permissions", "--model", j.Config.Claude, "--effort", effort}, nil
	case "codex":
		return []string{"--dangerously-bypass-approvals-and-sandbox", "--model", j.Config.Codex, "-c", "model_reasoning_effort=" + effort}, nil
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

func (j *Job) claimPanel(ctx context.Context, dir, role, provider, key, stem string, session panel) (p panel, reused bool, err error) {
	if old, ok := j.reusable(ctx, role, dir); ok && old.Provider == provider {
		if session.Name != "" && (old.Name != session.Name || old.Pane != session.Pane) {
			return p, false, errors.New("original agent changed during decision")
		}
		return old, true, nil
	}
	if session.Name != "" {
		return p, false, errors.New("original worker unavailable, refusing to replace an agent during a decision")
	}
	p = panel{Role: role, Provider: provider, Name: "k-" + role + "-" + key, Dir: dir, path: j.path("panel-" + stem + ".json")}
	if len(p.Name) > 32 {
		p.Name = "k-" + key
	}
	return p, false, j.openPanel(ctx, dir, &p)
}

func (p *panel) launch(ctx context.Context, flags []string) error {
	args := append([]string{"agent", "start", p.Name, "--kind", p.Provider, "--pane", p.Pane, "--timeout", "60000", "--"}, flags...)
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
		if err = delay(ctx, time.Second); err != nil {
			return err
		}
	}
}

func (p *panel) awaitHandoff(ctx context.Context, out any) error {
	var idleSince time.Time
	for {
		state, err := p.observe(ctx)
		if err != nil {
			return err
		}
		if state == "blocked" {
			return errDialog
		}
		if err = p.enter(state); err != nil {
			return err
		}
		if state != "idle" && state != "done" {
			idleSince = time.Time{}
		} else {
			data, err := os.ReadFile(p.Pending)
			if err == nil {
				if err = decode(data, out); err != nil {
					return fmt.Errorf("invalid handoff %s: %w", p.Pending, err)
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
		if err = delay(ctx, 1500*time.Millisecond); err != nil {
			return err
		}
	}
}

func (j *Job) agentTurn(ctx context.Context, dir, name, provider, effort, prompt, schema string, out any, session *panel) (err error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(j.Config.Minutes)*time.Minute)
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
	if err = os.WriteFile(task, []byte(rules+prompt+handoffInstructions(schema, result)), 0600); err != nil {
		return err
	}
	p, reused, err := j.claimPanel(ctx, dir, name, provider, key, stem, *session)
	if err != nil {
		return err
	}
	p.Peers = session.Peers
	p.Decisions = session.Decisions
	if err = p.enter("starting"); err != nil {
		return err
	}
	fmt.Printf("  → %-18s %s · %s · %s\n", name, provider, p.Pane, p.Name)
	submitted := false
	defer func() {
		if err != nil {
			if submitted && ctx.Err() != nil {
				p.interrupt()
			}
			_ = p.enter("stopped")
			err = fmt.Errorf("%s in %s (%s): %w", name, p.Pane, p.Name, err)
		}
	}()
	if !reused {
		if err = p.launch(ctx, flags); err != nil {
			return err
		}
	}
	ready, err := p.waitReady(ctx, !reused)
	if err != nil {
		return err
	}
	p.Pending = result
	p.Recheck = j.Phase == "confirming decisions"
	if isWorker(name) {
		if p.Revision, err = git(ctx, dir, "rev-parse", "HEAD"); err != nil {
			return err
		}
	}
	if err = p.enter("submitting"); err != nil {
		return err
	}
	submitted = true
	if err = p.deliver(ctx, ready, assignmentPrompt(name, task)); err != nil {
		return err
	}
	if err = p.enter("sent"); err != nil {
		return err
	}
	if err = p.awaitHandoff(ctx, out); err != nil {
		return err
	}
	p.Pending = ""
	*session = p
	if status, _ := handoff(out); status == "ASK" && strings.Contains(schema, `"ASK"`) {
		return p.enter("waiting-chef")
	}
	return p.enter("finished")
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
