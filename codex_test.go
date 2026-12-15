package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCodexRetention(t *testing.T) {
	fixture(t, "blocked")
	j, err := startRun(t, "--local")
	if err == nil || j.Phase != "blocked" {
		t.Fatal(err, j)
	}
	file := os.Getenv("TRACE") + ".deletes"
	deleted := read(t, file)
	if strings.Count(deleted, "\n") != 2 || !strings.Contains(deleted, "r0-review-codex") || !strings.Contains(deleted, "r0-tests") {
		t.Fatal(deleted)
	}
	if len(openPanels(j)) != 2 {
		t.Fatal("missing reusable workers")
	}
	t.Setenv("MODE", "")
	must(t, runController(t.Context(), j))
	var count int
	for _, p := range panelRecords(j, true) {
		if p.Provider != "codex" {
			if p.CodexThreadID != "" || strings.Contains(read(t, file), p.AgentName) {
				t.Fatal("non-Codex panel deleted")
			}
			continue
		}
		count++
		if p.DeletePending || !codexThreadIDPattern.MatchString(p.CodexThreadID) || strings.Count(read(t, file), p.AgentName+" "+p.CodexThreadID+"\n") != 1 {
			t.Fatal(p)
		}
	}
	if count < 3 || strings.Count(read(t, file), "\n") != count {
		t.Fatal(read(t, file))
	}
	must(t, j.cleanup(t.Context(), false, false))
	if strings.Count(read(t, file), "\n") != count {
		t.Fatal("duplicate delete")
	}
}

func TestCodexCleanup(t *testing.T) {
	for _, tc := range []struct {
		mode             string
		deleted, pending bool
	}{
		{"no-session", true, false},
		{"ambiguous", false, true}, {"in-progress", false, true}, {"lookup-error", false, true},
		{"delete-error", false, true}, {"close-error", false, false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			fixture(t, tc.mode)
			j, e := dispatchTestRun(t, "--local")
			must(t, e)
			dir, e := j.target("").newTree(t.Context(), "worker-2", j.Base)
			must(t, e)
			for i := 0; i < 2; i++ {
				var r Report
				must(t, j.runAgent(t.Context(), dir, "worker-2", "codex", "high", "Implement only task 2: write b", reportSchema, &r))
			}
			ps := openPanels(j)
			if len(ps) != 1 {
				t.Fatal(ps)
			}
			p := ps[0]
			receipt := os.Getenv("TRACE") + ".panes/" + p.AgentName + ".deleted"
			_, e = os.Stat(receipt)
			if !os.IsNotExist(e) {
				t.Fatal("deleted before closure")
			}
			if !j.retirePanel(t.Context(), p) {
				if tc.mode != "close-error" || len(openPanels(j)) != 1 {
					t.Fatal("unexpected retained panel")
				}
				if _, e = os.Stat(os.Getenv("TRACE") + ".deletes"); !os.IsNotExist(e) {
					t.Fatal("delete attempted on live pane")
				}
				return
			}
			closed := panelRecords(j, true)
			if len(closed) != 1 || closed[0].DeletePending != tc.pending {
				t.Fatal(closed)
			}
			if _, e = os.Stat(receipt); (e == nil) != tc.deleted {
				t.Fatal("wrong cleanup outcome", e)
			}
			if tc.deleted && !codexThreadIDPattern.MatchString(closed[0].CodexThreadID) {
				t.Fatal("missing fallback UUID")
			}
			if tc.pending {
				t.Setenv("MODE", "")
				must(t, j.cleanup(t.Context(), true, false))
				_, e = os.Stat(receipt)
				must(t, e)
				if panelRecords(j, true)[0].DeletePending {
					t.Fatal("retry lost")
				}
			}
		})
	}
}

func TestPurgeOutranksFailedDeletion(t *testing.T) {
	fixture(t, "worker-error")
	j, e := startRun(t, "--local")
	if e == nil {
		t.Fatal("expected worker error")
	}
	t.Setenv("MODE", "delete-error")
	if e = j.cleanup(t.Context(), true, false); e == nil || !strings.Contains(e.Error(), "Codex cleanup pending") {
		t.Fatal(e)
	}
	after, e := loadRun(j.ID)
	must(t, e)
	if after.Phase != "cleaned" || len(openPanels(after)) != 0 {
		t.Fatal(after)
	}
	must(t, after.cleanup(t.Context(), false, true))
	if _, e = os.Stat(j.dir); !os.IsNotExist(e) {
		t.Fatal("failed Codex deletion blocked the purge", e)
	}
}

func TestCodexThreadSelection(t *testing.T) {
	dir := t.TempDir()
	p := Panel{Dir: dir, CodexThreadID: "01111111-1111-7111-8111-111111111111"}
	thread := CodexThread{ID: p.CodexThreadID, Cwd: dir}
	if !thread.startedIn(p, []string{dir}) {
		t.Fatal("missing match")
	}
	for _, mutate := range []func(*CodexThread){
		func(x *CodexThread) { x.ID = "01234567-0000-7000-8000-123456789abc" },
		func(x *CodexThread) { x.Cwd = filepath.Dir(dir) },
		func(x *CodexThread) { x.ForkedFromID = "fork" },
		func(x *CodexThread) { x.AttachedToThreadID = "attached" },
		func(x *CodexThread) { x.ParentThreadID = "child" },
	} {
		changed := thread
		mutate(&changed)
		if changed.startedIn(p, []string{dir}) {
			t.Errorf("accepted %#v", changed)
		}
	}
	p.CodexThreadID = ""
	thread.ID = "session-name"
	if thread.startedIn(p, []string{dir}) {
		t.Fatal("unsafe fallback without UUID")
	}
}
