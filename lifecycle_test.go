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
	j, e := startRun(t, "--local", "--fixes", "1")
	if e == nil || j.Problem != fixLimitReached || gitOutput(t, "rev-parse", j.recoveryBranch()) != j.Candidate {
		t.Fatal(j, e)
	}
	if j.extendFixes(11) == nil {
		t.Fatal("unbounded extension")
	}
	must(t, j.extendFixes(1))
	t.Setenv("MODE", "")
	must(t, runController(t.Context(), j))
	after, e := loadRun(j.ID)
	must(t, e)
	if after.Phase != "done" || after.Candidate != j.Candidate || after.Config.MaxFixes != 2 {
		t.Fatal(after)
	}
	if gitOutput(t, "branch", "--list", j.recoveryBranch()) != "" || gitOutput(t, "rev-parse", j.resultBranch()) != j.Candidate {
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
	j, e := startRun(t, "--local", "--fixes", "0")
	if e == nil {
		t.Fatal("expected failed gate")
	}
	gitOutput(t, "branch", "-f", j.recoveryBranch(), j.Base)
	if err := runController(t.Context(), j); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatal(err)
	}
	if gitOutput(t, "rev-parse", j.recoveryBranch()) != j.Base {
		t.Fatal("edits overwritten")
	}
}
func TestCheapFailureSkipsScreens(t *testing.T) {
	j := designRun(t, "blocked")
	if runController(t.Context(), j) == nil {
		t.Fatal("expected blocked review")
	}
	data := read(t, os.Getenv("TRACE")+".herdr")
	if strings.Contains(data, "r0-ui-") || strings.Contains(read(t, os.Getenv("TRACE")), "compared") {
		t.Fatal("premature UI")
	}
	if len(openPanels(j)) > 3 {
		t.Fatal("unbounded panel count")
	}
	t.Setenv("MODE", "design")
	must(t, runController(t.Context(), j))
	if !strings.Contains(read(t, os.Getenv("TRACE")), "compared") {
		t.Fatal("published without design review")
	}
}
func TestOwnerByFile(t *testing.T) {
	fixture(t, "")
	j, e := startRun(t, "--local")
	must(t, e)
	gitOutput(t, "checkout", "-q", "--detach", j.TaskCommits[1])
	must(t, os.WriteFile("b", []byte("new"), 0600))
	must(t, os.WriteFile("data.ts", []byte("data"), 0600))
	gitOutput(t, "add", "data.ts")
	gitOutput(t, "commit", "-qm", "data")
	j.TaskCommits[1] = gitOutput(t, "rev-parse", "HEAD")
	if j.owningTask(t.Context(), Report{Name: "review-codex", Detail: "bug in data.ts:72"}) != 1 {
		t.Fatal("wrong file owner")
	}
	j.Plan.Tasks[1].Paths = []string{"src/data/"}
	if j.owningTask(t.Context(), Report{Name: "review-claude", Detail: "src/data/other.ts:1"}) != 1 {
		t.Fatal("wrong path owner")
	}
}
func TestChefWakeOnce(t *testing.T) {
	fixture(t, "")
	j, e := dispatchTestRun(t, "--local")
	must(t, e)
	t.Setenv("KITCHEN_WATCH_KEY", "")
	settings, e := chefHooks("/stub/kitchen")
	must(t, e)
	if !strings.Contains(settings, "asyncRewake") || !strings.Contains(settings, "_watch") {
		t.Fatal(settings)
	}
	must(t, armWatcher(j))
	out := new(bytes.Buffer)
	must(t, j.enterPhase("blocked"))
	wake, e := watchChef(t.Context(), out, time.Millisecond)
	must(t, e)
	if !wake || !strings.Contains(out.String(), j.ID) {
		t.Fatal(out)
	}
	wake, e = watchChef(t.Context(), out, time.Millisecond)
	must(t, e)
	if wake {
		t.Fatal("duplicate notification")
	}
}
func TestLateHandoff(t *testing.T) {
	fixture(t, "hang")
	j, e := dispatchTestRun(t, "--local")
	must(t, e)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if runController(ctx, j) == nil {
		t.Fatal("expected timeout")
	}
	trace := read(t, os.Getenv("TRACE")+".herdr")
	if runController(t.Context(), j) == nil {
		t.Fatal("duplicated live job")
	}
	if strings.Count(read(t, os.Getenv("TRACE")+".herdr"), "agent prompt ") != strings.Count(trace, "agent prompt ") {
		t.Fatal("resent pending work")
	}
	for _, p := range openPanels(j) {
		if p.PendingResult == "" {
			t.Fatal(p)
		}
		must(t, os.Remove(os.Getenv("TRACE")+".panes/"+p.AgentName+".busy"))
		if e := j.settlePendingHandoffs(t.Context(), false); e == nil {
			t.Fatal("idle without result was retried")
		}
		file := "a"
		if p.Role == "worker-2" {
			file = "b"
		}
		must(t, os.WriteFile(filepath.Join(p.Dir, file), []byte("late"), 0600))
		must(t, saveJSON(p.PendingResult, Report{Status: "PASS", Detail: "late success"}))
	}
	t.Setenv("MODE", "")
	must(t, runController(t.Context(), j))
	trace = read(t, os.Getenv("TRACE")+".herdr")
	if strings.Count(trace, "agent prompt k-worker-") != 2 {
		t.Fatal(trace)
	}
}

