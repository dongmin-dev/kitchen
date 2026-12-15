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

func sameDir(first, second string) bool {
	if first == second {
		return true
	}
	firstInfo, firstErr := os.Stat(first)
	secondInfo, secondErr := os.Stat(second)
	return firstErr == nil && secondErr == nil && firstInfo.IsDir() && os.SameFile(firstInfo, secondInfo)
}

func assignmentPrompt(role, task string) string {
	return fmt.Sprintf("Kitchen · %s. Read the assignment in %q and carry it out now, including the JSON result file.", role, task)
}

func (agent HerdrAgent) acceptsPrompt(fresh bool) bool {
	// Herdr can recognize a fresh Codex composer before its first idle event.
	return agent.InteractiveReady && !agent.LaunchPending && (agent.Status.awaitsInput() ||
		(fresh && agent.Provider == codex && agent.Status == agentUnknown))
}

func (panel *Panel) waitReady(ctx context.Context, fresh bool) (HerdrAgent, error) {
	limit, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for {
		agent, err := panel.herdrAgent(limit)
		if err != nil {
			return agent, err
		}
		if agent.Status == agentBlocked {
			return agent, errDialog
		}
		if agent.acceptsPrompt(fresh) {
			return agent, nil
		}
		if err := sleep(limit, 250*time.Millisecond); err != nil {
			return agent, fmt.Errorf("agent is %s and not ready for a prompt: %w", agent.Status, err)
		}
	}
}

func (panel *Panel) visibleScreen(ctx context.Context) string {
	response, err := herdr(ctx, "agent", "read", panel.AgentName, "--source", "visible")
	if err != nil || response.Result.Read.Pane != panel.PaneID {
		return ""
	}
	return response.Result.Read.Text
}

var dialogFooters = []string{"enter to select", "esc to cancel", "enter to confirm", "enter to submit", "enter continue", "enter to continue", "esc skip"}

func inputBorder(line string) bool {
	return strings.HasPrefix(line, "───") && strings.Trim(line, "─") == ""
}

func showsDialog(lines []string) bool {
	footer := strings.ToLower(strings.Join(lines, "\n"))
	return slices.ContainsFunc(dialogFooters, func(hint string) bool { return strings.Contains(footer, hint) })
}

func composerDraft(screen string, provider Provider) (draft string, found bool) {
	marker := "›"
	if provider == claude {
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

func (panel *Panel) turnStarted(ctx context.Context, before HerdrAgent) (bool, error) {
	agent, err := panel.herdrAgent(ctx)
	if err != nil {
		return false, err
	}
	if agent.Status == agentBlocked {
		return false, errDialog
	}
	if agent.Status == agentWorking || agent.CompletionSeq > before.CompletionSeq {
		return true, nil
	}
	if _, err := os.Stat(panel.PendingResult); !os.IsNotExist(err) {
		return err == nil, err
	}
	if agent.StateChangeSeq != before.StateChangeSeq || !agent.acceptsPrompt(before.Status == agentUnknown) {
		return false, errDelivery
	}
	return false, nil
}

func (panel *Panel) sendPrompt(ctx context.Context, text string) error {
	response, err := herdr(ctx, "agent", "prompt", panel.AgentName, text, "--wait", "--until", "working", "--until", "blocked", "--timeout", "12000")
	if err != nil {
		if strings.Contains(err.Error(), "agent_blocked") {
			return errDialog
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %v", errDelivery, err)
	}
	agent := response.Result.Agent
	if err := panel.confirmIdentity(agent); err != nil {
		return err
	}
	switch agent.Status {
	case agentBlocked:
		return errDialog
	case agentWorking:
		return nil
	}
	return errDelivery
}

func (panel *Panel) unlessStarted(ctx context.Context, before HerdrAgent, doubt error) error {
	if ok, err := panel.turnStarted(ctx, before); ok || err != nil {
		return err
	}
	return doubt
}

func (panel *Panel) submitDraft(ctx context.Context, before HerdrAgent) error {
	fmt.Println("  ↻ submitting the existing draft for", panel.AgentName)
	if _, err := herdr(ctx, "agent", "send-keys", panel.AgentName, "enter"); err != nil {
		return err
	}
	for i := 0; i < 20; i++ {
		if err := sleep(ctx, 300*time.Millisecond); err != nil {
			return err
		}
		if ok, err := panel.turnStarted(ctx, before); ok || err != nil {
			return err
		}
	}
	return errDelivery
}

func (panel *Panel) recoverStall(ctx context.Context, before HerdrAgent, text, untouched string) (resend bool, err error) {
	if ok, err := panel.turnStarted(ctx, before); ok || err != nil {
		return false, err
	}
	// A stall can also mean late detection.
	screen := panel.visibleScreen(ctx)
	if err := sleep(ctx, 750*time.Millisecond); err != nil {
		return false, err
	}
	settled := panel.visibleScreen(ctx)
	if ok, err := panel.turnStarted(ctx, before); ok || err != nil {
		return false, err
	}
	draft, found := composerDraft(screen, panel.Provider)
	again, stable := composerDraft(settled, panel.Provider)
	if !found || !stable || draft != again {
		return false, errDelivery
	}
	if sameDraft(draft, text) && screen != untouched {
		return false, panel.submitDraft(ctx, before)
	}
	screenUnchanged := untouched == screen && screen == settled
	mentionsAssignment := strings.Contains(screen, strings.TrimSuffix(panel.PendingResult, ".json"))
	if !placeholderOnly(draft) || !screenUnchanged || mentionsAssignment {
		return false, errDelivery
	}
	fmt.Println("  ↻ retrying unchanged input for", panel.AgentName)
	return true, nil
}

func (panel *Panel) deliver(ctx context.Context, before HerdrAgent, text string) error {
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	untouched := panel.visibleScreen(ctx)
	err := panel.sendPrompt(ctx, text)
	if !errors.Is(err, errDelivery) {
		return err
	}
	switch {
	// Herdr rejects agent_not_ready before writing any bytes.
	case strings.Contains(err.Error(), "agent_not_ready"):
		if err = sleep(ctx, 350*time.Millisecond); err != nil {
			return err
		}
		if before, err = panel.waitReady(ctx, false); err != nil {
			return err
		}
	case strings.Contains(err.Error(), "agent_prompt_stalled"):
		if resend, err := panel.recoverStall(ctx, before, text, untouched); !resend {
			return err
		}
	default:
		return panel.unlessStarted(ctx, before, err)
	}
	if err = panel.sendPrompt(ctx, text); !errors.Is(err, errDelivery) {
		return err
	}
	return panel.unlessStarted(ctx, before, err)
}
