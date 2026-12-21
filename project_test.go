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
	out, err := git(t.Context(), dir, args...)
	must(t, err)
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
	project, err := discoverProject(t.Context(), ".")
	must(t, err)
	if !slices.Equal(project.memberNames(), []string{"one", "two words", "zeta"}) {
		t.Fatal(project)
	}
	return project
}

func projectPlan() Plan {
	return Plan{Title: "Shared protocol", Acceptance: "the protocol must agree", Tasks: []Task{
		{Repo: "one", Agent: "claude", Task: "define protocol", Proof: reviewProof("define protocol"), Paths: []string{"README"}},
		{Repo: "two words", Agent: "codex", Task: "consume protocol", Proof: reviewProof("consume protocol"), After: []int{1}, Paths: []string{"README"}},
		{Repo: "zeta", Agent: "claude", Task: "forward result", Proof: reviewProof("forward result"), After: []int{2}},
	}}
}

func submitProject(t *testing.T, project Project, plan Plan, flags ...string) (*Run, error) {
	t.Helper()
	config, _, err := chefOptions(t.Context(), flags)
	must(t, err)
	t.Setenv("KITCHEN_SESSION", toJSON(ChefSession{Root: project.Root, Members: project.Members, Config: config}))
	return dispatch(t.Context(), strings.NewReader(toJSON(Request{"one project", plan})))
}

func projectRun(t *testing.T, project Project, plan Plan, flags ...string) *Run {
	t.Helper()
	run, err := submitProject(t, project, plan, flags...)
	must(t, err)
	return run
}

func reloaded(t *testing.T, run *Run) *Run {
	t.Helper()
	latest, err := loadRun(run.ID)
	must(t, err)
	return latest
}

func checkOriginals(t *testing.T, project Project, run *Run) {
	t.Helper()
	if _, err := os.Lstat(".git"); !os.IsNotExist(err) || read(t, "notes/draft") != "private" {
		t.Fatal("changed the parent directory")
	}
	for _, name := range project.memberNames() {
		if read(t, filepath.Join(name, "README")) != "uncommitted "+name || repoGit(t, name, "branch", "--show-current") != "main" {
			t.Fatal("changed original checkout", name)
		}
		if strings.Count(repoGit(t, name, "worktree", "list", "--porcelain"), "worktree ") != 1 || repoGit(t, name, "for-each-ref", "refs/kitchen/"+run.ID) != "" {
			t.Fatal("worktrees or pins retained", name, repoGit(t, name, "worktree", "list"))
		}
	}
}

func TestProjectDiscoveryAndScope(t *testing.T) {
	project := projectFixture(t, "project", false)
	role := project.chefPrompt("default", 4)
	line, _, _ := strings.Cut(strings.SplitN(role, "Plan schema: ", 2)[1], "\n3. ")
	if !json.Valid([]byte(line)) || !strings.Contains(role, `"required":["repo","agent","task","proof"]`) || strings.Contains(role, "notes") {
		t.Fatal("unexpected project schema", role)
	}
	must(t, os.Mkdir("one/sub", 0700))
	single, err := discoverProject(t.Context(), "one/sub")
	must(t, err)
	if single.Root != filepath.Join(project.Root, "one") || len(single.Members) != 0 {
		t.Fatal(single)
	}
	for _, name := range []string{"", "../one", "notes", "alias", "notes/nested", ".hidden", "ONE", "one/sub", "/tmp"} {
		plan := projectPlan()
		plan.Tasks[0].Repo = name
		if _, err := submitProject(t, project, plan, "--local"); err == nil {
			t.Fatalf("accepted %q", name)
		}
	}
	plan := projectPlan()
	plan.ReadOnly = []string{"zeta"}
	if _, err := submitProject(t, project, plan, "--local"); err == nil {
		t.Fatal("writable reference")
	}
	plan = projectPlan()
	plan.Web = "flow"
	if _, err := submitProject(t, project, plan, "--local"); err == nil {
		t.Fatal("unassigned UI")
	}
	plan = projectPlan()
	plan.Tasks[1].After = []int{3}
	if _, err := submitProject(t, project, plan, "--local"); err == nil {
		t.Fatal("forward dependency")
	}
	run := projectRun(t, project, projectPlan(), "--local")
	must(t, os.Rename("one", "previous"))
	gitOutput(t, "init", "one")
	if _, err := submitProject(t, project, projectPlan(), "--local"); err == nil {
		t.Fatal("accepted new repositories without restarting Chef")
	}
	if err := runController(t.Context(), run); err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatal(err)
	}
}

