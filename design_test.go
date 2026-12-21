package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func figmaPlan() Plan {
	return Plan{
		Title:      "Update the status icon",
		Design:     "Edit https://www.figma.com/design/fixture/UI?node-id=1-2",
		Acceptance: "Inspect both states",
		Tasks:      []Task{},
	}
}

func TestFigmaOnlyPlan(t *testing.T) {
	for _, change := range []func(*Plan, *Config){
		func(plan *Plan, config *Config) { plan.Tasks = nil },
		func(plan *Plan, config *Config) { plan.Title = " " },
		func(plan *Plan, config *Config) { plan.Acceptance = " " },
		func(plan *Plan, config *Config) { plan.Design = " " },
		func(plan *Plan, config *Config) { plan.ReadOnly = []string{"one"} },
		func(plan *Plan, config *Config) { plan.Journeys = []Journey{{Repo: "one", Web: "home"}} },
		func(plan *Plan, config *Config) { plan.Web = "home" },
		func(plan *Plan, config *Config) { plan.IOS = "tap" },
		func(plan *Plan, config *Config) { plan.Mac = "click" },
		func(plan *Plan, config *Config) { config.RequiredUI = "web" },
		func(plan *Plan, config *Config) { config.TestCommand = "false" },
		func(plan *Plan, config *Config) {
			plan.Tasks = []Task{{Agent: "codex", Task: "build", Proof: reviewProof("build")}}
			plan.Web = "home"
		},
		func(plan *Plan, config *Config) {
			plan.Tasks = []Task{{Agent: "codex", Task: "build", Proof: reviewProof("build"), NeedsDesign: true}}
		},
	} {
		plan, run := figmaPlan(), &Run{}
		change(&plan, &run.Config)
		if run.setPlan(plan) == nil {
			t.Errorf("accepted %+v with %+v", plan, run.Config)
		}
	}
}

func TestFigmaOnlySingleRepository(t *testing.T) {
	fixture(t, "design")
	project, err := discoverProject(t.Context(), ".")
	must(t, err)
	plan := figmaPlan()
	plan.Design = "Create a new design"
	refs := gitOutput(t, "show-ref")
	run := projectRun(t, project, plan, "--figma", "--workers", "codex")
	must(t, runController(t.Context(), run))
	run = reloaded(t, run)
	if run.Phase != "done" || run.Base != "" || run.Candidate != "" || run.Saved != "" || run.PR != "" || run.Releasing || len(run.TaskCommits)+len(run.Reports)+len(openPanels(run)) != 0 {
		t.Fatal(run)
	}
	if got := read(t, os.Getenv("TRACE")); got != "designer\n" {
		t.Fatal(got)
	}
	if _, err := os.Stat(run.designDir()); !os.IsNotExist(err) {
		t.Fatal("workspace retained", err)
	}
	design, err := run.readDesign()
	must(t, err)
	if design.fileKey() != "fixture" || design.Frames[0] != "1:2" {
		t.Fatal(design)
	}
	must(t, run.cleanup(t.Context(), false, false))
	if _, err := run.readDesign(); err != nil {
		t.Fatal("lost handoff", err)
	}
	if read(t, "README") != "uncommitted" || refs != gitOutput(t, "show-ref") || strings.Count(gitOutput(t, "worktree", "list", "--porcelain"), "worktree ") != 1 {
		t.Fatal("checkout changed")
	}
}

func TestFigmaOnlyDecision(t *testing.T) {
	project := projectFixture(t, "askdesign", false)
	t.Setenv("KITCHEN_WATCH_KEY", strings.Repeat("a", 32))
	run := projectRun(t, project, figmaPlan(), "--jobs", "1")
	ctx, done := runInBackground(t, run)
	requireWake(t, ctx, "still active")
	decision := currentDecisions(t, run)[0]
	if decision.From != "designer" || reloaded(t, run).Phase != "designing" {
		t.Fatal(decision)
	}
	must(t, answerQuestion(ctx, run.ID, decision.ID, "all", strings.NewReader("Use the compact variant")))
	must(t, <-done)
	checkReceipts(t, run, "designer")
	requireWake(t, ctx, "controller stopped")
	msgs := prompts(t, run, "designer")
	if len(msgs) != 2 || !strings.Contains(msgs[1], "Use the compact variant") || strings.Count(read(t, os.Getenv("TRACE")+".herdr"), "agent start ") != 1 {
		t.Fatal("designer session lost")
	}
	must(t, run.cleanup(t.Context(), false, true))
	checkOriginals(t, project, run)
}

