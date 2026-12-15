package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func repoGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, e := git(t.Context(), dir, args...)
	must(t, e)
	return out
}

func projectFixture(t *testing.T, mode string, remote bool) Project {
	t.Helper()
	fixture(t, mode)
	home := os.Getenv("HOME")
	dir := filepath.Join(home, "group with spaces")
	must(t, os.Mkdir(dir, 0700))
	t.Chdir(dir)
	for _, name := range []string{"one", "two words", "zeta"} {
		gitOutput(t, "init", "-b", "main", name)
		file := filepath.Join(name, "README")
		must(t, os.WriteFile(file, []byte(name), 0600))
		repoGit(t, name, "add", "README")
		repoGit(t, name, "commit", "-m", "initial "+name)
		if remote {
			bare := filepath.Join(home, name+".git")
			gitOutput(t, "init", "--bare", "-b", "main", bare)
			repoGit(t, name, "remote", "add", "origin", bare)
			repoGit(t, name, "push", "origin", "main")
		}
		must(t, os.WriteFile(file, []byte("uncommitted "+name), 0600))
	}
	must(t, os.Mkdir("notes", 0700))
	must(t, os.WriteFile("notes/draft", []byte("private"), 0600))
	gitOutput(t, "init", "notes/nested")
	gitOutput(t, "init", ".hidden")
	must(t, os.Symlink("one", "alias"))
	p, e := discoverProject(t.Context(), ".")
	must(t, e)
	if !slices.Equal(p.memberNames(), []string{"one", "two words", "zeta"}) {
		t.Fatal(p)
	}
	return p
}

func projectPlan() Plan {
	return Plan{Title: "Shared protocol", Acceptance: "the protocol must agree", Tasks: []Task{
		{Repo: "one", Agent: "claude", Task: "define protocol", Paths: []string{"README"}},
		{Repo: "two words", Agent: "codex", Task: "consume protocol", After: []int{1}, Paths: []string{"README"}},
		{Repo: "zeta", Agent: "claude", Task: "forward result", After: []int{2}},
	}}
}

func submitProject(t *testing.T, p Project, plan Plan, flags ...string) (*Run, error) {
	t.Helper()
	c, _, e := chefOptions(t.Context(), flags)
	must(t, e)
	t.Setenv("KITCHEN_SESSION", toJSON(ChefSession{Root: p.Root, Members: p.Members, Config: c}))
	return dispatch(t.Context(), strings.NewReader(toJSON(Request{"one project", plan})))
}

func projectRun(t *testing.T, p Project, plan Plan, flags ...string) *Run {
	t.Helper()
	j, e := submitProject(t, p, plan, flags...)
	must(t, e)
	return j
}

func reloaded(t *testing.T, j *Run) *Run {
	t.Helper()
	latest, e := loadRun(j.ID)
	must(t, e)
	return latest
}

func checkOriginals(t *testing.T, p Project, j *Run) {
	t.Helper()
	if _, e := os.Lstat(".git"); !os.IsNotExist(e) || read(t, "notes/draft") != "private" {
		t.Fatal("changed the parent directory")
	}
	for _, name := range p.memberNames() {
		if read(t, filepath.Join(name, "README")) != "uncommitted "+name || repoGit(t, name, "branch", "--show-current") != "main" {
			t.Fatal("changed original checkout", name)
		}
		if strings.Count(repoGit(t, name, "worktree", "list", "--porcelain"), "worktree ") != 1 || repoGit(t, name, "for-each-ref", "refs/kitchen/"+j.ID) != "" {
			t.Fatal("worktrees or pins retained", name, repoGit(t, name, "worktree", "list"))
		}
	}
}

