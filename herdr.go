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
	"slices"
	"strings"
	"sync"
	"time"
)

type Layout struct {
	mutex                               sync.Mutex
	workspace, splittablePane, tabGroup string
}
type Panel struct {
	BuildHost     string            `json:",omitempty"`
	DeletePending bool              `json:",omitempty"`
	Siblings      map[string]string `json:"Peers,omitempty"`
	Decisions     []string          `json:",omitempty"`
	TerminalID    string            `json:"Terminal,omitempty"`
	CodexThreadID string            `json:"CodexID,omitempty"`
	Recheck       bool
	PendingResult string `json:"Pending"`
	BaseRevision  string `json:"Revision"`
	Role          string
	Provider      Provider
	AgentName     string `json:"Name"`
	Workspace     string
	PaneID        string `json:"Pane"`
	State         PanelState
	Dir           string
	path          string
}
type PanelState string

const (
	panelStarting       PanelState = "starting"
	panelSubmitting     PanelState = "submitting"
	panelSent           PanelState = "sent"
	panelWaitingForChef PanelState = "waiting-chef"
	panelFinished       PanelState = "finished"
	panelStopped        PanelState = "stopped"
	panelClosed         PanelState = "closed"
)

type AgentStatus string

const (
	agentIdle    AgentStatus = "idle"
	agentDone    AgentStatus = "done"
	agentWorking AgentStatus = "working"
	agentBlocked AgentStatus = "blocked"
	agentUnknown AgentStatus = "unknown"
)

func (status AgentStatus) awaitsInput() bool { return status == agentIdle || status == agentDone }

type PaneRef struct {
	ID string `json:"pane_id"`
}
type HerdrAgent struct {
	TerminalID       string                              `json:"terminal_id"`
	Provider         Provider                            `json:"agent"`
	InteractiveReady bool                                `json:"interactive_ready"`
	LaunchPending    bool                                `json:"launch_pending"`
	StateChangeSeq   uint64                              `json:"state_change_seq"`
	CompletionSeq    uint64                              `json:"completion_seq"`
	Session          struct{ Agent, Kind, Value string } `json:"agent_session"`
	Dir              string                              `json:"cwd"`
	Name             string                              `json:"name"`
	PaneID           string                              `json:"pane_id"`
	Status           AgentStatus                         `json:"agent_status"`
}
type HerdrResponse struct {
	Result struct {
		Workspace struct {
			ID string `json:"workspace_id"`
		} `json:"workspace"`
		Root  PaneRef    `json:"root_pane"`
		Pane  PaneRef    `json:"pane"`
		Agent HerdrAgent `json:"agent"`
		Read  struct {
			Pane string `json:"pane_id"`
			Text string `json:"text"`
		} `json:"read"`
	} `json:"result"`
}

func herdr(ctx context.Context, args ...string) (HerdrResponse, error) {
	var response HerdrResponse
	if os.Getenv("HERDR_ENV") != "1" {
		return response, errors.New("start Herdr first, then run kitchen inside a Herdr pane")
	}
	raw, err := runCommand(ctx, ".", append([]string{envOr("HERDR_BIN_PATH", "herdr")}, args...)...)
	if err != nil {
		return response, err
	}
	switch args[0] + " " + args[1] {
	case "workspace create", "tab create", "pane split", "agent get", "agent prompt", "agent read":
		if err = json.Unmarshal([]byte(raw), &response); err != nil {
			return response, fmt.Errorf("Herdr %s %s: %w", args[0], args[1], err)
		}
	}
	return response, nil
}

const (
	herdrAgentNotFound    = "agent_not_found"
	herdrAgentNotReady    = "agent_not_ready"
	herdrAgentBlocked     = "agent_blocked"
	herdrPromptStalled    = "agent_prompt_stalled"
	herdrPaneBusy         = "agent_pane_busy"
	herdrStartInputFailed = "agent_start_input_failed"
)

func herdrFailed(err error, code string) bool {
	return err != nil && strings.Contains(err.Error(), code)
}

