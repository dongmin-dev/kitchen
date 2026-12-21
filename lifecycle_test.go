package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBlockedRecoveryExtension(t *testing.T) {
	fixture(t, "broken")
	run, err := startRun(t, "--local", "--fixes", "1")
	if err == nil || run.Problem != fixLimitReached || gitOutput(t, "rev-parse", run.recoveryBranch()) != run.Candidate {
		t.Fatal(run, err)
	}
	if run.extendFixes(11) == nil {
		t.Fatal("unbounded extension")
	}
	must(t, run.extendFixes(1))
	t.Setenv("MODE", "")
	must(t, runController(t.Context(), run))
	after, err := loadRun(run.ID)
	must(t, err)
	if after.Phase != "done" || after.Candidate != run.Candidate || after.Config.MaxFixes != 2 {
		t.Fatal(after)
	}
	if gitOutput(t, "branch", "--list", run.recoveryBranch()) != "" || gitOutput(t, "rev-parse", run.resultBranch()) != run.Candidate {
		t.Fatal("failed to promote candidate")
	}
	trace := read(t, os.Getenv("TRACE")+".herdr")
	if strings.Count(trace, "workspace create") != 1 || strings.Count(trace, "pane close ") != strings.Count(trace, "agent start ") {
		t.Fatal(trace)
	}
	if strings.Contains(gitOutput(t, "worktree", "list"), "/trees/") {
		t.Fatal("worktrees leaked")
	}
}
func TestPreserveRecoveryEdits(t *testing.T) {
	fixture(t, "broken")
	run, err := startRun(t, "--local", "--fixes", "0")
	if err == nil {
		t.Fatal("expected failed gate")
	}
	gitOutput(t, "branch", "-f", run.recoveryBranch(), run.Base)
	if err := runController(t.Context(), run); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatal(err)
	}
	if gitOutput(t, "rev-parse", run.recoveryBranch()) != run.Base {
		t.Fatal("edits overwritten")
	}
}
func TestCheapFailureSkipsScreens(t *testing.T) {
	run := designRun(t, "blocked")
	if runController(t.Context(), run) == nil {
		t.Fatal("expected blocked review")
	}
	data := read(t, os.Getenv("TRACE")+".herdr")
	if strings.Contains(data, "r0-ui-") || strings.Contains(read(t, os.Getenv("TRACE")), "compared") {
		t.Fatal("premature UI")
	}
	if len(openPanels(run)) > 3 {
		t.Fatal("unbounded panel count")
	}
	t.Setenv("MODE", "design")
	must(t, runController(t.Context(), run))
	if !strings.Contains(read(t, os.Getenv("TRACE")), "compared") {
		t.Fatal("published without design review")
	}
}
func TestOwnerByFile(t *testing.T) {
	fixture(t, "")
	run, err := startRun(t, "--local")
	must(t, err)
	gitOutput(t, "checkout", "-q", "--detach", run.TaskCommits[1])
	must(t, os.WriteFile("b", []byte("new"), 0600))
	must(t, os.WriteFile("data.ts", []byte("data"), 0600))
	gitOutput(t, "add", "data.ts")
	gitOutput(t, "commit", "-qm", "data")
	run.TaskCommits[1] = gitOutput(t, "rev-parse", "HEAD")
	if run.owningTask(t.Context(), Report{Name: "review-codex", Detail: "bug in data.ts:72"}) != 1 {
		t.Fatal("wrong file owner")
	}
	run.Plan.Tasks[1].Paths = []string{"src/data/"}
	if run.owningTask(t.Context(), Report{Name: "review-claude", Detail: "src/data/other.ts:1"}) != 1 {
		t.Fatal("wrong path owner")
	}
}
func TestChefWakeOnce(t *testing.T) {
	fixture(t, "")
	run, err := dispatchTestRun(t, "--local")
	must(t, err)
	t.Setenv("KITCHEN_WATCH_KEY", "")
	settings, err := chefHooks("/stub/kitchen", "")
	must(t, err)
	if !strings.Contains(settings, "asyncRewake") || !strings.Contains(settings, "_watch") {
		t.Fatal(settings)
	}
	must(t, armWatcher(run))
	out := new(bytes.Buffer)
	must(t, run.enterPhase("blocked"))
	wake, err := watchChef(t.Context(), out, time.Millisecond)
	must(t, err)
	if !wake || !strings.Contains(out.String(), run.ID) {
		t.Fatal(out)
	}
	wake, err = watchChef(t.Context(), out, time.Millisecond)
	must(t, err)
	if wake {
		t.Fatal("duplicate notification")
	}
}
func TestLateHandoff(t *testing.T) {
	fixture(t, "hang")
	run, err := dispatchTestRun(t, "--local")
	must(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if runController(ctx, run) == nil {
		t.Fatal("expected timeout")
	}
	trace := read(t, os.Getenv("TRACE")+".herdr")
	if runController(t.Context(), run) == nil {
		t.Fatal("duplicated live job")
	}
	if strings.Count(read(t, os.Getenv("TRACE")+".herdr"), "agent prompt ") != strings.Count(trace, "agent prompt ") {
		t.Fatal("resent pending work")
	}
	for _, panel := range openPanels(run) {
		if panel.PendingResult == "" {
			t.Fatal(panel)
		}
		must(t, os.Remove(os.Getenv("TRACE")+".panes/"+panel.AgentName+".busy"))
		if err := run.settlePendingHandoffs(t.Context(), false); err == nil {
			t.Fatal("idle without result was retried")
		}
		file := "a"
		if panel.Role == "worker-2" {
			file = "b"
		}
		must(t, os.WriteFile(filepath.Join(panel.Dir, file), []byte("late"), 0600))
		must(t, saveJSON(panel.PendingResult, Report{Status: "PASS", Detail: "late success"}))
	}
	t.Setenv("MODE", "")
	must(t, runController(t.Context(), run))
	trace = read(t, os.Getenv("TRACE")+".herdr")
	if strings.Count(trace, "agent prompt k-worker-") != 2 {
		t.Fatal(trace)
	}
}

func TestResumeRepairsExistingCandidate(t *testing.T) {
	fixture(t, "fix")
	run, err := startRun(t, "--local", "--fixes", "0")
	if err == nil || run.Problem != fixLimitReached {
		t.Fatal(run, err)
	}
	candidate := run.Candidate
	must(t, run.extendFixes(1))
	must(t, runController(t.Context(), run))
	after, err := loadRun(run.ID)
	must(t, err)
	if after.Phase != "done" || after.Round != 1 || gitOutput(t, "rev-parse", after.Candidate+"^") != candidate || gitOutput(t, "show", after.Candidate+":fixed") != "corrected" {
		t.Fatal(after)
	}
}

func TestChefRejectsDuplicate(t *testing.T) {
	fixture(t, "")
	t.Setenv("KITCHEN_WATCH_KEY", strings.Repeat("a", 32))
	run, err := dispatchTestRun(t, "--local")
	must(t, err)
	must(t, armWatcher(run))
	if unlock, err := reserveChef(t.Context(), ""); err == nil {
		unlock()
		t.Fatal("duplicate accepted")
	}
	must(t, run.enterPhase("interrupted"))
	unlock, err := reserveChef(t.Context(), "")
	must(t, err)
	unlock()
}
func TestSevenWorkersRetainOnlyTwo(t *testing.T) {
	fixture(t, "blocked")
	config, _, err := chefOptions(t.Context(), []string{"--local", "--jobs", "4"})
	must(t, err)
	plan := Plan{Title: "Seven workers", Acceptance: "all modules"}
	for i := 0; i < 7; i++ {
		plan.Tasks = append(plan.Tasks, Task{Agent: "claude", Task: "write one module", Proof: reviewProof("write one module")})
	}
	run, err := createRun(t.Context(), config, Request{"seven", plan})
	must(t, err)
	if runController(t.Context(), run) == nil {
		t.Fatal("review should block")
	}
	run, err = loadRun(run.ID)
	must(t, err)
	if run.Candidate == "" || len(openPanels(run)) != 2 || strings.Count(gitOutput(t, "worktree", "list"), "/trees/") != 2 {
		t.Fatal(run, openPanels(run))
	}
	for _, sha := range run.TaskCommits {
		gitOutput(t, "merge-base", "--is-ancestor", sha, run.recoveryBranch())
	}
	t.Setenv("MODE", "")
	must(t, runController(t.Context(), run))
	if len(openPanels(run)) != 0 || strings.Contains(gitOutput(t, "worktree", "list"), "/trees/") {
		t.Fatal("resources remain")
	}
}
