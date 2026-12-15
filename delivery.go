package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

var errDialog = errors.New("Herdr reported an interactive dialog. Orchestrator must diagnose the prerequisite. No answer was sent")
var errDelivery = errors.New("prompt delivery unconfirmed. Orchestrator must inspect before using resume --retry-missing")

func sameDir(a, b string) bool {
	if a == b {
		return true
	}
	x, e := os.Stat(a)
	y, f := os.Stat(b)
	return e == nil && f == nil && x.IsDir() && os.SameFile(x, y)
}

// Keep the TUI input short and deterministic. User text belongs in the file.
func assignmentPrompt(role, task string) string {
	return fmt.Sprintf("Kitchen · %s. Read the assignment in %q and carry it out now, including the JSON result file.", role, task)
}

func (a agentInfo) ready(fresh bool) bool {
	// Herdr can recognize a fresh Codex composer before its first idle event.
	return a.Ready && !a.Launching && (a.State == "idle" || a.State == "done" ||
		(fresh && a.Kind == "codex" && a.State == "unknown"))
}

func (p *panel) waitReady(ctx context.Context, fresh bool) (agentInfo, error) {
	limit, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for {
		a, err := p.inspect(limit)
		if err != nil {
			return a, err
		}
		if a.State == "blocked" {
			return a, errDialog
		}
		if a.ready(fresh) {
			return a, nil
		}
		if err := delay(limit, 250*time.Millisecond); err != nil {
			return a, fmt.Errorf("agent is %s and not ready for a prompt: %w", a.State, err)
		}
	}
}

func (p *panel) screen(ctx context.Context) string {
	r, err := herdr(ctx, "agent", "read", p.Name, "--source", "visible")
	if err != nil || r.Result.Read.Pane != p.Pane {
		return ""
	}
	return r.Result.Read.Text
}

// Only the last bordered input box is actionable. Ignore echoed prompts in
// the transcript and refuse ambiguous menus, incomplete boxes and partial text.
func composer(screen, provider string) (string, bool) {
	marker := "›"
	if provider == "claude" {
		marker = "❯"
	}
	lines := strings.Split(screen, "\n")
	border := func(line string) bool {
		return strings.HasPrefix(line, "───") && strings.Trim(line, "─") == ""
	}
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	for i := len(lines) - 1; i > 0; i-- {
		body, ok := strings.CutPrefix(lines[i], marker)
		if !ok {
			continue
		}
		if !border(lines[i-1]) {
			return "", false
		}
		footer := strings.ToLower(strings.Join(lines[i:], "\n"))
		for _, hint := range []string{"enter to select", "esc to cancel", "enter to confirm", "enter to submit", "enter continue", "enter to continue", "esc skip"} {
			if strings.Contains(footer, hint) {
				return "", false
			}
		}
		for _, l := range lines[i+1:] {
			if border(l) {
				return strings.TrimSpace(body), true
			}
			body += "\n" + l
		}
		return "", false
	}
	return "", false
}

// Soft wraps may consume a space or split a path. Keep spaces inside each
// rendered row significant so a different path can never match our draft.
func sameDraft(body, prompt string) bool {
	for _, line := range strings.Split(body, "\n") {
		rest, ok := strings.CutPrefix(prompt, line)
		if !ok {
			return false
		}
		prompt = strings.TrimLeft(rest, " ")
	}
	return prompt == ""
}

func (p *panel) started(ctx context.Context, before agentInfo) (bool, error) {
	a, err := p.inspect(ctx)
	if err != nil {
		return false, err
	}
	if a.State == "blocked" {
		return false, errDialog
	}
	if a.State == "working" || a.Completion > before.Completion {
		return true, nil
	}
	if _, err := os.Stat(p.Pending); !os.IsNotExist(err) {
		return err == nil, err
	}
	if a.Sequence != before.Sequence || !a.ready(before.State == "unknown") {
		return false, errDelivery
	}
	return false, nil
}

func (p *panel) deliver(ctx context.Context, before agentInfo, text string) error {
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	initial := p.screen(ctx)
	for attempt := 0; ; attempt++ {
		r, err := herdr(ctx, "agent", "prompt", p.Name, text, "--wait", "--until", "working", "--until", "blocked", "--timeout", "12000")
		if err == nil {
			a := r.Result.Agent
			if err := p.identify(a); err != nil {
				return err
			}
			if a.State == "blocked" {
				return errDialog
			}
			if a.State == "working" {
				return nil
			}
			err = errDelivery
		}
		if strings.Contains(err.Error(), "agent_blocked") {
			return errDialog
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Herdr rejects agent_not_ready before writing any bytes.
		if attempt == 0 && strings.Contains(err.Error(), "agent_not_ready") {
			if err := delay(ctx, 350*time.Millisecond); err != nil {
				return err
			}
			before, err = p.waitReady(ctx, false)
			if err != nil {
				return err
			}
			initial = p.screen(ctx)
			continue
		}
		if ok, e := p.started(ctx, before); ok || e != nil {
			return e
		}
		if attempt != 0 || !strings.Contains(err.Error(), "agent_prompt_stalled") {
			return fmt.Errorf("%w: %v", errDelivery, err)
		}
		// A stall can also mean late detection. Require two matching snapshots
		// and recheck identity, lifecycle and the handoff before any recovery.
		screen := p.screen(ctx)
		if e := delay(ctx, 750*time.Millisecond); e != nil {
			return e
		}
		next := p.screen(ctx)
		if ok, e := p.started(ctx, before); ok || e != nil {
			return e
		}
		draft, found := composer(screen, p.Provider)
		again, stable := composer(next, p.Provider)
		if !found || !stable || draft != again {
			return errDelivery
		}
		if sameDraft(draft, text) && screen != initial {
			fmt.Println("  ↻ submitting the existing draft for", p.Name)
			if _, e := herdr(ctx, "agent", "send-keys", p.Name, "enter"); e != nil {
				return e
			}
			for i := 0; i < 20; i++ {
				if e := delay(ctx, 300*time.Millisecond); e != nil {
					return e
				}
				if ok, e := p.started(ctx, before); ok || e != nil {
					return e
				}
			}
			return errDelivery
		}
		empty := draft == "" || draft == "Ask Codex to do anything" || strings.HasPrefix(draft, "Try \"")
		if !empty || initial != screen || screen != next || strings.Contains(screen, strings.TrimSuffix(p.Pending, ".json")) {
			return errDelivery
		}
		fmt.Println("  ↻ retrying unchanged input for", p.Name)
	}
}