func checkHerdr(ctx context.Context) error { _, err := herdr(ctx, "workspace", "list"); return err }
func (run *Run) openPanel(ctx context.Context, dir string, panel *Panel) error {
	layout := &run.layout
	layout.mutex.Lock()
	defer layout.mutex.Unlock()
	label := fmt.Sprintf("%s · %s", panel.Role, panel.Provider)
	if len(run.Repositories) > 0 && filepath.Dir(dir) != run.path("trees") {
		label = fmt.Sprintf("%s · %s · %s", panel.Role, filepath.Base(dir), panel.Provider)
	}
	group := "Integration"
	switch {
	case panel.Role == designerRole:
		group = "Design"
	case isWorker(panel.Role):
		group = "Workers"
	case isCheck(panel.Role):
		group = fmt.Sprintf("Checks %d.%d", run.BaseUpdates, run.Round+1)

	}
	switch {
	case layout.workspace == "":
		title := fmt.Sprintf("Kitchen · %s · %s", filepath.Base(run.Dir), run.ID[len(run.ID)-8:])
		response, err := herdr(ctx, "workspace", "create", "--label", title, "--cwd", dir, "--no-focus")
		if err != nil {
			return err
		}
		layout.workspace = response.Result.Workspace.ID
		panel.PaneID = response.Result.Root.ID
		layout.splittablePane = panel.PaneID
		layout.tabGroup = group
		fmt.Printf("  %s  [%s]\n", title, layout.workspace)
	case layout.splittablePane != "" && group == layout.tabGroup:
		response, err := herdr(ctx, "pane", "split", layout.splittablePane, "--direction", "right", "--cwd", dir, "--no-focus")
		if err != nil {
			return err
		}
		panel.PaneID = response.Result.Pane.ID
		layout.splittablePane = ""
	default:
		response, err := herdr(ctx, "tab", "create", "--workspace", layout.workspace, "--label", group+" · "+label, "--cwd", dir, "--no-focus")
		if err != nil {
			return err
		}
		panel.PaneID = response.Result.Root.ID
		layout.splittablePane = panel.PaneID
		layout.tabGroup = group
	}
	panel.Workspace = layout.workspace
	if panel.Workspace == "" || panel.PaneID == "" {
		return errors.New("Herdr did not return workspace and pane IDs")
	}
	_, err := herdr(ctx, "pane", "rename", panel.PaneID, label)
	return err
}
func (panel *Panel) herdrAgent(ctx context.Context) (HerdrAgent, error) {
	response, err := herdr(ctx, "agent", "get", panel.AgentName)
	if err != nil {
		return HerdrAgent{}, err
	}
	agent := response.Result.Agent
	return agent, panel.confirmIdentity(agent)
}
func (panel *Panel) confirmIdentity(agent HerdrAgent) error {
	if agent.PaneID != panel.PaneID || agent.Name != panel.AgentName || agent.Provider != panel.Provider || (panel.TerminalID != "" && agent.TerminalID != panel.TerminalID) ||
		(panel.Dir != "" && agent.Dir != "" && !sameDir(agent.Dir, panel.Dir)) {
		return fmt.Errorf("Herdr agent identity changed for %s", panel.AgentName)
	}
	panel.TerminalID = agent.TerminalID
	if session := agent.Session; panel.Provider == codex && session.Agent == string(codex) && session.Kind == "id" && session.Value != "" {
		if panel.CodexThreadID != "" && panel.CodexThreadID != session.Value {
			return fmt.Errorf("Codex session changed for %s", panel.AgentName)
		}
		panel.CodexThreadID = session.Value
	}
	return nil
}
func (panel *Panel) agentStatus(ctx context.Context) (AgentStatus, error) {
	agent, err := panel.herdrAgent(ctx)
	return agent.Status, err
}
func (panel *Panel) interrupt() {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if status, err := panel.agentStatus(ctx); err == nil && status == agentWorking {
		_, _ = herdr(ctx, "agent", "send-keys", panel.AgentName, "esc")
	}
}
func openPanels(run *Run) []Panel {
	return slices.DeleteFunc(storedPanels(run), func(panel Panel) bool { return panel.State == panelClosed })
}
func closedPanels(run *Run) []Panel {
	return slices.DeleteFunc(storedPanels(run), func(panel Panel) bool { return panel.State != panelClosed })
}
func storedPanels(run *Run) []Panel {
	paths, _ := filepath.Glob(run.path("panel-*.json"))
	var stored []Panel
	for _, path := range paths {
		var panel Panel
		if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &panel) == nil {
			panel.path = path
			stored = append(stored, panel)
		}
	}
	return stored
}
func printPanels(run *Run) {
	for _, panel := range openPanels(run) {
		fmt.Printf("  %-19s %-6s %-12s %-12s %s\n", panel.Role, panel.Provider, panel.PaneID, panel.State, run.roleLabel(panel.Role)+panel.AgentName)
	}
}
func focusAgent(ctx context.Context, id, role string) error {
	run, err := loadRun(id)
	if err != nil {
		return err
	}
	panels := openPanels(run)
	for i := len(panels) - 1; i >= 0; i-- {
		panel := panels[i]
		if panel.Role == role || panel.AgentName == role {
			if _, err = panel.agentStatus(ctx); err != nil {
				return err
			}
			_, err = herdr(ctx, "agent", "focus", panel.AgentName)
			return err
		}
	}
	return fmt.Errorf("no panel for %s, see kitchen status %s", role, id)
}
func sleep(ctx context.Context, duration time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(duration):
		return nil
	}
}

