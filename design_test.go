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
		func(p *Plan, c *Config) { p.Tasks = nil },
		func(p *Plan, c *Config) { p.Title = " " },
		func(p *Plan, c *Config) { p.Acceptance = " " },
		func(p *Plan, c *Config) { p.Design = " " },
		func(p *Plan, c *Config) { p.ReadOnly = []string{"one"} },
		func(p *Plan, c *Config) { p.Journeys = []Journey{{Repo: "one", Web: "home"}} },
		func(p *Plan, c *Config) { p.Web = "home" },
		func(p *Plan, c *Config) { p.IOS = "tap" },
		func(p *Plan, c *Config) { p.Mac = "click" },
		func(p *Plan, c *Config) { c.RequiredUI = "web" },
		func(p *Plan, c *Config) { c.TestCommand = "false" },
		func(p *Plan, c *Config) { p.Tasks = []Task{{Agent: "codex", Task: "build"}}; p.Web = "home" },
		func(p *Plan, c *Config) { p.Tasks = []Task{{Agent: "codex", Task: "build", NeedsDesign: true}} },
	} {
		p, j := figmaPlan(), &Run{}
		change(&p, &j.Config)
		if j.setPlan(p) == nil {
			t.Errorf("accepted %+v with %+v", p, j.Config)
		}
	}
}

func TestFigmaOnlySingleRepository(t *testing.T) {
	fixture(t, "design")
	p, e := discoverProject(t.Context(), ".")
	must(t, e)
	plan := figmaPlan()
	plan.Design = "Create a new design"
	refs := gitOutput(t, "show-ref")
	j := projectRun(t, p, plan, "--figma", "--workers", "codex")
	must(t, runController(t.Context(), j))
	j = reloaded(t, j)
	if j.Phase != "done" || j.Base != "" || j.Candidate != "" || j.Saved != "" || j.PR != "" || j.Releasing || len(j.TaskCommits)+len(j.Reports)+len(openPanels(j)) != 0 {
		t.Fatal(j)
	}
	if got := read(t, os.Getenv("TRACE")); got != "designer\n" {
		t.Fatal(got)
	}
	if _, e := os.Stat(j.designDir()); !os.IsNotExist(e) {
		t.Fatal("workspace retained", e)
	}
	d, e := j.readDesign()
	must(t, e)
	if d.fileKey() != "fixture" || d.Frames[0] != "1:2" {
		t.Fatal(d)
	}
	must(t, j.cleanup(t.Context(), false, false))
	if _, e := j.readDesign(); e != nil {
		t.Fatal("lost handoff", e)
	}
	if read(t, "README") != "uncommitted" || refs != gitOutput(t, "show-ref") || strings.Count(gitOutput(t, "worktree", "list", "--porcelain"), "worktree ") != 1 {
		t.Fatal("checkout changed")
	}
}

func TestFigmaOnlyDecision(t *testing.T) {
	p := projectFixture(t, "askdesign", false)
	t.Setenv("KITCHEN_WATCH_KEY", strings.Repeat("a", 32))
	j := projectRun(t, p, figmaPlan(), "--jobs", "1")
	ctx, done := runInBackground(t, j)
	requireWake(t, ctx, "still active")
	d := currentDecisions(t, j)[0]
	if d.From != "designer" || reloaded(t, j).Phase != "designing" {
		t.Fatal(d)
	}
	must(t, answerQuestion(ctx, j.ID, d.ID, "all", strings.NewReader("Use the compact variant")))
	must(t, <-done)
	checkReceipts(t, j, "designer")
	requireWake(t, ctx, "controller stopped")
	msgs := prompts(t, j, "designer")
	if len(msgs) != 2 || !strings.Contains(msgs[1], "Use the compact variant") || strings.Count(read(t, os.Getenv("TRACE")+".herdr"), "agent start ") != 1 {
		t.Fatal("designer session lost")
	}
	must(t, j.cleanup(t.Context(), false, true))
	checkOriginals(t, p, j)
}

func TestFigmaOnlyRecovery(t *testing.T) {
	fixture(t, "blocked-design")
	p, e := discoverProject(t.Context(), ".")
	must(t, e)
	j := projectRun(t, p, figmaPlan(), "--local")
	for _, mode := range []string{"blocked-design", "bad-design", "other-design"} {
		t.Setenv("MODE", mode)
		if e = runController(t.Context(), j); e == nil || reloaded(t, j).Phase != "blocked" {
			t.Fatal(mode, e)
		}
		if _, e = j.readDesign(); !os.IsNotExist(e) {
			t.Fatal(mode, "saved a failed result", e)
		}
	}
	t.Setenv("MODE", "design")
	must(t, runController(t.Context(), j))
	j = reloaded(t, j)
	if j.Phase != "done" || strings.Count(read(t, os.Getenv("TRACE")+".herdr"), "agent start ") != 1 {
		t.Fatal(j)
	}
	before := len(prompts(t, j, "designer"))
	must(t, j.enterPhase("interrupted"))
	must(t, runController(t.Context(), j))
	must(t, os.WriteFile(j.path("figma.json"), []byte("invalid"), 0600))
	must(t, j.enterPhase("interrupted"))
	if e := runController(t.Context(), j); e == nil || len(prompts(t, j, "designer")) != before {
		t.Fatal("replayed a completed edit", e)
	}
}

func TestFigmaOnlyLateHandoff(t *testing.T) {
	fixture(t, "hang")
	p, e := discoverProject(t.Context(), ".")
	must(t, e)
	j := projectRun(t, p, figmaPlan())
	ctx, done := runInBackground(t, j)
	var pending Panel
	until(t, ctx, func() bool {
		ps := openPanels(j)
		if len(ps) != 1 || ps[0].State != "working" || ps[0].PendingResult == "" {
			return false
		}
		pending = ps[0]
		return true
	})
	must(t, cli(ctx, []string{"stop", j.ID}))
	if <-done == nil {
		t.Fatal("expected interruption")
	}
	must(t, os.Remove(filepath.Join(os.Getenv("TRACE")+".panes", pending.AgentName+".busy")))
	if runController(t.Context(), j) == nil {
		t.Fatal("replaced a pending Designer")
	}
	must(t, os.WriteFile(pending.PendingResult, []byte("{"), 0600))
	if err := runController(t.Context(), j); err == nil || !strings.Contains(err.Error(), "invalid pending Figma handoff") {
		t.Fatal("retried an incomplete handoff", err)
	}
	wrong := Design{Status: "PASS", URL: "https://figma.com/file/other/UI", Detail: "different file", Frames: []string{"2:3"}}
	must(t, saveJSON(pending.PendingResult, wrong))
	if err := runController(t.Context(), j); err == nil || !strings.Contains(err.Error(), "different Figma file") {
		t.Fatal("accepted a different file after restart", err)
	}
	d := Design{Status: "PASS", URL: "https://figma.com/file/fixture/Updated", Detail: "verified both states", Frames: []string{"2:3"}}
	must(t, saveJSON(pending.PendingResult, d))
	must(t, runController(t.Context(), j))
	got, e := j.readDesign()
	must(t, e)
	if got.URL != d.URL || len(prompts(t, j, "designer")) != 1 || reloaded(t, j).Phase != "done" {
		t.Fatal("late handoff was lost or repeated", got)
	}
}