func TestProjectChain(t *testing.T) {
	project := projectFixture(t, "project-chain", false)
	plan := projectPlan()
	plan.Tasks = append(plan.Tasks, Task{Repo: "one", Agent: "codex", Task: "round trip", Proof: reviewProof("round trip"), After: []int{3}})
	run := projectRun(t, project, plan, "--local", "--jobs", "2")
	must(t, runController(t.Context(), run))
	run = reloaded(t, run)
	if run.Phase != "done" || len(run.Reports) != 8 {
		t.Fatalf("%s %#v", run.Phase, run.Reports)
	}
	for _, target := range run.targets() {
		if !target.Published || repoGit(t, target.Dir, "rev-parse", run.resultBranch()) != target.Candidate || repoGit(t, target.Dir, "branch", "--list", run.recoveryBranch()) != "" {
			t.Fatal(target)
		}
		for i, task := range run.Plan.Tasks {
			_, err := git(t.Context(), target.Dir, "merge-base", "--is-ancestor", run.TaskCommits[i], target.Candidate)
			if (task.Repo == target.Name) != (err == nil) {
				t.Fatal("unexpected history", target.Name, task.Repo)
			}
		}
	}
	trace := read(t, os.Getenv("TRACE"))
	for _, s := range []string{"review one codex", "review one claude", "review two words claude", "review zeta codex", "integration"} {
		if strings.Count(trace, s) != 1 {
			t.Fatal(trace)
		}
	}
	checkOriginals(t, project, run)
	must(t, run.cleanup(t.Context(), false, false))
}
func TestProjectGates(t *testing.T) {
	for _, mode := range []string{"project-block", "project-dirty", "project-bad", "project-tamper", "project-pause"} {
		t.Run(mode, func(t *testing.T) {
			project := projectFixture(t, mode, false)
			run := projectRun(t, project, projectPlan(), "--local")
			if err := runController(t.Context(), run); err == nil {
				t.Fatal("unexpected publication")
			}
			run = reloaded(t, run)
			if run.Round != 0 || run.Phase != "blocked" || run.Releasing {
				t.Fatal(run.Problem)
			}
			for _, target := range run.targets() {
				if repoGit(t, target.Dir, "branch", "--list", run.resultBranch()) != "" {
					t.Fatal("early branch", target.Name)
				}
			}
			switch mode {
			case "project-tamper":
				if !strings.Contains(run.Problem, "reference") || run.TaskCommits[1] != "" {
					t.Fatal(run.Problem)
				}
				must(t, run.cleanup(t.Context(), true, false))
			case "project-pause", "project-block":
				prior := run.TaskCommits[0]
				if prior == "" {
					t.Fatal("lost earlier task")
				}
				if mode == "project-block" {
					for _, target := range run.targets() {
						if repoGit(t, target.Dir, "rev-parse", run.recoveryBranch()) != target.Candidate {
							t.Fatal("missing recovery", target.Name)
						}
					}
				}
				t.Setenv("MODE", "project")
				must(t, runController(t.Context(), run))
				run = reloaded(t, run)
				if run.TaskCommits[0] != prior || run.Phase != "done" || len(prompts(t, run, "worker-1")) != 1 {
					t.Fatal("repeated work")
				}
				must(t, run.cleanup(t.Context(), false, false))
			default:
				if len(run.Reports) == 0 || run.Reports[len(run.Reports)-1].Name != "integration" {
					t.Fatal("did not reach integration", run.Problem)
				}
				must(t, run.cleanup(t.Context(), true, true))
			}
			checkOriginals(t, project, run)
		})
	}
}