func TestResumeRepairsExistingCandidate(t *testing.T) {
	fixture(t, "fix")
	j, e := startRun(t, "--local", "--fixes", "0")
	if e == nil || j.Problem != fixLimitReached {
		t.Fatal(j, e)
	}
	candidate := j.Candidate
	must(t, j.extendFixes(1))
	must(t, runController(t.Context(), j))
	after, e := loadRun(j.ID)
	must(t, e)
	if after.Phase != "done" || after.Round != 1 || gitOutput(t, "rev-parse", after.Candidate+"^") != candidate || gitOutput(t, "show", after.Candidate+":fixed") != "corrected" {
		t.Fatal(after)
	}
}

func TestChefRejectsDuplicate(t *testing.T) {
	fixture(t, "")
	t.Setenv("KITCHEN_WATCH_KEY", strings.Repeat("a", 32))
	j, e := dispatchTestRun(t, "--local")
	must(t, e)
	must(t, armWatcher(j))
	if unlock, e := reserveChef(t.Context(), ""); e == nil {
		unlock()
		t.Fatal("duplicate accepted")
	}
	must(t, j.enterPhase("interrupted"))
	unlock, e := reserveChef(t.Context(), "")
	must(t, e)
	unlock()
}
func TestSevenWorkersRetainOnlyTwo(t *testing.T) {
	fixture(t, "blocked")
	c, _, e := chefOptions(t.Context(), []string{"--local", "--jobs", "4"})
	must(t, e)
	p := Plan{Title: "Seven workers", Acceptance: "all modules"}
	for i := 0; i < 7; i++ {
		p.Tasks = append(p.Tasks, Task{Agent: "claude", Task: "write one module"})
	}
	j, e := createRun(t.Context(), c, Request{"seven", p})
	must(t, e)
	if runController(t.Context(), j) == nil {
		t.Fatal("review should block")
	}
	j, e = loadRun(j.ID)
	must(t, e)
	if j.Candidate == "" || len(openPanels(j)) != 2 || strings.Count(gitOutput(t, "worktree", "list"), "/trees/") != 2 {
		t.Fatal(j, openPanels(j))
	}
	for _, sha := range j.TaskCommits {
		gitOutput(t, "merge-base", "--is-ancestor", sha, j.recoveryBranch())
	}
	t.Setenv("MODE", "")
	must(t, runController(t.Context(), j))
	if len(openPanels(j)) != 0 || strings.Contains(gitOutput(t, "worktree", "list"), "/trees/") {
		t.Fatal("resources remain")
	}
}
