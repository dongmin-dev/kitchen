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

func runInBackground(t *testing.T, j *Run) (context.Context, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	done := make(chan error, 1)
	exited := make(chan struct{})
	must(t, armWatcher(j))
	go func() { defer close(exited); done <- runController(ctx, j) }()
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

func currentDecisions(t *testing.T, j *Run) []Decision {
	t.Helper()
	ds, e := j.readDecisions()
	must(t, e)
	return ds
}

func requireWake(t *testing.T, ctx context.Context, expected string) string {
	t.Helper()
	var out bytes.Buffer
	c, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	ok, e := watchChef(c, &out, 20*time.Millisecond)
	must(t, e)
	if !ok || !strings.Contains(out.String(), expected) {
		t.Fatalf("missing %s in %s", expected, out.String())
	}
	return out.String()
}

func prompts(t *testing.T, j *Run, role string) []string {
	t.Helper()
	paths, e := filepath.Glob(j.path("*-" + role + "-*.md"))
	must(t, e)
	var result []string
	for _, path := range paths {
		result = append(result, read(t, path))
	}
	return result
}

func TestDecisionDuringParallelBuild(t *testing.T) {
	fixture(t, "consult")
	t.Setenv("KITCHEN_WATCH_KEY", strings.Repeat("a", 32))
	c, _, e := chefOptions(t.Context(), []string{"--local", "--jobs", "2"})
	must(t, e)
	plan := Plan{Title: "Decision flow", Acceptance: "verify", Tasks: []Task{
		{Agent: "claude", Task: "write a"}, {Agent: "codex", Task: "write b"}, {Agent: "claude", Task: "unrelated"},
		{Agent: "codex", Task: "consumer", After: []int{1}}, {Agent: "claude", Task: "transitive", After: []int{4}},
	}}
	j, e := createRun(t.Context(), c, Request{"test", plan})
	must(t, e)
	ctx, done := runInBackground(t, j)
	requireWake(t, ctx, "still active")
	var busy string
	until(t, ctx, func() bool {
		fresh, e := loadRun(j.ID)
		must(t, e)
		paths, _ := filepath.Glob(os.Getenv("TRACE") + ".panes/*.busy")
		if len(paths) != 1 || fresh.TaskCommits[2] == "" {
			return false
		}
		busy = paths[0]
		return len(prompts(t, j, "worker-2")) > 0
	})
	if len(prompts(t, j, "worker-4")) != 0 {
		t.Fatal("dependent ran before answer")
	}
	ds := currentDecisions(t, j)
	if len(ds) != 1 || !ds[0].Notified || ds[0].From != "worker-1" {
		t.Fatal(ds)
	}
	q := ds[0].ID
	if ids, e := j.claimUnnotifiedQuestions(ctx); e != nil || len(ids) > 0 {
		t.Fatal("repeated wake", e, ids)
	}
	if e = answerQuestion(ctx, j.ID, q, "worker-99", strings.NewReader("bad target")); e == nil {
		t.Fatal("invalid share")
	}
	must(t, answerQuestion(ctx, j.ID, q, "worker-2", strings.NewReader("StableIDsOnly")))
	if e = answerQuestion(ctx, j.ID, q, "", strings.NewReader("overwrite")); e == nil {
		t.Fatal("accepted duplicate")
	}
	until(t, ctx, func() bool { fresh, e := loadRun(j.ID); must(t, e); return fresh.TaskCommits[0] != "" })
	if len(prompts(t, j, "worker-2")) != 1 {
		t.Fatal("typed into busy pane")
	}
	must(t, os.Remove(busy))
	must(t, <-done)
	requireWake(t, ctx, "controller stopped")
	checkReceipts(t, j, "worker-1", "worker-2", "worker-4", "worker-5")
	for _, role := range []string{"worker-1", "worker-2", "worker-4", "worker-5", "r0-review-codex", "r0-tests"} {
		p := prompts(t, j, role)
		if len(p) == 0 || !strings.Contains(p[len(p)-1], "StableIDsOnly") {
			t.Fatal("missing decision", role)
		}
	}
	if strings.Contains(prompts(t, j, "worker-3")[0], "StableIDsOnly") {
		t.Fatal("unrelated disclosure")
	}
	trace := read(t, os.Getenv("TRACE")+".herdr")
	for _, role := range []string{"worker-1", "worker-2"} {
		if strings.Count(trace, "agent start k-"+role+"-") != 1 || strings.Count(trace, "agent prompt k-"+role+"-") != 2 {
			t.Fatal("session not reused", role)
		}
	}
	if len(openPanels(j)) != 0 {
		t.Fatal("panel leak")
	}
}

func TestTwoQuestionsOneSlot(t *testing.T) {
	fixture(t, "pair")
	t.Setenv("KITCHEN_WATCH_KEY", strings.Repeat("c", 32))
	j, e := dispatchTestRun(t, "--local", "--jobs", "1")
	must(t, e)
	ctx, done := runInBackground(t, j)
	until(t, ctx, func() bool { return len(currentDecisions(t, j)) == 2 })
	ds := currentDecisions(t, j)
	wake := requireWake(t, ctx, "still active")
	if !strings.Contains(wake, ds[0].ID) || !strings.Contains(wake, ds[1].ID) {
		t.Fatal(wake)
	}
	for i := 1; i >= 0; i-- {
		d := ds[i]
		must(t, answerQuestion(ctx, j.ID, d.ID, "", strings.NewReader("decision-"+d.From)))
	}
	must(t, <-done)
	for _, d := range ds {
		p := prompts(t, j, d.From)
		if len(p) != 2 || !strings.Contains(p[1], "decision-"+d.From) || strings.Count(p[1], "decision-worker-") != 1 {
			t.Fatal("misrouted", d)
		}
	}
	requireWake(t, ctx, "controller stopped")
}

func TestDecisionStopResume(t *testing.T) {
	fixture(t, "pause")
	t.Setenv("KITCHEN_WATCH_KEY", strings.Repeat("d", 32))
	j, e := dispatchTestRun(t, "--local")
	must(t, e)
	ctx, done := runInBackground(t, j)
	until(t, ctx, func() bool {
		fresh, e := loadRun(j.ID)
		must(t, e)
		return len(currentDecisions(t, j)) == 1 && fresh.TaskCommits[1] != ""
	})
	must(t, cli(ctx, []string{"stop", j.ID}))
	if <-done == nil {
		t.Fatal("expected interrupted")
	}
	old := currentDecisions(t, j)[0]
	if old.Closed == "" {
		t.Fatal("orphaned question")
	}
	_, done = runInBackground(t, j)
	until(t, ctx, func() bool { return len(currentDecisions(t, j)) == 2 })
	next := currentDecisions(t, j)[1]
	if answerQuestion(ctx, j.ID, old.ID, "", strings.NewReader("old")) == nil {
		t.Fatal("stale reply")
	}
	must(t, answerQuestion(ctx, j.ID, next.ID, "", strings.NewReader("continue")))
	must(t, <-done)
	if len(prompts(t, j, "worker-2")) != 1 {
		t.Fatal("duplicated completed work")
	}
}

func TestDesignDecision(t *testing.T) {
	j := designRun(t, "askdesign")
	t.Setenv("KITCHEN_WATCH_KEY", strings.Repeat("e", 32))
	ctx, done := runInBackground(t, j)
	requireWake(t, ctx, "still active")
	d := currentDecisions(t, j)[0]
	must(t, answerQuestion(ctx, j.ID, d.ID, "", strings.NewReader("KeepDarkMode")))
	must(t, <-done)
	if got := currentDecisions(t, j)[0].Recipients; !slices.Equal(got, []string{"designer", "worker-2"}) {
		t.Fatal(got)
	}
	if !strings.Contains(prompts(t, j, "worker-2")[0], "KeepDarkMode") {
		t.Fatal("design not propagated")
	}
}

func TestDecisionScopeAndDuplicateReplies(t *testing.T) {
	fixture(t, "pair")
	t.Setenv("KITCHEN_WATCH_KEY", strings.Repeat("b", 32))
	j, e := dispatchTestRun(t, "--local")
	must(t, e)
	lock, e := j.lock()
	must(t, e)
	defer lock.Close()
	must(t, j.enterPhase("implementing"))
	must(t, armWatcher(j))
	now := time.Now()
	ds := []Decision{
		{ID: "expired", From: "worker-1", Question: "why", Deadline: now.Add(-time.Second)},
		{ID: "live", From: "worker-1", Question: "what", Deadline: now.Add(time.Minute)},
	}
	must(t, saveJSON(j.path("decisions.json"), ds))
	answer := func(id, txt string) error {
		return answerQuestion(t.Context(), j.ID, id, "all", strings.NewReader(txt))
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
	r := make(chan error, 2)
	for _, s := range []string{"one", "two"} {
		go func() { r <- answer("live", s) }()
	}
	if (<-r == nil) == (<-r == nil) {
		t.Fatal("only one answer may commit")
	}
	ds = currentDecisions(t, j)
	if ds[0].Answer != "" || ds[1].Answer == "" || len(ds[1].Recipients) != 2 {
		t.Fatal(ds)
	}
}

func TestDecisionTimeoutReleasesSlot(t *testing.T) {
	fixture(t, "")
	j, e := dispatchTestRun(t, "--local")
	must(t, e)
	j.Config.TimeoutMinutes = 0
	j.workerSlots = make(chan struct{}, 1)
	j.workerSlots <- struct{}{}
	err := j.askChef(t.Context(), "worker-1", "Which shape?")
	if err == nil || len(j.workerSlots) != 1 || currentDecisions(t, j)[0].pending() {
		t.Fatal("timeout was not closed", err)
	}
}