func TestProjectCorrections(t *testing.T) {
	for _, mode := range []string{"project-fix", "project-review"} {
		t.Run(mode, func(t *testing.T) {
			project := projectFixture(t, mode, false)
			run := projectRun(t, project, projectPlan(), "--local")
			must(t, runController(t.Context(), run))
			run = reloaded(t, run)
			if run.Round != 1 || repoGit(t, "two words", "show", run.resultBranch()+":fixed") != "repaired" {
				t.Fatal(run)
			}
			trace := read(t, os.Getenv("TRACE"))
			if strings.Count(trace, "fix\n") != 1 || strings.Count(trace, "review ") != 6 || !strings.HasSuffix(trace, "integration\n") {
				t.Fatal(trace)
			}
			if len(prompts(t, run, "worker-2")) != 2 || len(prompts(t, run, "worker-1")) != 1 {
				t.Fatal("wrong worker")
			}
			checkOriginals(t, project, run)
		})
	}
}

func TestProjectReferenceAndUI(t *testing.T) {
	project := projectFixture(t, "project-read", false)
	screen(t)
	plan := projectPlan()
	plan.Tasks = plan.Tasks[:2]
	plan.ReadOnly = []string{"zeta"}
	plan.Design = "Shared frames"
	plan.Tasks[1].NeedsDesign = true
	plan.Journeys = []Journey{{Repo: "two words", Web: "open home"}}
	run := projectRun(t, project, plan, "--local", "--figma", "--ui", "web", "--test", `test -s ../zeta/README && test -s ../one/a && test -s '../two words/b'`)
	must(t, runController(t.Context(), run))
	run = reloaded(t, run)
	if run.target("zeta").Published || repoGit(t, "zeta", "branch", "--list", "kitchen*") != "" {
		t.Fatal("read-only branch")
	}
	if len(run.Reports) != 7 {
		t.Fatal(run.Reports)
	}
	for _, report := range run.Reports {
		if report.Repo == "zeta" || strings.HasPrefix(report.Name, "ui-") && report.Repo != "two words" {
			t.Fatal(report)
		}
	}
	trace := read(t, os.Getenv("TRACE"))
	if strings.Count(trace, "ui two words") != 1 || !strings.Contains(trace, "compared") {
		t.Fatal(trace)
	}
	checkOriginals(t, project, run)
}

func TestProjectAskAndShare(t *testing.T) {
	project := projectFixture(t, "project-ask", false)
	t.Setenv("KITCHEN_WATCH_KEY", strings.Repeat("b", 32))
	plan := projectPlan()
	plan.Tasks[1].After = nil
	plan.Tasks[2].After = []int{1}
	run := projectRun(t, project, plan, "--local", "--jobs", "2")
	ctx, done := runInBackground(t, run)
	requireWake(t, ctx, "still active")
	until(t, ctx, func() bool { return reloaded(t, run).TaskCommits[1] != "" })
	if len(prompts(t, run, "worker-3")) != 0 {
		t.Fatal("unresolved dependency")
	}
	decisions := currentDecisions(t, run)
	if len(decisions) != 1 || decisions[0].From != "worker-1" {
		t.Fatal(decisions)
	}
	must(t, answerQuestion(ctx, run.ID, decisions[0].ID, "worker-2", strings.NewReader("Use stable IDs")))
	must(t, <-done)
	decisions = currentDecisions(t, run)
	if len(decisions[0].unacknowledged()) != 0 || !strings.Contains(read(t, os.Getenv("TRACE")), "recheck two words") {
		t.Fatal(decisions)
	}
	for _, role := range []string{"worker-1", "worker-2", "worker-3", "r0-integration"} {
		if !strings.Contains(strings.Join(prompts(t, run, role), "\n"), "Use stable IDs") {
			t.Fatal("missing decision", role)
		}
	}
	checkOriginals(t, project, run)
}
func TestProjectPartialPublication(t *testing.T) {
	project := projectFixture(t, "project-partial", true)
	run := projectRun(t, project, projectPlan())
	if err := runController(t.Context(), run); err == nil {
		t.Fatal("missing PR failure")
	}
	run = reloaded(t, run)
	if !run.Releasing || run.Phase != "blocked" || !run.target("one").Published || run.target("two words").Published || run.target("zeta").Published {
		t.Fatal(run.Problem)
	}
	if !strings.Contains(run.target("one").PR, "example/one/pull/1") || repoGit(t, "zeta", "ls-remote", "origin", "refs/heads/"+run.resultBranch()) != "" {
		t.Fatal("wrong publication order")
	}
	if clarify(run.ID, strings.NewReader("change scope")) == nil {
		t.Fatal("mutated frozen revision")
	}
	t.Setenv("MODE", "project")
	must(t, runController(t.Context(), run))
	run = reloaded(t, run)
	trace := read(t, os.Getenv("TRACE"))
	if strings.Count(trace, "created ") != 3 || strings.Count(trace, "created one\n") != 1 || strings.Count(trace, "integration\n") != 1 {
		t.Fatal(trace)
	}
	for _, target := range run.targets() {
		if !target.Published || !strings.HasSuffix(target.PR, "/"+strings.ReplaceAll(target.Name, " ", "-")+"/pull/1") || !strings.HasPrefix(repoGit(t, target.Dir, "ls-remote", "origin", "refs/heads/"+run.resultBranch()), target.Candidate+"\t") {
			t.Fatal("wrong PR", target.Name, target.PR)
		}
		if repoGit(t, target.Dir, "rev-parse", "main") != target.Base {
			t.Fatal("moved main")
		}
	}
	checkOriginals(t, project, run)
}