const handoffGrace = 30 * time.Second

func (panel *Panel) setState(state PanelState) error {
	if panel.State == state {
		return nil
	}
	panel.State = state
	return saveJSON(panel.path, panel)
}

func (run *Run) agentFlags(provider Provider, effort string) ([]string, error) {
	switch provider {
	case claude:
		return []string{"--dangerously-skip-permissions", "--model", run.Config.ClaudeModel, "--effort", effort}, nil
	case codex:
		return []string{"--dangerously-bypass-approvals-and-sandbox", "--model", run.Config.CodexModel, "-c", "model_reasoning_effort=" + effort}, nil
	}
	return nil, errors.New("invalid agent provider")
}

func handoffInstructions(schema, resultPath string) string {
	return fmt.Sprintf(`

Keep this interactive session updated with short progress messages. When finished, write exactly one JSON object matching this schema to the absolute path below. This external Kitchen handoff is required even for read-only roles. Write it as the last action, then give a brief visible summary and wait. Do not type commands in other panes.
Schema: %s
Result file: %s
`, schema, resultPath)
}

func (run *Run) claimPanel(ctx context.Context, assignment Assignment, key, stem string, session Panel) (panel Panel, reused bool, err error) {
	if old, ok := run.reusablePanel(ctx, assignment.Role, assignment.Dir); ok && old.Provider == assignment.Provider {
		if session.AgentName != "" && (old.AgentName != session.AgentName || old.PaneID != session.PaneID) {
			return panel, false, errors.New("original agent changed during decision")
		}
		return old, true, nil
	}
	if session.AgentName != "" {
		return panel, false, errors.New("original worker unavailable, refusing to replace an agent during a decision")
	}
	panel = Panel{BuildHost: run.Config.BuildHost, Role: assignment.Role, Provider: assignment.Provider, AgentName: "k-" + assignment.Role + "-" + key, Dir: assignment.Dir, path: run.path("panel-" + stem + ".json")}
	if len(panel.AgentName) > 32 {
		panel.AgentName = "k-" + key
	}
	return panel, false, run.openPanel(ctx, assignment.Dir, &panel)
}

func herdrWaitingForShell(err error) bool {
	return herdrFailed(err, herdrPaneBusy) ||
		herdrFailed(err, herdrStartInputFailed) &&
			strings.Contains(err.Error(), "canonical mode") &&
			strings.Contains(err.Error(), "wait for the shell prompt and retry")
}

func (panel *Panel) startAgent(ctx context.Context, flags []string) error {
	args := append([]string{"agent", "start", panel.AgentName, "--kind", string(panel.Provider), "--pane", panel.PaneID, "--timeout", "60000", "--"}, flags...)
	for attempt := 0; ; attempt++ {
		_, err := herdr(ctx, args...)
		if err == nil || herdrFailed(err, herdrAgentNotReady) {
			return nil
		}
		if !herdrWaitingForShell(err) || attempt >= 20 {
			return err
		}
		if err = sleep(ctx, time.Second); err != nil {
			return err
		}
	}
}

