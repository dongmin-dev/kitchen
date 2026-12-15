package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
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

func assignmentPrompt(role, task string) string {
	return fmt.Sprintf("Kitchen · %s. Read the assignment in %q and carry it out now, including the JSON result file.", role, task)
}

func (a HerdrAgent) acceptsPrompt(fresh bool) bool {
	// Herdr can recognize a fresh Codex composer before its first idle event.
	return a.InteractiveReady && !a.LaunchPending && (a.Status == "idle" || a.Status == "done" ||
		(fresh && a.Provider == "codex" && a.Status == "unknown"))
}

func (p *Panel) waitReady(ctx context.Context, fresh bool) (HerdrAgent, error) {
	limit, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for {
		a, err := p.herdrAgent(limit)
		if err != nil {
			return a, err
		}
		if a.Status == "blocked" {
			return a, errDialog
		}
		if a.acceptsPrompt(fresh) {
			return a, nil
		}
		if err := sleep(limit, 250*time.Millisecond); err != nil {
			return a, fmt.Errorf("agent is %s and not ready for a prompt: %w", a.Status, err)
		}
	}
}

func (p *Panel) visibleScreen(ctx context.Context) string {
	r, err := herdr(ctx, "agent", "read", p.AgentName, "--source", "visible")
	if err != nil || r.Result.Read.Pane != p.PaneID {
		return ""
	}
	return r.Result.Read.Text
}

var dialogFooters = []string{"enter to select", "esc to cancel", "enter to confirm", "enter to submit", "enter continue", "enter to continue", "esc skip"}

func inputBorder(line string) bool {
	return strings.HasPrefix(line, "───") && strings.Trim(line, "─") == ""
}

func showsDialog(lines []string) bool {
	footer := strings.ToLower(strings.Join(lines, "\n"))
	return slices.ContainsFunc(dialogFooters, func(hint string) bool { return strings.Contains(footer, hint) })
}

func composerDraft(screen, provider string) (draft string, found bool) {
	marker := "›"
	if provider == "claude" {
		marker = "❯"
	}
	lines := strings.Split(screen, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	for i := len(lines) - 1; i > 0; i-- {
		body, ok := strings.CutPrefix(lines[i], marker)
		if !ok {
			continue
		}
		if !inputBorder(lines[i-1]) || showsDialog(lines[i:]) {
			return "", false
		}
		for _, line := range lines[i+1:] {
			if inputBorder(line) {
				return strings.TrimSpace(body), true
			}
			body += "\n" + line
		}
		return "", false
	}
	return "", false
}

func placeholderOnly(draft string) bool {
	return draft == "" || draft == "Ask Codex to do anything" || strings.HasPrefix(draft, "Try \"")
}

// Soft wraps may consume a space or split a path.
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

func (p *Panel) turnStarted(ctx context.Context, before HerdrAgent) (bool, error) {
	a, err := p.herdrAgent(ctx)
	if err != nil {
		return false, err
	}
	if a.Status == "blocked" {
		return false, errDialog
	}
	if a.Status == "working" || a.CompletionSeq > before.CompletionSeq {
		return true, nil
	}
	if _, err := os.Stat(p.PendingResult); !os.IsNotExist(err) {
		return err == nil, err
	}
	if a.StateChangeSeq != before.StateChangeSeq || !a.acceptsPrompt(before.Status == "unknown") {
		return false, errDelivery
	}
	return false, nil
}

func (p *Panel) sendPrompt(ctx context.Context, text string) error {
	r, err := herdr(ctx, "agent", "prompt", p.AgentName, text, "--wait", "--until", "working", "--until", "blocked", "--timeout", "12000")
	if err != nil {
		if strings.Contains(err.Error(), "agent_blocked") {
			return errDialog
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %v", errDelivery, err)
	}
	a := r.Result.Agent
	if err := p.confirmIdentity(a); err != nil {
		return err
	}
	switch a.Status {
	case "blocked":
		return errDialog
	case "working":
		return nil
	}
	return errDelivery
}

func (p *Panel) unlessStarted(ctx context.Context, before HerdrAgent, doubt error) error {
	if ok, err := p.turnStarted(ctx, before); ok || err != nil {
		return err
	}
	return doubt
}

func (p *Panel) submitDraft(ctx context.Context, before HerdrAgent) error {
	fmt.Println("  ↻ submitting the existing draft for", p.AgentName)
	if _, err := herdr(ctx, "agent", "send-keys", p.AgentName, "enter"); err != nil {
		return err
	}
	for i := 0; i < 20; i++ {
		if err := sleep(ctx, 300*time.Millisecond); err != nil {
			return err
		}
		if ok, err := p.turnStarted(ctx, before); ok || err != nil {
			return err
		}
	}
	return errDelivery
}

func (p *Panel) recoverStall(ctx context.Context, before HerdrAgent, text, untouched string) (resend bool, err error) {
	if ok, err := p.turnStarted(ctx, before); ok || err != nil {
		return false, err
	}
	// A stall can also mean late detection.
	screen := p.visibleScreen(ctx)
	if err := sleep(ctx, 750*time.Millisecond); err != nil {
		return false, err
	}
	settled := p.visibleScreen(ctx)
	if ok, err := p.turnStarted(ctx, before); ok || err != nil {
		return false, err
	}
	draft, found := composerDraft(screen, p.Provider)
	again, stable := composerDraft(settled, p.Provider)
	if !found || !stable || draft != again {
		return false, errDelivery
	}
	if sameDraft(draft, text) && screen != untouched {
		return false, p.submitDraft(ctx, before)
	}
	screenUnchanged := untouched == screen && screen == settled
	mentionsAssignment := strings.Contains(screen, strings.TrimSuffix(p.PendingResult, ".json"))
	if !placeholderOnly(draft) || !screenUnchanged || mentionsAssignment {
		return false, errDelivery
	}
	fmt.Println("  ↻ retrying unchanged input for", p.AgentName)
	return true, nil
}

func (p *Panel) deliver(ctx context.Context, before HerdrAgent, text string) error {
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	untouched := p.visibleScreen(ctx)
	err := p.sendPrompt(ctx, text)
	if !errors.Is(err, errDelivery) {
		return err
	}
	switch {
	// Herdr rejects agent_not_ready before writing any bytes.
	case strings.Contains(err.Error(), "agent_not_ready"):
		if err = sleep(ctx, 350*time.Millisecond); err != nil {
			return err
		}
		if before, err = p.waitReady(ctx, false); err != nil {
			return err
		}
	case strings.Contains(err.Error(), "agent_prompt_stalled"):
		if resend, err := p.recoverStall(ctx, before, text, untouched); !resend {
			return err
		}
	default:
		return p.unlessStarted(ctx, before, err)
	}
	if err = p.sendPrompt(ctx, text); !errors.Is(err, errDelivery) {
		return err
	}
	return p.unlessStarted(ctx, before, err)
}