func TestProjectDiscoveryAndScope(t *testing.T) {
	p := projectFixture(t, "project", false)
	role := p.chefPrompt("default", 4)
	line, _, _ := strings.Cut(strings.SplitN(role, "Plan schema: ", 2)[1], "\n3. ")
	if !json.Valid([]byte(line)) || !strings.Contains(role, `"required":["repo","agent","task"]`) || strings.Contains(role, "notes") {
		t.Fatal("unexpected project schema", role)
	}
	must(t, os.Mkdir("one/sub", 0700))
	single, e := discoverProject(t.Context(), "one/sub")
	must(t, e)
	if single.Root != filepath.Join(p.Root, "one") || len(single.Members) != 0 {
		t.Fatal(single)
	}
	for _, name := range []string{"", "../one", "notes", "alias", "notes/nested", ".hidden", "ONE", "one/sub", "/tmp"} {
		plan := projectPlan()
		plan.Tasks[0].Repo = name
		if _, e := submitProject(t, p, plan, "--local"); e == nil {
			t.Fatalf("accepted %q", name)
		}
	}
	plan := projectPlan()
	plan.ReadOnly = []string{"zeta"}
	if _, e := submitProject(t, p, plan, "--local"); e == nil {
		t.Fatal("writable reference")
	}
	plan = projectPlan()
	plan.Web = "flow"
	if _, e := submitProject(t, p, plan, "--local"); e == nil {
		t.Fatal("unassigned UI")
	}
	plan = projectPlan()
	plan.Tasks[1].After = []int{3}
	if _, e := submitProject(t, p, plan, "--local"); e == nil {
		t.Fatal("forward dependency")
	}
	j := projectRun(t, p, projectPlan(), "--local")
	must(t, os.Rename("one", "previous"))
	gitOutput(t, "init", "one")
	if _, e := submitProject(t, p, projectPlan(), "--local"); e == nil {
		t.Fatal("accepted new repositories without restarting Chef")
	}
	if e := runController(t.Context(), j); e == nil || !strings.Contains(e.Error(), "replaced") {
		t.Fatal(e)
	}
}

func TestProjectChain(t *testing.T) {
	p := projectFixture(t, "project-chain", false)
	plan := projectPlan()
	plan.Tasks = append(plan.Tasks, Task{Repo: "one", Agent: "codex", Task: "round trip", After: []int{3}})
	j := projectRun(t, p, plan, "--local", "--jobs", "2")
	must(t, runController(t.Context(), j))
	j = reloaded(t, j)
	if j.Phase != "done" || len(j.Reports) != 8 {
		t.Fatalf("%s %#v", j.Phase, j.Reports)
	}
	for _, r := range j.targets() {
		if !r.Published || repoGit(t, r.Dir, "rev-parse", j.resultBranch()) != r.Candidate || repoGit(t, r.Dir, "branch", "--list", j.recoveryBranch()) != "" {
			t.Fatal(r)
		}
		for i, task := range j.Plan.Tasks {
			_, e := git(t.Context(), r.Dir, "merge-base", "--is-ancestor", j.TaskCommits[i], r.Candidate)
			if (task.Repo == r.Name) != (e == nil) {
				t.Fatal("unexpected history", r.Name, task.Repo)
			}
		}
	}
	trace := read(t, os.Getenv("TRACE"))
	for _, s := range []string{"review one codex", "review one claude", "review two words claude", "review zeta codex", "integration"} {
		if strings.Count(trace, s) != 1 {
			t.Fatal(trace)
		}
	}
	checkOriginals(t, p, j)
	must(t, j.cleanup(t.Context(), false, false))
}
func TestProjectGates(t *testing.T) {
	for _, mode := range []string{"project-block", "project-dirty", "project-bad", "project-tamper", "project-pause"} {
		t.Run(mode, func(t *testing.T) {
			p := projectFixture(t, mode, false)
			j := projectRun(t, p, projectPlan(), "--local")
			if e := runController(t.Context(), j); e == nil {
				t.Fatal("unexpected publication")
			}
			j = reloaded(t, j)
			if j.Round != 0 || j.Phase != "blocked" || j.Releasing {
				t.Fatal(j.Problem)
			}
			for _, r := range j.targets() {
				if repoGit(t, r.Dir, "branch", "--list", j.resultBranch()) != "" {
					t.Fatal("early branch", r.Name)
				}
			}
			switch mode {
			case "project-tamper":
				if !strings.Contains(j.Problem, "reference") || j.TaskCommits[1] != "" {
					t.Fatal(j.Problem)
				}
				must(t, j.cleanup(t.Context(), true, false))
			case "project-pause", "project-block":
				prior := j.TaskCommits[0]
				if prior == "" {
					t.Fatal("lost earlier task")
				}
				if mode == "project-block" {
					for _, r := range j.targets() {
						if repoGit(t, r.Dir, "rev-parse", j.recoveryBranch()) != r.Candidate {
							t.Fatal("missing recovery", r.Name)
						}
					}
				}
				t.Setenv("MODE", "project")
				must(t, runController(t.Context(), j))
				j = reloaded(t, j)
				if j.TaskCommits[0] != prior || j.Phase != "done" || len(prompts(t, j, "worker-1")) != 1 {
					t.Fatal("repeated work")
				}
				must(t, j.cleanup(t.Context(), false, false))
			default:
				if len(j.Reports) == 0 || j.Reports[len(j.Reports)-1].Name != "integration" {
					t.Fatal("did not reach integration", j.Problem)
				}
				must(t, j.cleanup(t.Context(), true, true))
			}
			checkOriginals(t, p, j)
		})
	}
}

