package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func runInBackground(t *testing.T, run *Run) (context.Context, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	done := make(chan error, 1)
	exited := make(chan struct{})
	must(t, armWatcher(run))
	go func() { defer close(exited); done <- runController(ctx, run) }()
	t.Cleanup(func() { cancel(); <-exited })
	return ctx, done
}

func until(t *testing.T, ctx context.Context, ready func() bool) {
	t.Helper()
	for !ready() {
		if sleep(ctx, 20*time.Millisecond) != nil {
			t.Fatal("timed out waiting for controller")
		}
	}
}

func currentDecisions(t *testing.T, run *Run) []Decision {
	t.Helper()
	decisions, err := run.readDecisions()
	must(t, err)
	return decisions
}

func requireWake(t *testing.T, ctx context.Context, expected string) string {
	t.Helper()
	var out bytes.Buffer
	bounded, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	ok, err := watchChef(bounded, &out, 20*time.Millisecond)
	must(t, err)
	if !ok || !strings.Contains(out.String(), expected) {
		t.Fatalf("missing %s in %s", expected, out.String())
	}
	return out.String()
}

func prompts(t *testing.T, run *Run, role string) []string {
	t.Helper()
	paths, err := filepath.Glob(run.path("*-" + role + "-*.md"))
	must(t, err)
	var result []string
	for _, path := range paths {
		result = append(result, read(t, path))
	}
	return result
}

func TestDecisionDuringParallelBuild(t *testing.T) {
	fixture(t, "consult")
	t.Setenv("KITCHEN_WATCH_KEY", strings.Repeat("a", 32))
	config, _, err := chefOptions(t.Context(), []string{"--local", "--jobs", "2"})
	must(t, err)
	plan := Plan{Title: "Decision flow", Acceptance: "verify", Tasks: []Task{
		{Agent: "claude", Task: "write a", Proof: reviewProof("write a")}, {Agent: "codex", Task: "write b", Proof: reviewProof("write b")}, {Agent: "claude", Task: "unrelated", Proof: reviewProof("unrelated")},
		{Agent: "codex", Task: "consumer", Proof: reviewProof("consumer"), After: []int{1}}, {Agent: "claude", Task: "transitive", Proof: reviewProof("transitive"), After: []int{4}},
	}}
	run, err := createRun(t.Context(), config, Request{"test", plan})
	must(t, err)
	ctx, done := runInBackground(t, run)
	requireWake(t, ctx, "still active")
	var busy string
	until(t, ctx, func() bool {
		fresh, err := loadRun(run.ID)
		must(t, err)
		paths, _ := filepath.Glob(os.Getenv("TRACE") + ".panes/*.busy")
		if len(paths) != 1 || fresh.TaskCommits[2] == "" {
			return false
		}
		busy = paths[0]
		return len(prompts(t, run, "worker-2")) > 0
	})
	if len(prompts(t, run, "worker-4")) != 0 {
		t.Fatal("dependent ran before answer")
	}
	decisions := currentDecisions(t, run)
	if len(decisions) != 1 || !decisions[0].Notified || decisions[0].From != "worker-1" {
		t.Fatal(decisions)
	}
	questionID := decisions[0].ID
	if ids, err := run.claimUnnotifiedQuestions(ctx); err != nil || len(ids) > 0 {
		t.Fatal("repeated wake", err, ids)
	}
	if err = answerQuestion(ctx, run.ID, questionID, "worker-99", strings.NewReader("bad target")); err == nil {
		t.Fatal("invalid share")
	}
	must(t, answerQuestion(ctx, run.ID, questionID, "worker-2", strings.NewReader("StableIDsOnly")))
	if err = answerQuestion(ctx, run.ID, questionID, "", strings.NewReader("overwrite")); err == nil {
		t.Fatal("accepted duplicate")
	}
	until(t, ctx, func() bool { fresh, err := loadRun(run.ID); must(t, err); return fresh.TaskCommits[0] != "" })
	if len(prompts(t, run, "worker-2")) != 1 {
		t.Fatal("typed into busy pane")
	}
	must(t, os.Remove(busy))
	must(t, <-done)
	requireWake(t, ctx, "controller stopped")
	checkReceipts(t, run, "worker-1", "worker-2", "worker-4", "worker-5")
	for _, role := range []string{"worker-1", "worker-2", "worker-4", "worker-5", "r0-review-codex", "r0-tests"} {
		p := prompts(t, run, role)
		if len(p) == 0 || !strings.Contains(p[len(p)-1], "StableIDsOnly") {
			t.Fatal("missing decision", role)
		}
	}
	if strings.Contains(prompts(t, run, "worker-3")[0], "StableIDsOnly") {
		t.Fatal("unrelated disclosure")
	}
	trace := read(t, os.Getenv("TRACE")+".herdr")
	for _, role := range []string{"worker-1", "worker-2"} {
		if strings.Count(trace, "agent start k-"+role+"-") != 1 || strings.Count(trace, "agent prompt k-"+role+"-") != 2 {
			t.Fatal("session not reused", role)
		}
	}
	if len(openPanels(run)) != 0 {
		t.Fatal("panel leak")
	}
}

