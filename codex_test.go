package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCodexRetention(t *testing.T) {
	fixture(t, "blocked")
	j, err := start(t, "--local")
	if err == nil || j.Phase != "blocked" {
		t.Fatal(err, j)
	}
	file := os.Getenv("TRACE") + ".deletes"
	deleted := read(t, file)
	if strings.Count(deleted, "\n") != 2 || !strings.Contains(deleted, "r0-review-codex") || !strings.Contains(deleted, "r0-tests") {
		t.Fatal(deleted)
	}
	if len(panels(j)) != 2 {
		t.Fatal("missing reusable workers")
	}
	t.Setenv("MODE", "")
	must(t, launch(t.Context(), j, false))
	var count int
	for _, p := range panelRecords(j, true) {
		if p.Provider != "codex" {
			if p.CodexID != "" || strings.Contains(read(t, file), p.Name) {
				t.Fatal("non-Codex panel deleted")
			}
			continue
		}
		count++
		if p.DeletePending || !codexUUID.MatchString(p.CodexID) || strings.Count(read(t, file), p.Name+" "+p.CodexID+"\n") != 1 {
			t.Fatal(p)
		}
	}
	if count < 3 || strings.Count(read(t, file), "\n") != count {
		t.Fatal(read(t, file))
	}
	must(t, j.clean(t.Context()))
	if strings.Count(read(t, file), "\n") != count {
		t.Fatal("duplicate delete")
	}
}

func TestCodexCleanup(t *testing.T) {
	for _, tc := range []struct {
		mode             string
		deleted, pending bool
	}{
		{"no-session", true, false}, {"continued", false, false}, {"foreign", false, false},
		{"ambiguous", false, true}, {"in-progress", false, true}, {"lookup-error", false, true},
		{"delete-error", false, true}, {"close-error", false, false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			fixture(t, tc.mode)
			j, e := testJob(t, "--local")
			must(t, e)
			dir, e := j.target("").tree(t.Context(), "worker-2", j.Base)
			must(t, e)
			for i := 0; i < 2; i++ {
				var r Report
				must(t, j.agent(t.Context(), dir, "worker-2", "codex", "high", "Implement only task 2: write b", reportSchema, &r))
			}
			ps := panels(j)
			if len(ps) != 1 || len(ps[0].Assignments) != 2 {
				t.Fatal(ps)
			}
			p := ps[0]
			receipt := os.Getenv("TRACE") + ".panes/" + p.Name + ".deleted"
			_, e = os.Stat(receipt)
			if !os.IsNotExist(e) {
				t.Fatal("deleted before closure")
			}
			if !j.retire(t.Context(), p) {
				if tc.mode != "close-error" || len(panels(j)) != 1 {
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
			if tc.deleted && !codexUUID.MatchString(closed[0].CodexID) {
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

func TestCleanRetainsFailedDeletion(t *testing.T) {
	fixture(t, "worker-error")
	j, e := start(t, "--local")
	if e == nil {
		t.Fatal("expected worker error")
	}
	t.Setenv("MODE", "delete-error")
	if e = j.cleanup(t.Context(), true, true); e == nil || !strings.Contains(e.Error(), "Codex cleanup pending") {
		t.Fatal(e)
	}
	after, e := load(j.ID)
	must(t, e)
	if after.Phase != "cleaned" || len(panels(after)) != 0 {
		t.Fatal(after)
	}
	t.Setenv("MODE", "")
	must(t, after.cleanup(t.Context(), false, true))
	if _, e = os.Stat(j.dir); !os.IsNotExist(e) {
		t.Fatal("purge failed after retry", e)
	}
}

func TestCodexOwnership(t *testing.T) {
	dir := t.TempDir()
	p := panel{Dir: dir, CodexID: "01111111-1111-7111-8111-111111111111"}
	prompts := map[string]bool{"assignment": true}
	thread := codexThread{ID: p.CodexID, Cwd: dir, Source: "cli", Originator: "codex-tui", Preview: "assignment"}
	if !thread.matches(p, prompts) {
		t.Fatal("missing match")
	}
	for _, mutate := range []func(*codexThread){
		func(x *codexThread) { x.ID = "01234567-0000-7000-8000-123456789abc" },
		func(x *codexThread) { x.Preview = "personal" },
		func(x *codexThread) { x.Cwd = filepath.Dir(dir) },
		func(x *codexThread) { x.ForkedFromID = "fork" },
		func(x *codexThread) { x.AttachedToThreadID = "attached" },
		func(x *codexThread) { x.ParentThreadID = "child" },
		func(x *codexThread) { x.ProjectID = "project" },
		func(x *codexThread) { x.Section = "section" },
		func(x *codexThread) { x.Source = "appServer" },
		func(x *codexThread) { x.Originator = "desktop" },
		func(x *codexThread) { x.Ephemeral = true },
		func(x *codexThread) { x.IsPinned = true },
	} {
		changed := thread
		mutate(&changed)
		if changed.matches(p, prompts) {
			t.Errorf("accepted %#v", changed)
		}
	}
	p.CodexID = ""
	thread.ID = "session-name"
	if thread.matches(p, prompts) {
		t.Fatal("unsafe fallback without UUID")
	}
}