func TestProjectCorrections(t *testing.T) {
	for _, mode := range []string{"project-fix", "project-review"} {
		t.Run(mode, func(t *testing.T) {
			p := projectFixture(t, mode, false)
			j := projectRun(t, p, projectPlan(), "--local")
			must(t, runController(t.Context(), j))
			j = reloaded(t, j)
			if j.Round != 1 || repoGit(t, "two words", "show", j.resultBranch()+":fixed") != "repaired" {
				t.Fatal(j)
			}
			trace := read(t, os.Getenv("TRACE"))
			if strings.Count(trace, "fix\n") != 1 || strings.Count(trace, "review ") != 6 || !strings.HasSuffix(trace, "integration\n") {
				t.Fatal(trace)
			}
			if len(prompts(t, j, "worker-2")) != 2 || len(prompts(t, j, "worker-1")) != 1 {
				t.Fatal("wrong worker")
			}
			checkOriginals(t, p, j)
		})
	}
}

func TestProjectReferenceAndUI(t *testing.T) {
	p := projectFixture(t, "project-read", false)
	screen(t)
	plan := projectPlan()
	plan.Tasks = plan.Tasks[:2]
	plan.ReadOnly = []string{"zeta"}
	plan.Design = "Shared frames"
	plan.Tasks[1].NeedsDesign = true
	plan.Journeys = []Journey{{Repo: "two words", Web: "open home"}}
	j := projectRun(t, p, plan, "--local", "--figma", "--ui", "web", "--test", `test -s ../zeta/README && test -s ../one/a && test -s '../two words/b'`)
	must(t, runController(t.Context(), j))
	j = reloaded(t, j)
	if j.target("zeta").Published || repoGit(t, "zeta", "branch", "--list", "kitchen*") != "" {
		t.Fatal("read-only branch")
	}
	if len(j.Reports) != 7 {
		t.Fatal(j.Reports)
	}
	for _, r := range j.Reports {
		if r.Repo == "zeta" || strings.HasPrefix(r.Name, "ui-") && r.Repo != "two words" {
			t.Fatal(r)
		}
	}
	trace := read(t, os.Getenv("TRACE"))
	if strings.Count(trace, "ui two words") != 1 || !strings.Contains(trace, "compared") {
		t.Fatal(trace)
	}
	checkOriginals(t, p, j)
}