func (panel *Panel) awaitHandoff(ctx context.Context, handoff any) error {
	var idleSince time.Time
	for {
		status, err := panel.agentStatus(ctx)
		if err != nil {
			return err
		}
		if status == agentBlocked {
			return errDialog
		}
		if err = panel.setState(PanelState(status)); err != nil {
			return err
		}
		if !status.awaitsInput() {
			idleSince = time.Time{}
		} else {
			data, err := os.ReadFile(panel.PendingResult)
			if err == nil {
				if err = decodeStrict(data, handoff); err != nil {
					return fmt.Errorf("invalid handoff %s: %w", panel.PendingResult, err)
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

func (run *Run) agentTurn(ctx context.Context, assignment Assignment, handoff any, session *Panel) (err error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(run.Config.TimeoutMinutes)*time.Minute)
	defer cancel()
	flags, err := run.agentFlags(assignment.Provider, assignment.Effort)
	if err != nil {
		return err
	}
	var random [6]byte
	if _, err = rand.Read(random[:]); err != nil {
		return err
	}
	key := hex.EncodeToString(random[:])
	stem := fmt.Sprintf("%d-%s-%s", time.Now().UnixNano(), assignment.Role, key)
	task := run.path(stem + ".md")
	result := run.path(stem + ".json")
	if err = os.WriteFile(task, []byte(agentRules+assignment.Prompt+run.buildInstructions()+handoffInstructions(assignment.Schema, result)), 0600); err != nil {
		return err
	}
	panel, reused, err := run.claimPanel(ctx, assignment, key, stem, *session)
	if err != nil {
		return err
	}
	panel.Siblings = session.Siblings
	panel.Decisions = session.Decisions
	if err = panel.setState(panelStarting); err != nil {
		return err
	}
	fmt.Printf("  → %-18s %s · %s · %s\n", assignment.Role, assignment.Provider, panel.PaneID, panel.AgentName)
	submitted := false
	defer func() {
		if err != nil {
			if submitted && ctx.Err() != nil {
				panel.interrupt()
			}
			_ = panel.setState(panelStopped)
			err = fmt.Errorf("%s in %s (%s): %w", assignment.Role, panel.PaneID, panel.AgentName, err)
		}
	}()
	if !reused {
		if err = panel.startAgent(ctx, run.routeBuilds(assignment.Provider, flags)); err != nil {
			return err
		}
	}
	ready, err := panel.waitReady(ctx, !reused)
	if err != nil {
		return err
	}
	panel.PendingResult = result
	panel.Recheck = run.Phase == phaseConfirmingDecisions
	if isWorker(assignment.Role) {
		if panel.BaseRevision, err = git(ctx, assignment.Dir, "rev-parse", "HEAD"); err != nil {
			return err
		}
	}
	if err = panel.setState(panelSubmitting); err != nil {
		return err
	}
	submitted = true
	if err = panel.deliver(ctx, ready, assignmentPrompt(assignment.Role, task)); err != nil {
		return err
	}
	if err = panel.setState(panelSent); err != nil {
		return err
	}
	if err = panel.awaitHandoff(ctx, handoff); err != nil {
		return err
	}
	panel.PendingResult = ""
	*session = panel
	if verdict, _ := handoffResult(handoff); verdict == verdictAsk && strings.Contains(assignment.Schema, `"ASK"`) {
		return panel.setState(panelWaitingForChef)
	}
	return panel.setState(panelFinished)
}

func (run *Run) closePanels(ctx context.Context, discard bool) error {
	for _, panel := range openPanels(run) {
		if err := run.closePanel(ctx, &panel, discard); err != nil {
			return err
		}
	}
	return nil
}

func (run *Run) reusablePanel(ctx context.Context, role, dir string) (Panel, bool) {
	panels := openPanels(run)
	for i := len(panels) - 1; i >= 0; i-- {
		panel := panels[i]
		if panel.BuildHost != run.Config.BuildHost || panel.PendingResult != "" || panel.Role != role || panel.Dir == "" || run.treeGroup(panel.Dir) == "" || (dir != "" && dir != panel.Dir) {
			continue
		}
		if status, err := panel.agentStatus(ctx); err == nil && status.awaitsInput() {
			return panel, true
		}
	}
	return Panel{}, false
}
func (target Target) workerTree(ctx context.Context, role, sha string) (string, error) {
	if panel, ok := target.reusablePanel(ctx, role, ""); ok && target.owns(panel.Dir) {
		dir := panel.Dir
		head, err := git(ctx, dir, "rev-parse", "HEAD")
		if err == nil {
			if _, err = git(ctx, dir, "symbolic-ref", "-q", "HEAD"); err == nil {
				return "", errors.New("worker switched to a named branch")
			}
			if head == sha {
				return dir, nil
			}
			if _, err = git(ctx, dir, "merge-base", "--is-ancestor", head, sha); err == nil {
				if status, err := git(ctx, dir, "status", "--porcelain"); err == nil && status == "" {
					if _, err = git(ctx, dir, "merge", "--ff-only", sha); err != nil {
						return "", err
					}
					return dir, nil
				}
			}
		}
	}
	return target.newTree(ctx, role, sha)
}