func TestProjectPreflight(t *testing.T) {
	project := projectFixture(t, "project", true)
	run := projectRun(t, project, projectPlan())
	repoGit(t, "zeta", "push", "origin", "HEAD:refs/heads/"+run.resultBranch())
	if err := runController(t.Context(), run); err == nil || !strings.Contains(err.Error(), "remote result branch changed") {
		t.Fatal(err)
	}
	for _, name := range []string{"one", "two words"} {
		if repoGit(t, name, "branch", "--list", run.resultBranch()) != "" || repoGit(t, name, "ls-remote", "origin", "refs/heads/"+run.resultBranch()) != "" {
			t.Fatal("published before checking every destination")
		}
	}
	if !strings.HasPrefix(repoGit(t, "zeta", "ls-remote", "origin", "refs/heads/"+run.resultBranch()), run.target("zeta").Base+"\t") {
		t.Fatal("overwrote a preexisting remote branch")
	}
	must(t, run.cleanup(t.Context(), true, false))
	checkOriginals(t, project, run)
}

func TestProjectRefresh(t *testing.T) {
	project := projectFixture(t, "project", true)
	run := projectRun(t, project, projectPlan())
	for _, name := range project.memberNames() {
		repoGit(t, name, "commit", "--allow-empty", "-m", "upstream "+name)
		repoGit(t, name, "push", "origin", "main")
	}
	must(t, runController(t.Context(), run))
	run = reloaded(t, run)
	trace := read(t, os.Getenv("TRACE"))
	if run.BaseUpdates != 1 || strings.Count(trace, "review ") != 6 || strings.Count(trace, "integration\n") != 2 {
		t.Fatal(trace)
	}
	for _, target := range run.targets() {
		if target.Base != repoGit(t, target.Dir, "rev-parse", "HEAD") {
			t.Fatal("base mismatch")
		}
		repoGit(t, target.Dir, "merge-base", "--is-ancestor", target.Base, target.Candidate)
	}
	checkOriginals(t, project, run)
}
func TestProjectSubset(t *testing.T) {
	project := projectFixture(t, "project-only", false)
	plan := projectPlan()
	plan.Tasks = plan.Tasks[:1]
	run := projectRun(t, project, plan, "--local")
	must(t, runController(t.Context(), run))
	run = reloaded(t, run)
	if len(run.Repositories) != 1 || len(run.Reports) != 2 || !run.target("one").Published {
		t.Fatal(run)
	}
	for _, name := range []string{"two words", "zeta"} {
		if repoGit(t, name, "branch", "--list", "kitchen*") != "" {
			t.Fatal("unexpected publication", name)
		}
	}
	checkOriginals(t, project, run)
}