func TestProjectAskAndShare(t *testing.T) {
	p := projectFixture(t, "project-ask", false)
	t.Setenv("KITCHEN_WATCH_KEY", strings.Repeat("b", 32))
	plan := projectPlan()
	plan.Tasks[1].After = nil
	plan.Tasks[2].After = []int{1}
	j := projectRun(t, p, plan, "--local", "--jobs", "2")
	ctx, done := runInBackground(t, j)
	requireWake(t, ctx, "still active")
	until(t, ctx, func() bool { return reloaded(t, j).TaskCommits[1] != "" })
	if len(prompts(t, j, "worker-3")) != 0 {
		t.Fatal("unresolved dependency")
	}
	ds := currentDecisions(t, j)
	if len(ds) != 1 || ds[0].From != "worker-1" {
		t.Fatal(ds)
	}
	must(t, answerQuestion(ctx, j.ID, ds[0].ID, "worker-2", strings.NewReader("Use stable IDs")))
	must(t, <-done)
	ds = currentDecisions(t, j)
	if len(ds[0].unacknowledged()) != 0 || !strings.Contains(read(t, os.Getenv("TRACE")), "recheck two words") {
		t.Fatal(ds)
	}
	for _, role := range []string{"worker-1", "worker-2", "worker-3", "r0-integration"} {
		if !strings.Contains(strings.Join(prompts(t, j, role), "\n"), "Use stable IDs") {
			t.Fatal("missing decision", role)
		}
	}
	checkOriginals(t, p, j)
}
func TestProjectPartialPublication(t *testing.T) {
	p := projectFixture(t, "project-partial", true)
	j := projectRun(t, p, projectPlan())
	if e := runController(t.Context(), j); e == nil {
		t.Fatal("missing PR failure")
	}
	j = reloaded(t, j)
	if !j.Releasing || j.Phase != "blocked" || !j.target("one").Published || j.target("two words").Published || j.target("zeta").Published {
		t.Fatal(j.Problem)
	}
	if !strings.Contains(j.target("one").PR, "example/one/pull/1") || repoGit(t, "zeta", "ls-remote", "origin", "refs/heads/"+j.resultBranch()) != "" {
		t.Fatal("wrong publication order")
	}
	if clarify(j.ID, strings.NewReader("change scope")) == nil {
		t.Fatal("mutated frozen revision")
	}
	t.Setenv("MODE", "project")
	must(t, runController(t.Context(), j))
	j = reloaded(t, j)
	trace := read(t, os.Getenv("TRACE"))
	if strings.Count(trace, "created ") != 3 || strings.Count(trace, "created one\n") != 1 || strings.Count(trace, "integration\n") != 1 {
		t.Fatal(trace)
	}
	for _, r := range j.targets() {
		if !r.Published || !strings.HasSuffix(r.PR, "/"+strings.ReplaceAll(r.Name, " ", "-")+"/pull/1") || !strings.HasPrefix(repoGit(t, r.Dir, "ls-remote", "origin", "refs/heads/"+j.resultBranch()), r.Candidate+"\t") {
			t.Fatal("wrong PR", r.Name, r.PR)
		}
		if repoGit(t, r.Dir, "rev-parse", "main") != r.Base {
			t.Fatal("moved main")
		}
	}
	checkOriginals(t, p, j)
}

func TestProjectPreflight(t *testing.T) {
	p := projectFixture(t, "project", true)
	j := projectRun(t, p, projectPlan())
	repoGit(t, "zeta", "push", "origin", "HEAD:refs/heads/"+j.resultBranch())
	if e := runController(t.Context(), j); e == nil || !strings.Contains(e.Error(), "remote result branch changed") {
		t.Fatal(e)
	}
	for _, name := range []string{"one", "two words"} {
		if repoGit(t, name, "branch", "--list", j.resultBranch()) != "" || repoGit(t, name, "ls-remote", "origin", "refs/heads/"+j.resultBranch()) != "" {
			t.Fatal("published before checking every destination")
		}
	}
	if !strings.HasPrefix(repoGit(t, "zeta", "ls-remote", "origin", "refs/heads/"+j.resultBranch()), j.target("zeta").Base+"\t") {
		t.Fatal("overwrote a preexisting remote branch")
	}
	must(t, j.cleanup(t.Context(), true, false))
	checkOriginals(t, p, j)
}

func TestProjectRefresh(t *testing.T) {
	p := projectFixture(t, "project", true)
	j := projectRun(t, p, projectPlan())
	for _, name := range p.memberNames() {
		repoGit(t, name, "commit", "--allow-empty", "-m", "upstream "+name)
		repoGit(t, name, "push", "origin", "main")
	}
	must(t, runController(t.Context(), j))
	j = reloaded(t, j)
	trace := read(t, os.Getenv("TRACE"))
	if j.BaseUpdates != 1 || strings.Count(trace, "review ") != 6 || strings.Count(trace, "integration\n") != 2 {
		t.Fatal(trace)
	}
	for _, r := range j.targets() {
		if r.Base != repoGit(t, r.Dir, "rev-parse", "HEAD") {
			t.Fatal("base mismatch")
		}
		repoGit(t, r.Dir, "merge-base", "--is-ancestor", r.Base, r.Candidate)
	}
	checkOriginals(t, p, j)
}
func TestProjectSubset(t *testing.T) {
	p := projectFixture(t, "project-only", false)
	plan := projectPlan()
	plan.Tasks = plan.Tasks[:1]
	j := projectRun(t, p, plan, "--local")
	must(t, runController(t.Context(), j))
	j = reloaded(t, j)
	if len(j.Repositories) != 1 || len(j.Reports) != 2 || !j.target("one").Published {
		t.Fatal(j)
	}
	for _, name := range []string{"two words", "zeta"} {
		if repoGit(t, name, "branch", "--list", "kitchen*") != "" {
			t.Fatal("unexpected publication", name)
		}
	}
	checkOriginals(t, p, j)
}

