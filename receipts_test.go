package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func checkReceipts(t *testing.T, j *Job, roles ...string) {
	t.Helper()
	ds := currentDecisions(t, j)
	if len(ds) != 1 || !slices.Equal(ds[0].Shared, roles) || len(ds[0].Acknowledged) != len(roles) || len(ds[0].waiting()) != 0 {
		t.Fatalf("wrong recipients or missing receipts: %+v", ds)
	}
	for _, role := range roles {
		if ds[0].Resolved == nil || ds[0].Acknowledged[role].Before(*ds[0].Resolved) {
			t.Fatal("receipt before answer", role)
		}
	}
}

func TestLateDecisions(t *testing.T) {
	for _, mode := range []string{"late", "late-change", "late-missing", "late-switch"} {
		t.Run(mode, func(t *testing.T) {
			j := designJob(t, mode)
			t.Setenv("KITCHEN_WATCH_KEY", strings.Repeat("a", 32))
			ctx, done := asyncRun(t, j)
			requireWake(t, ctx, "still active")
			q := currentDecisions(t, j)[0]
			if q.From != "worker-2" {
				t.Fatal(q)
			}
			must(t, answerQuestion(ctx, j.ID, q.ID, "worker-1,designer", strings.NewReader("Keep stable names")))
			e := <-done
			trace := read(t, os.Getenv("TRACE"))
			if mode == "late-missing" || mode == "late-switch" {
				if e == nil || strings.Contains(trace, "review ") || g(t, "branch", "--list", j.branch()) != "" {
					t.Fatal("published or verified without confirmations", e, trace)
				}
				if mode == "late-missing" && (!strings.Contains(e.Error(), "acknowledgment") || len(prompts(t, j, "worker-2")) != 3) {
					t.Fatal("expected exactly one correction", e)
				}
				if mode == "late-switch" {
					current, err := j.readDesign()
					must(t, err)
					if current.fileKey() != "fixture" || !strings.Contains(e.Error(), "changed Figma file") {
						t.Fatal("original file lost", e)
					}
				}
				if len(currentDecisions(t, j)[0].waiting()) == 0 {
					t.Fatal("missing receipt incorrectly persisted")
				}
				return
			}
			must(t, e)
			checkReceipts(t, j, "designer", "worker-1", "worker-2")
			designAt, recheckAt, reviewAt := strings.Index(trace, "design-rechecked"), strings.Index(trace, "recheck k-worker-1"), strings.Index(trace, "review ")
			if designAt < 0 || recheckAt <= designAt || reviewAt <= recheckAt || strings.Count(trace, "recheck k-") != 1 || !strings.Contains(trace, "compared") {
				t.Fatal(trace)
			}
			want := "a"
			if mode == "late-change" {
				want = "decision applied"
			}
			if got := g(t, "show", j.branch()+":a"); got != want {
				t.Fatal(got)
			}
			latest, err := load(j.ID)
			must(t, err)
			must(t, latest.syncDecisions(ctx))
			if read(t, os.Getenv("TRACE")) != trace {
				t.Fatal("duplicate recheck")
			}
		})
	}
}

func TestAcknowledgmentScope(t *testing.T) {
	if !sameIDs([]string{"a", "b"}, []string{"b", "a"}) || sameIDs([]string{"a", "b"}, []string{"b", "b"}) || sameIDs([]string{"a"}, []string{"b"}) {
		t.Fatal("invalid acknowledgment matching")
	}
	fixture(t, "")
	j, e := testJob(t, "--local")
	must(t, e)
	must(t, save(j.path("decisions.json"), []decision{
		{ID: "one", Answer: "resolved", Shared: []string{"worker-1"}},
		{ID: "later", Answer: "after last handoff", Shared: []string{"worker-1"}},
	}))
	if j.acknowledge(t.Context(), "worker-2", []string{"one"}) == nil || j.acknowledge(t.Context(), "worker-1", []string{"one", "bad"}) == nil {
		t.Fatal("accepted invalid IDs or scope")
	}
	if len(currentDecisions(t, j)[0].Acknowledged) != 0 {
		t.Fatal("partial write")
	}
	must(t, j.acknowledge(t.Context(), "worker-1", []string{"one"}))
	ds := currentDecisions(t, j)
	if len(ds[0].waiting()) != 0 || len(ds[1].waiting()) != 1 {
		t.Fatal("lost late delivery")
	}
}

func TestDisposableOutputs(t *testing.T) {
	for _, mode := range []string{"outputs-pass", "outputs-fail"} {
		t.Run(mode, func(t *testing.T) {
			fixture(t, mode)
			j, e := testJob(t, "--local")
			must(t, e)
			j.Candidate = j.Base
			r := j.target("").verify(t.Context(), check{"tests", "codex", "Test this revision."})
			if r.Status != strings.ToUpper(strings.TrimPrefix(mode, "outputs-")) {
				t.Fatal(r)
			}
			if strings.TrimSpace(read(t, filepath.Join(r.Evidence, "results.log"))) != "diagnostic" {
				t.Fatal("lost diagnostic")
			}
			scratch, err := filepath.Glob(j.path("test-build-*"))
			must(t, err)
			items, err := os.ReadDir(r.Evidence)
			must(t, err)
			if len(scratch) != 0 || len(items) != 1 {
				t.Fatal("retained build outputs", scratch, items)
			}
		})
	}
}

func TestTestEvidenceSymlinks(t *testing.T) {
	root := t.TempDir()
	scratch := func() string { dir, e := os.MkdirTemp(root, "test-build-"); must(t, e); return dir }
	outside, ev := scratch(), scratch()
	info, e := os.Lstat(ev)
	must(t, e)
	must(t, os.Mkdir(filepath.Join(outside, "web"), 0700))
	must(t, os.Symlink(outside, filepath.Join(ev, "ios")))
	must(t, cleanTestOutputs(scratch(), ev, info))
	must(t, os.Rename(ev, ev+".old"))
	must(t, os.Symlink(outside, ev))
	if cleanTestOutputs(scratch(), ev, info) == nil {
		t.Fatal("replaced evidence accepted")
	}
	_, e = os.Stat(filepath.Join(outside, "web"))
	must(t, e)
}