func TestProjectVisualRepair(t *testing.T) {
	project := projectFixture(t, "project-visual", false)
	screen(t)
	plan := projectPlan()
	plan.Design = "spec"
	plan.Tasks[1].NeedsDesign = true
	plan.Journeys = []Journey{{Repo: "two words", Web: "check layout"}}
	run := projectRun(t, project, plan, "--local")
	must(t, runController(t.Context(), run))
	run = reloaded(t, run)
	if run.Round != 1 || repoGit(t, "two words", "show", run.resultBranch()+":fixed") != "repaired" || strings.Count(read(t, os.Getenv("TRACE")), "compared") != 2 {
		t.Fatal(run.Reports)
	}
	checkOriginals(t, project, run)
}

func TestProjectDelayedHandoff(t *testing.T) {
	project := projectFixture(t, "project-delayed", false)
	run := projectRun(t, project, projectPlan(), "--local")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runController(ctx, run) }()
	var worker Panel
	until(t, ctx, func() bool {
		for _, panel := range openPanels(run) {
			if panel.Role == "worker-2" && panel.PendingResult != "" && panel.State == "working" {
				if _, err := os.Stat(panel.PendingResult); err == nil {
					worker = panel
					return true
				}
			}
		}
		return false
	})
	cancel()
	if err := <-done; err == nil {
		t.Fatal("worker not interrupted")
	}
	must(t, os.Remove(os.Getenv("TRACE")+".panes/"+worker.AgentName+".busy"))
	peer := filepath.Join(filepath.Dir(worker.Dir), "one", "a")
	original := read(t, peer)
	must(t, os.WriteFile(peer, []byte("tampered"), 0600))
	if err := runController(t.Context(), run); err == nil || !strings.Contains(err.Error(), "reference") {
		t.Fatal("accepted modified reference", err)
	}
	must(t, os.WriteFile(peer, []byte(original), 0600))
	must(t, runController(t.Context(), run))
	run = reloaded(t, run)
	if run.Phase != "done" || len(prompts(t, run, "worker-2")) != 1 {
		t.Fatal("late result not recovered")
	}
	checkOriginals(t, project, run)
}

func TestProjectInputFrontier(t *testing.T) {
	plan := Plan{}
	run := Run{Plan: &plan}
	for i := 0; i < 32; i++ {
		task := Task{Repo: "one"}
		if i > 0 {
			task.After = []int{i}
		}
		if i%2 == 1 {
			task.Repo = "two"
		}
		plan.Tasks = append(plan.Tasks, task)
		run.TaskCommits = append(run.TaskCommits, workerRole(i))
	}
	if heads := run.taskInputs(-1); !slices.Equal(heads["one"], []string{"worker-31"}) || !slices.Equal(heads["two"], []string{"worker-32"}) {
		t.Fatal(heads)
	}
	plan.Tasks[31].After = []int{2}
	if heads := run.taskInputs(-1); !slices.Equal(heads["two"], []string{"worker-30", "worker-32"}) {
		t.Fatal(heads)
	}
	if heads := run.taskInputs(31); !slices.Equal(heads["one"], []string{"worker-1"}) || !slices.Equal(heads["two"], []string{"worker-2"}) {
		t.Fatal(heads)
	}
}
func TestProjectSharedConflict(t *testing.T) {
	project := projectFixture(t, "project-conflict", false)
	plan := projectPlan()
	plan.Tasks = append(plan.Tasks[:1],
		Task{Repo: "one", Agent: "codex", Task: "parallel variant", Proof: reviewProof("parallel variant")},
		Task{Repo: "two words", Agent: "claude", Task: "first consumer", Proof: reviewProof("first consumer"), After: []int{1, 2}},
		Task{Repo: "zeta", Agent: "codex", Task: "second consumer", Proof: reviewProof("second consumer"), After: []int{2, 1}},
	)
	run := projectRun(t, project, plan, "--local", "--jobs", "4")
	must(t, runController(t.Context(), run))
	run = reloaded(t, run)
	trace := read(t, os.Getenv("TRACE"))
	if strings.Count(trace, "conflict\n") != 1 || repoGit(t, "one", "show", run.resultBranch()+":a") != "merged" {
		t.Fatal(trace)
	}
	checkOriginals(t, project, run)
}
