package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func must(t *testing.T, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}
func gitOutput(t *testing.T, a ...string) string {
	t.Helper()
	s, e := git(t.Context(), ".", a...)
	must(t, e)
	return s
}
func read(t *testing.T, path string) string {
	t.Helper()
	b, e := os.ReadFile(path)
	must(t, e)
	return string(b)
}
func fixture(t *testing.T, mode string) {
	t.Helper()
	d := t.TempDir()
	for agent, file := range map[string]string{
		"claude": "agent.sh", "codex": "codex.py", "gh": "gh.sh",
		"herdr": "herdr.sh", "project-agent.sh": "project-agent.sh",
	} {
		must(t, os.WriteFile(filepath.Join(d, agent), []byte(read(t, "testdata/"+file)), 0700))
	}
	repo := filepath.Join(d, "repo with spaces")
	must(t, os.Mkdir(repo, 0700))
	t.Setenv("HOME", d)
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_BIN_PATH", filepath.Join(d, "herdr"))
	t.Setenv("KITCHEN_STATE_DIR", filepath.Join(d, ".codex", "worktrees", "kitchen-test"))
	t.Setenv("PATH", d+":"+os.Getenv("PATH"))
	t.Setenv("MODE", mode)
	t.Setenv("TRACE", filepath.Join(d, "trace"))
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "Fixture")
	t.Setenv("GIT_COMMITTER_NAME", "Fixture")
	t.Setenv("GIT_AUTHOR_EMAIL", "fixture@example.invalid")
	t.Setenv("GIT_COMMITTER_EMAIL", "fixture@example.invalid")
	t.Chdir(repo)
	gitOutput(t, "init", "-b", "main")
	must(t, os.WriteFile("README", []byte("base"), 0644))
	gitOutput(t, "add", ".")
	gitOutput(t, "commit", "-m", "base")
	must(t, os.WriteFile("README", []byte("uncommitted"), 0644))
}
func startRun(t *testing.T, opts ...string) (*Run, error) {
	t.Helper()
	j, e := dispatchTestRun(t, opts...)
	must(t, e)
	e = runController(t.Context(), j)
	latest, err := loadRun(j.ID)
	must(t, err)
	if read(t, "README") != "uncommitted" || gitOutput(t, "branch", "--show-current") != "main" {
		t.Fatal("changed user's checkout")
	}
	return latest, e
}
func TestMixedAndFix(t *testing.T) {
	fixture(t, "fix")
	j, e := startRun(t, "--local")
	must(t, e)
	if j.Round != 1 || j.Phase != "done" || gitOutput(t, "show", j.resultBranch()+":fixed") != "corrected" {
		t.Fatal(j)
	}
	trace := read(t, os.Getenv("TRACE"))
	for _, line := range []string{"worker1 claude", "worker2 codex", "review claude", "review codex", "fix"} {
		if !strings.Contains(trace, line) {
			t.Fatal(trace)
		}
	}
	if strings.Count(trace, "review ") != 4 {
		t.Fatal(trace)
	}
	must(t, j.cleanup(t.Context(), false, false))
	if n := strings.Count(gitOutput(t, "worktree", "list", "--porcelain"), "worktree "); n != 1 {
		t.Fatal(n)
	}
}
func TestStops(t *testing.T) {
	for _, mode := range []string{"blocked", "skip", "error", "dialog", "corrupt", "dirty", "ui", "broken"} {
		t.Run(mode, func(t *testing.T) {
			fixture(t, mode)
			j, e := startRun(t, "--local", "--fixes", "1")
			if e == nil || j.Phase != "blocked" || gitOutput(t, "branch", "--list", j.resultBranch()) != "" {
				t.Fatalf("unexpected result: %v %+v", e, j)
			}
			if mode == "broken" && j.Round != 1 {
				t.Fatal(j)
			}
			if mode != "broken" && j.Round != 0 {
				t.Fatal("environment failure caused edit")
			}
		})
	}
}
func TestResume(t *testing.T) {
	fixture(t, "worker-error")
	j, e := startRun(t, "--local", "--test", "test -s a && test -s b")
	if e == nil || j.TaskCommits[0] == "" || j.TaskCommits[1] != "" {
		t.Fatal(j)
	}
	f, e := j.lock()
	must(t, e)
	if runController(t.Context(), j) == nil {
		t.Fatal("missing exclusive lock")
	}
	f.Close()
	t.Setenv("MODE", "")
	must(t, runController(t.Context(), j))
	trace := read(t, os.Getenv("TRACE"))
	if strings.Count(trace, "worker1") != 1 || strings.Count(trace, "worker2") != 2 || strings.Count(trace, "plan") != 0 || strings.Contains(trace, "tests") {
		t.Fatal(trace)
	}
}
func TestRealCommandCannotFalsePass(t *testing.T) {
	fixture(t, "")
	j, e := startRun(t, "--local", "--test", "exit 1")
	if e == nil || j.Phase != "blocked" || !strings.Contains(j.Problem, "override") {
		t.Fatal(j)
	}
}
func TestConflict(t *testing.T) {
	fixture(t, "conflict")
	j, e := startRun(t, "--local")
	must(t, e)
	if gitOutput(t, "show", j.resultBranch()+":a") != "both" {
		t.Fatal(j)
	}
}
func remote(t *testing.T) {
	path := filepath.Join(os.Getenv("HOME"), "origin.git")
	gitOutput(t, "init", "--bare", "-b", "main", path)
	gitOutput(t, "remote", "add", "origin", path)
	gitOutput(t, "push", "origin", "main")
}
func TestPublication(t *testing.T) {
	fixture(t, "")
	remote(t)
	j, e := startRun(t, "--workers", "codex")
	must(t, e)
	if j.PR == "" || !strings.HasPrefix(gitOutput(t, "ls-remote", "origin", "refs/heads/"+j.resultBranch()), j.Candidate) || len(j.Reports) != 2 {
		t.Fatal(j)
	}
	r := j.target("")
	dest, e := r.pushRepository(t.Context())
	must(t, e)
	must(t, r.publish(t.Context(), dest))
	if strings.Count(read(t, os.Getenv("TRACE")), "created") != 1 {
		t.Fatal("duplicate PR")
	}
}
func TestBaseChanged(t *testing.T) {
	fixture(t, "")
	remote(t)
	j, e := dispatchTestRun(t)
	must(t, e)
	gitOutput(t, "commit", "--allow-empty", "-m", "advanced")
	gitOutput(t, "push", "origin", "main")
	e = runController(t.Context(), j)
	must(t, e)
	latest, err := loadRun(j.ID)
	must(t, err)
	if latest.BaseUpdates != 1 || latest.Base != gitOutput(t, "rev-parse", "HEAD") || strings.Count(read(t, os.Getenv("TRACE")), "review ") != 4 {
		t.Fatal(e)
	}
}
func TestCancel(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, e := runCommand(ctx, ".", "sh", "-c", "sleep 30 & wait")
	if !errors.Is(e, context.DeadlineExceeded) || time.Since(start) > 4*time.Second {
		t.Fatal(e)
	}
}
func TestHerdrInteractive(t *testing.T) {
	fixture(t, "")
	j, e := startRun(t, "--local")
	must(t, e)
	if err := focusAgent(t.Context(), j.ID, "worker-2"); err == nil {
		t.Fatal("retired worker still focusable")
	}
	trace := read(t, os.Getenv("TRACE")+".herdr")
	for _, s := range []string{"workspace create", "tab create", "pane split", "--kind codex", "--kind claude", "pane close", "--dangerously-bypass-approvals-and-sandbox", "--dangerously-skip-permissions"} {
		if !strings.Contains(trace, s) {
			t.Fatalf("missing %s", s)
		}
	}
	if strings.Count(trace, "agent start ") != 5 || strings.Count(trace, "agent prompt ") != 5 || len(openPanels(j)) != 0 || strings.Count(trace, "pane close ") != 5 {
		t.Fatal(trace)
	}
	for _, p := range openPanels(j) {
		if p.State != "finished" {
			t.Fatal(p)
		}
	}
}
func TestRejectOutside(t *testing.T) {
	fixture(t, "")
	t.Setenv("HERDR_ENV", "")
	if _, _, e := chefOptions(t.Context(), []string{"--local", "goal"}); e == nil || !strings.Contains(e.Error(), "Herdr") {
		t.Fatal(e)
	}
	if _, e := os.Stat(os.Getenv("TRACE") + ".herdr"); !os.IsNotExist(e) {
		t.Fatal("called Herdr outside a pane")
	}
}
func TestIdentity(t *testing.T) {
	fixture(t, "replaced")
	_, e := startRun(t, "--local")
	if e == nil || !strings.Contains(e.Error(), "identity changed") || strings.Contains(read(t, os.Getenv("TRACE")+".herdr"), "agent prompt") {
		t.Fatal(e)
	}
}
func TestInterruptHerdr(t *testing.T) {
	fixture(t, "hang")
	j, e := dispatchTestRun(t, "--local")
	must(t, e)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if e = runController(ctx, j); e == nil {
		t.Fatal("cancel ignored")
	}
	if !strings.Contains(read(t, os.Getenv("TRACE")+".herdr"), "agent send-keys") {
		t.Fatal("missing interrupt")
	}
}