func TestProjectVisualRepair(t *testing.T) {
	p := projectFixture(t, "project-visual", false)
	screen(t)
	plan := projectPlan()
	plan.Design = "spec"
	plan.Tasks[1].NeedsDesign = true
	plan.Journeys = []Journey{{Repo: "two words", Web: "check layout"}}
	j := projectRun(t, p, plan, "--local")
	must(t, runController(t.Context(), j))
	j = reloaded(t, j)
	if j.Round != 1 || repoGit(t, "two words", "show", j.resultBranch()+":fixed") != "repaired" || strings.Count(read(t, os.Getenv("TRACE")), "compared") != 2 {
		t.Fatal(j.Reports)
	}
	checkOriginals(t, p, j)
}

func TestProjectDelayedHandoff(t *testing.T) {
	p := projectFixture(t, "project-delayed", false)
	j := projectRun(t, p, projectPlan(), "--local")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runController(ctx, j) }()
	var worker Panel
	until(t, ctx, func() bool {
		for _, p := range openPanels(j) {
			if p.Role == "worker-2" && p.PendingResult != "" && p.State == "working" {
				if _, e := os.Stat(p.PendingResult); e == nil {
					worker = p
					return true
				}
			}
		}
		return false
	})
	cancel()
	if e := <-done; e == nil {
		t.Fatal("worker not interrupted")
	}
	must(t, os.Remove(os.Getenv("TRACE")+".panes/"+worker.AgentName+".busy"))
	peer := filepath.Join(filepath.Dir(worker.Dir), "one", "a")
	original := read(t, peer)
	must(t, os.WriteFile(peer, []byte("tampered"), 0600))
	if e := runController(t.Context(), j); e == nil || !strings.Contains(e.Error(), "reference") {
		t.Fatal("accepted modified reference", e)
	}
	must(t, os.WriteFile(peer, []byte(original), 0600))
	must(t, runController(t.Context(), j))
	j = reloaded(t, j)
	if j.Phase != "done" || len(prompts(t, j, "worker-2")) != 1 {
		t.Fatal("late result not recovered")
	}
	checkOriginals(t, p, j)
}

func TestProjectInputFrontier(t *testing.T) {
	plan := Plan{}
	j := Run{Plan: &plan}
	for i := 0; i < 32; i++ {
		task := Task{Repo: "one"}
		if i > 0 {
			task.After = []int{i}
		}
		if i%2 == 1 {
			task.Repo = "two"
		}
		plan.Tasks = append(plan.Tasks, task)
		j.TaskCommits = append(j.TaskCommits, workerRole(i))
	}
	if heads := j.taskInputs(-1); !slices.Equal(heads["one"], []string{"worker-31"}) || !slices.Equal(heads["two"], []string{"worker-32"}) {
		t.Fatal(heads)
	}
	plan.Tasks[31].After = []int{2}
	if heads := j.taskInputs(-1); !slices.Equal(heads["two"], []string{"worker-30", "worker-32"}) {
		t.Fatal(heads)
	}
	if heads := j.taskInputs(31); !slices.Equal(heads["one"], []string{"worker-1"}) || !slices.Equal(heads["two"], []string{"worker-2"}) {
		t.Fatal(heads)
	}
}
func TestProjectSharedConflict(t *testing.T) {
	p := projectFixture(t, "project-conflict", false)
	plan := projectPlan()
	plan.Tasks = append(plan.Tasks[:1],
		Task{Repo: "one", Agent: "codex", Task: "parallel variant"},
		Task{Repo: "two words", Agent: "claude", Task: "first consumer", After: []int{1, 2}},
		Task{Repo: "zeta", Agent: "codex", Task: "second consumer", After: []int{2, 1}},
	)
	j := projectRun(t, p, plan, "--local", "--jobs", "4")
	must(t, runController(t.Context(), j))
	j = reloaded(t, j)
	trace := read(t, os.Getenv("TRACE"))
	if strings.Count(trace, "conflict\n") != 1 || repoGit(t, "one", "show", j.resultBranch()+":a") != "merged" {
		t.Fatal(trace)
	}
	checkOriginals(t, p, j)
}