func TestTwoQuestionsOneSlot(t *testing.T) {
	fixture(t, "pair")
	t.Setenv("KITCHEN_WATCH_KEY", strings.Repeat("c", 32))
	run, err := dispatchTestRun(t, "--local", "--jobs", "1")
	must(t, err)
	ctx, done := runInBackground(t, run)
	until(t, ctx, func() bool { return len(currentDecisions(t, run)) == 2 })
	decisions := currentDecisions(t, run)
	wake := requireWake(t, ctx, "still active")
	if !strings.Contains(wake, decisions[0].ID) || !strings.Contains(wake, decisions[1].ID) {
		t.Fatal(wake)
	}
	for i := 1; i >= 0; i-- {
		decision := decisions[i]
		must(t, answerQuestion(ctx, run.ID, decision.ID, "", strings.NewReader("decision-"+decision.From)))
	}
	must(t, <-done)
	for _, decision := range decisions {
		p := prompts(t, run, decision.From)
		if len(p) != 2 || !strings.Contains(p[1], "decision-"+decision.From) || strings.Count(p[1], "decision-worker-") != 1 {
			t.Fatal("misrouted", decision)
		}
	}
	requireWake(t, ctx, "controller stopped")
}

func TestDecisionStopResume(t *testing.T) {
	fixture(t, "pause")
	t.Setenv("KITCHEN_WATCH_KEY", strings.Repeat("d", 32))
	run, err := dispatchTestRun(t, "--local")
	must(t, err)
	ctx, done := runInBackground(t, run)
	until(t, ctx, func() bool {
		fresh, err := loadRun(run.ID)
		must(t, err)
		return len(currentDecisions(t, run)) == 1 && fresh.TaskCommits[1] != ""
	})
	must(t, cli(ctx, []string{"stop", run.ID}))
	if <-done == nil {
		t.Fatal("expected interrupted")
	}
	old := currentDecisions(t, run)[0]
	if old.Closed == "" {
		t.Fatal("orphaned question")
	}
	_, done = runInBackground(t, run)
	until(t, ctx, func() bool { return len(currentDecisions(t, run)) == 2 })
	next := currentDecisions(t, run)[1]
	if answerQuestion(ctx, run.ID, old.ID, "", strings.NewReader("old")) == nil {
		t.Fatal("stale reply")
	}
	must(t, answerQuestion(ctx, run.ID, next.ID, "", strings.NewReader("continue")))
	must(t, <-done)
	if len(prompts(t, run, "worker-2")) != 1 {
		t.Fatal("duplicated completed work")
	}
}

func TestDesignDecision(t *testing.T) {
	run := designRun(t, "askdesign")
	t.Setenv("KITCHEN_WATCH_KEY", strings.Repeat("e", 32))
	ctx, done := runInBackground(t, run)
	requireWake(t, ctx, "still active")
	decision := currentDecisions(t, run)[0]
	must(t, answerQuestion(ctx, run.ID, decision.ID, "", strings.NewReader("KeepDarkMode")))
	must(t, <-done)
	if got := currentDecisions(t, run)[0].Recipients; !slices.Equal(got, []string{"designer", "worker-2"}) {
		t.Fatal(got)
	}
	if !strings.Contains(prompts(t, run, "worker-2")[0], "KeepDarkMode") {
		t.Fatal("design not propagated")
	}
}

func TestDecisionScopeAndDuplicateReplies(t *testing.T) {
	fixture(t, "pair")
	t.Setenv("KITCHEN_WATCH_KEY", strings.Repeat("b", 32))
	run, err := dispatchTestRun(t, "--local")
	must(t, err)
	lock, err := run.lock()
	must(t, err)
	defer lock.Close()
	must(t, run.enterPhase("implementing"))
	must(t, armWatcher(run))
	now := time.Now()
	decisions := []Decision{
		{ID: "expired", From: "worker-1", Question: "why", Deadline: now.Add(-time.Second)},
		{ID: "live", From: "worker-1", Question: "what", Deadline: now.Add(time.Minute)},
	}
	must(t, saveJSON(run.path("decisions.json"), decisions))
	answer := func(id, text string) error {
		return answerQuestion(t.Context(), run.ID, id, "all", strings.NewReader(text))
	}
	for _, id := range []string{"expired", "wrong"} {
		if answer(id, "no") == nil {
			t.Fatal(id)
		}
	}
	t.Setenv("KITCHEN_WATCH_KEY", strings.Repeat("e", 32))
	if answer("live", "no") == nil {
		t.Fatal("other Chef accepted")
	}
	t.Setenv("KITCHEN_WATCH_KEY", strings.Repeat("b", 32))
	replies := make(chan error, 2)
	for _, s := range []string{"one", "two"} {
		go func() { replies <- answer("live", s) }()
	}
	if (<-replies == nil) == (<-replies == nil) {
		t.Fatal("only one answer may commit")
	}
	decisions = currentDecisions(t, run)
	if decisions[0].Answer != "" || decisions[1].Answer == "" || len(decisions[1].Recipients) != 2 {
		t.Fatal(decisions)
	}
}

func TestDecisionTimeoutReleasesSlot(t *testing.T) {
	fixture(t, "")
	run, err := dispatchTestRun(t, "--local")
	must(t, err)
	run.Config.TimeoutMinutes = 0
	run.workerSlots = make(chan struct{}, 1)
	run.workerSlots <- struct{}{}
	timeout := run.askChef(t.Context(), "worker-1", "Which shape?")
	if timeout == nil || len(run.workerSlots) != 1 || currentDecisions(t, run)[0].pending() {
		t.Fatal("timeout was not closed", timeout)
	}
}