func createRun(ctx context.Context, c Config, req Request) (*Run, error) {
	p, e := discoverProject(ctx, ".")
	if e != nil {
		return nil, e
	}
	return p.createRun(ctx, c, req)
}
func dispatchTestRun(t *testing.T, opts ...string) (*Run, error) {
	t.Helper()
	c, _, e := chefOptions(t.Context(), opts)
	must(t, e)
	repo := gitOutput(t, "rev-parse", "--show-toplevel")
	t.Setenv("KITCHEN_SESSION", toJSON(ChefSession{Root: repo, Config: c}))
	plan := Plan{Title: "Two tasks", Acceptance: "verify both files", Tasks: []Task{{Agent: "claude", Task: "write a"}, {Agent: "codex", Task: "write b"}}}
	if os.Getenv("MODE") == "ui" {
		plan.Web = "open home"
	}
	return dispatch(t.Context(), strings.NewReader(toJSON(Request{"a goal with $(echo shell)", plan})))
}
func TestOrchestratorSession(t *testing.T) {
	fixture(t, "")
	j, e := dispatchTestRun(t, "--local")
	must(t, e)
	if !j.Config.Local || j.Plan == nil {
		t.Fatal("lost session policy")
	}
	must(t, runController(t.Context(), j))
	must(t, waitForResult(t.Context(), j.ID, time.Millisecond))
	data := read(t, os.Getenv("TRACE")+".herdr")
	if strings.Contains(data, "k-chef-") || strings.Contains(data, "agent focus") {
		t.Fatal("unexpected second Chef or focus change")
	}
	for _, body := range []string{"{}", `{"goal":"x","plan":{"tasks":[]}}`, `{"goal":"x","local":false}`} {
		if _, e = dispatch(t.Context(), strings.NewReader(body)); e == nil {
			t.Fatal(body)
		}
	}
}
func TestDialogRoutedToChef(t *testing.T) {
	fixture(t, "dialog")
	j, e := startRun(t, "--local")
	if e == nil || !strings.Contains(j.Problem, "Orchestrator") {
		t.Fatal(j.Problem)
	}
	data := read(t, os.Getenv("TRACE")+".herdr")
	if strings.Contains(data, "agent focus") || strings.Contains(data, "agent send-keys") || strings.Contains(data, "agent prompt") {
		t.Fatal(data)
	}
}
func TestClarification(t *testing.T) {
	fixture(t, "worker-error")
	j, e := startRun(t, "--local")
	if e == nil {
		t.Fatal("expected blocked worker")
	}
	must(t, clarify(j.ID, strings.NewReader("Use the offline fixture.")))
	next, e := loadRun(j.ID)
	must(t, e)
	if !strings.Contains(next.brief(), "Use the offline fixture.") {
		t.Fatal("missing decision")
	}
	t.Setenv("MODE", "")
	must(t, runController(t.Context(), next))
	trace := read(t, os.Getenv("TRACE"))
	if strings.Count(trace, "worker1") != 1 || strings.Count(trace, "worker2") != 2 {
		t.Fatal(trace)
	}
	if clarify(j.ID, strings.NewReader("another answer")) == nil {
		t.Fatal("accepted late clarification")
	}
}

func TestKitchenDefaults(t *testing.T) {
	fixture(t, "")
	t.Setenv("KITCHEN_STATE_DIR", "")
	t.Setenv("KITCHEN_CHEF", "")
	if got := stateDir(); got != filepath.Join(os.Getenv("HOME"), ".kitchen") {
		t.Fatal(got)
	}
	c, _, e := chefOptions(t.Context(), nil)
	must(t, e)
	if c.ChefModel != "claude-mythos-5-2" || c.ClaudeModel != "claude-opus-5-5" || c.CodexModel != "gpt-6.3-astra" {
		t.Fatalf("unexpected model defaults: %+v", c)
	}
}