func TestFigmaOnlyRecovery(t *testing.T) {
	fixture(t, "blocked-design")
	project, err := discoverProject(t.Context(), ".")
	must(t, err)
	run := projectRun(t, project, figmaPlan(), "--local")
	for _, mode := range []string{"blocked-design", "bad-design", "other-design"} {
		t.Setenv("MODE", mode)
		if err = runController(t.Context(), run); err == nil || reloaded(t, run).Phase != "blocked" {
			t.Fatal(mode, err)
		}
		if _, err = run.readDesign(); !os.IsNotExist(err) {
			t.Fatal(mode, "saved a failed result", err)
		}
	}
	t.Setenv("MODE", "design")
	must(t, runController(t.Context(), run))
	run = reloaded(t, run)
	if run.Phase != "done" || strings.Count(read(t, os.Getenv("TRACE")+".herdr"), "agent start ") != 1 {
		t.Fatal(run)
	}
	before := len(prompts(t, run, "designer"))
	must(t, run.enterPhase("interrupted"))
	must(t, runController(t.Context(), run))
	must(t, os.WriteFile(run.path("figma.json"), []byte("invalid"), 0600))
	must(t, run.enterPhase("interrupted"))
	if err := runController(t.Context(), run); err == nil || len(prompts(t, run, "designer")) != before {
		t.Fatal("replayed a completed edit", err)
	}
}

func TestFigmaOnlyLateHandoff(t *testing.T) {
	fixture(t, "hang")
	project, err := discoverProject(t.Context(), ".")
	must(t, err)
	run := projectRun(t, project, figmaPlan())
	ctx, done := runInBackground(t, run)
	var pending Panel
	until(t, ctx, func() bool {
		panels := openPanels(run)
		if len(panels) != 1 || panels[0].State != "working" || panels[0].PendingResult == "" {
			return false
		}
		pending = panels[0]
		return true
	})
	must(t, cli(ctx, []string{"stop", run.ID}))
	if <-done == nil {
		t.Fatal("expected interruption")
	}
	must(t, os.Remove(filepath.Join(os.Getenv("TRACE")+".panes", pending.AgentName+".busy")))
	if runController(t.Context(), run) == nil {
		t.Fatal("replaced a pending Designer")
	}
	must(t, os.WriteFile(pending.PendingResult, []byte("{"), 0600))
	if err := runController(t.Context(), run); err == nil || !strings.Contains(err.Error(), "invalid pending Figma handoff") {
		t.Fatal("retried an incomplete handoff", err)
	}
	wrong := Design{Status: "PASS", URL: "https://figma.com/file/other/UI", Detail: "different file", Frames: []string{"2:3"}}
	must(t, saveJSON(pending.PendingResult, wrong))
	if err := runController(t.Context(), run); err == nil || !strings.Contains(err.Error(), "different Figma file") {
		t.Fatal("accepted a different file after restart", err)
	}
	design := Design{Status: "PASS", URL: "https://figma.com/file/fixture/Updated", Detail: "verified both states", Frames: []string{"2:3"}}
	must(t, saveJSON(pending.PendingResult, design))
	must(t, runController(t.Context(), run))
	got, err := run.readDesign()
	must(t, err)
	if got.URL != design.URL || len(prompts(t, run, "designer")) != 1 || reloaded(t, run).Phase != "done" {
		t.Fatal("late handoff was lost or repeated", got)
	}
}
