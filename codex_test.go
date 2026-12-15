package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCodexRetention(t *testing.T) {
	fixture(t, "blocked")
	run, err := startRun(t, "--local")
	if err == nil || run.Phase != "blocked" {
		t.Fatal(err, run)
	}
	file := os.Getenv("TRACE") + ".deletes"
	deleted := read(t, file)
	if strings.Count(deleted, "\n") != 2 || !strings.Contains(deleted, "r0-review-codex") || !strings.Contains(deleted, "r0-tests") {
		t.Fatal(deleted)
	}
	if len(openPanels(run)) != 2 {
		t.Fatal("missing reusable workers")
	}
	t.Setenv("MODE", "")
	must(t, runController(t.Context(), run))
	var count int
	for _, panel := range panelRecords(run, true) {
		if panel.Provider != "codex" {
			if panel.CodexThreadID != "" || strings.Contains(read(t, file), panel.AgentName) {
				t.Fatal("non-Codex panel deleted")
			}
			continue
		}
		count++
		if panel.DeletePending || !codexThreadIDPattern.MatchString(panel.CodexThreadID) || strings.Count(read(t, file), panel.AgentName+" "+panel.CodexThreadID+"\n") != 1 {
			t.Fatal(panel)
		}
	}
	if count < 3 || strings.Count(read(t, file), "\n") != count {
		t.Fatal(read(t, file))
	}
	must(t, run.cleanup(t.Context(), false, false))
	if strings.Count(read(t, file), "\n") != count {
		t.Fatal("duplicate delete")
	}
}

func TestCodexCleanup(t *testing.T) {
	for _, scenario := range []struct {
		mode             string
		deleted, pending bool
	}{
		{"no-session", true, false},
		{"ambiguous", false, true}, {"in-progress", false, true}, {"lookup-error", false, true},
		{"delete-error", false, true}, {"close-error", false, false},
	} {
		t.Run(scenario.mode, func(t *testing.T) {
			fixture(t, scenario.mode)
			run, err := dispatchTestRun(t, "--local")
			must(t, err)
			dir, err := run.target("").newTree(t.Context(), "worker-2", run.Base)
			must(t, err)
			for i := 0; i < 2; i++ {
				var report Report
				_, err = run.runAgent(t.Context(), Assignment{Dir: dir, Role: "worker-2", Provider: codex, Effort: "high", Prompt: "Implement only task 2: write b", Schema: reportSchema}, &report)
				must(t, err)
			}
			panels := openPanels(run)
			if len(panels) != 1 {
				t.Fatal(panels)
			}
			panel := panels[0]
			receipt := os.Getenv("TRACE") + ".panes/" + panel.AgentName + ".deleted"
			_, err = os.Stat(receipt)
			if !os.IsNotExist(err) {
				t.Fatal("deleted before closure")
			}
			if !run.retirePanel(t.Context(), panel) {
				if scenario.mode != "close-error" || len(openPanels(run)) != 1 {
					t.Fatal("unexpected retained panel")
				}
				if _, err = os.Stat(os.Getenv("TRACE") + ".deletes"); !os.IsNotExist(err) {
					t.Fatal("delete attempted on live pane")
				}
				return
			}
			closed := panelRecords(run, true)
			if len(closed) != 1 || closed[0].DeletePending != scenario.pending {
				t.Fatal(closed)
			}
			if _, err = os.Stat(receipt); (err == nil) != scenario.deleted {
				t.Fatal("wrong cleanup outcome", err)
			}
			if scenario.deleted && !codexThreadIDPattern.MatchString(closed[0].CodexThreadID) {
				t.Fatal("missing fallback UUID")
			}
			if scenario.pending {
				t.Setenv("MODE", "")
				must(t, run.cleanup(t.Context(), true, false))
				_, err = os.Stat(receipt)
				must(t, err)
				if panelRecords(run, true)[0].DeletePending {
					t.Fatal("retry lost")
				}
			}
		})
	}
}

func TestPurgeOutranksFailedDeletion(t *testing.T) {
	fixture(t, "worker-error")
	run, err := startRun(t, "--local")
	if err == nil {
		t.Fatal("expected worker error")
	}
	t.Setenv("MODE", "delete-error")
	if err = run.cleanup(t.Context(), true, false); err == nil || !strings.Contains(err.Error(), "Codex cleanup pending") {
		t.Fatal(err)
	}
	after, err := loadRun(run.ID)
	must(t, err)
	if after.Phase != "cleaned" || len(openPanels(after)) != 0 {
		t.Fatal(after)
	}
	must(t, after.cleanup(t.Context(), false, true))
	if _, err = os.Stat(run.dir); !os.IsNotExist(err) {
		t.Fatal("failed Codex deletion blocked the purge", err)
	}
}

func TestCodexThreadSelection(t *testing.T) {
	dir := t.TempDir()
	panel := Panel{Dir: dir, CodexThreadID: "01111111-1111-7111-8111-111111111111"}
	thread := CodexThread{ID: panel.CodexThreadID, Cwd: dir}
	if !thread.startedIn(panel, []string{dir}) {
		t.Fatal("missing match")
	}
	for _, mutate := range []func(*CodexThread){
		func(thread *CodexThread) { thread.ID = "01234567-0000-7000-8000-123456789abc" },
		func(thread *CodexThread) { thread.Cwd = filepath.Dir(dir) },
		func(thread *CodexThread) { thread.ForkedFromID = "fork" },
		func(thread *CodexThread) { thread.AttachedToThreadID = "attached" },
		func(thread *CodexThread) { thread.ParentThreadID = "child" },
	} {
		changed := thread
		mutate(&changed)
		if changed.startedIn(panel, []string{dir}) {
			t.Errorf("accepted %#v", changed)
		}
	}
	panel.CodexThreadID = ""
	thread.ID = "session-name"
	if thread.startedIn(panel, []string{dir}) {
		t.Fatal("unsafe fallback without UUID")
	}
}
