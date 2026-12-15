package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func checkReceipts(t *testing.T, run *Run, roles ...string) {
	t.Helper()
	decisions := currentDecisions(t, run)
	if len(decisions) != 1 || !slices.Equal(decisions[0].Recipients, roles) || len(decisions[0].Acknowledged) != len(roles) || len(decisions[0].unacknowledged()) != 0 {
		t.Fatalf("wrong recipients or missing receipts: %+v", decisions)
	}
	for _, role := range roles {
		if decisions[0].Resolved == nil || decisions[0].Acknowledged[role].Before(*decisions[0].Resolved) {
			t.Fatal("receipt before answer", role)
		}
	}
}

func TestLateDecisions(t *testing.T) {
	for _, mode := range []string{"late", "late-change", "late-switch"} {
		t.Run(mode, func(t *testing.T) {
			run := designRun(t, mode)
			t.Setenv("KITCHEN_WATCH_KEY", strings.Repeat("a", 32))
			ctx, done := runInBackground(t, run)
			requireWake(t, ctx, "still active")
			question := currentDecisions(t, run)[0]
			if question.From != "worker-2" {
				t.Fatal(question)
			}
			must(t, answerQuestion(ctx, run.ID, question.ID, "worker-1,designer", strings.NewReader("Keep stable names")))
			outcome := <-done
			trace := read(t, os.Getenv("TRACE"))
			if mode == "late-switch" {
				if outcome == nil || strings.Contains(trace, "review ") || gitOutput(t, "branch", "--list", run.resultBranch()) != "" {
					t.Fatal("published or verified without confirmations", outcome, trace)
				}
				current, err := run.readDesign()
				must(t, err)
				if current.fileKey() != "fixture" || !strings.Contains(outcome.Error(), "changed Figma file") {
					t.Fatal("original file lost", outcome)
				}
				if len(currentDecisions(t, run)[0].unacknowledged()) == 0 {
					t.Fatal("missing receipt incorrectly persisted")
				}
				return
			}
			must(t, outcome)
			checkReceipts(t, run, "designer", "worker-1", "worker-2")
			designAt, recheckAt, reviewAt := strings.Index(trace, "design-rechecked"), strings.Index(trace, "recheck k-worker-1"), strings.Index(trace, "review ")
			if designAt < 0 || recheckAt <= designAt || reviewAt <= recheckAt || strings.Count(trace, "recheck k-") != 1 || !strings.Contains(trace, "compared") {
				t.Fatal(trace)
			}
			want := "a"
			if mode == "late-change" {
				want = "decision applied"
			}
			if got := gitOutput(t, "show", run.resultBranch()+":a"); got != want {
				t.Fatal(got)
			}
			latest, err := loadRun(run.ID)
			must(t, err)
			must(t, latest.confirmSharedDecisions(ctx))
			if read(t, os.Getenv("TRACE")) != trace {
				t.Fatal("duplicate recheck")
			}
		})
	}
}

func TestAcknowledgmentScope(t *testing.T) {
	fixture(t, "")
	run, err := dispatchTestRun(t, "--local")
	must(t, err)
	must(t, saveJSON(run.path("decisions.json"), []Decision{
		{ID: "one", Answer: "resolved", Recipients: []string{"worker-1"}},
		{ID: "later", Answer: "after last handoff", Recipients: []string{"worker-1"}},
	}))
	must(t, run.acknowledge(t.Context(), "worker-1", []string{"one"}))
	decisions := currentDecisions(t, run)
	if len(decisions[0].unacknowledged()) != 0 || len(decisions[1].unacknowledged()) != 1 {
		t.Fatal("lost late delivery")
	}
}

func TestDisposableOutputs(t *testing.T) {
	for _, mode := range []string{"outputs-pass", "outputs-fail"} {
		t.Run(mode, func(t *testing.T) {
			fixture(t, mode)
			run, err := dispatchTestRun(t, "--local")
			must(t, err)
			run.Candidate = run.Base
			report := run.target("").runCheck(t.Context(), Check{"tests", "codex", "Test this revision."})
			if report.Status != Verdict(strings.ToUpper(strings.TrimPrefix(mode, "outputs-"))) {
				t.Fatal(report)
			}
			if strings.TrimSpace(read(t, filepath.Join(report.Evidence, "results.log"))) != "diagnostic" {
				t.Fatal("lost diagnostic")
			}
			scratch, err := filepath.Glob(run.path("test-build-*"))
			must(t, err)
			items, err := os.ReadDir(report.Evidence)
			must(t, err)
			if len(scratch) != 0 || len(items) != 1 {
				t.Fatal("retained build outputs", scratch, items)
			}
		})
	}
}

func TestTestEvidenceSymlinks(t *testing.T) {
	root := t.TempDir()
	scratch := func() string { dir, err := os.MkdirTemp(root, "test-build-"); must(t, err); return dir }
	outside, evidence := scratch(), scratch()
	info, err := os.Lstat(evidence)
	must(t, err)
	must(t, os.Mkdir(filepath.Join(outside, "web"), 0700))
	must(t, os.Symlink(outside, filepath.Join(evidence, "ios")))
	must(t, cleanTestOutputs(scratch(), evidence, info))
	must(t, os.Rename(evidence, evidence+".old"))
	must(t, os.Symlink(outside, evidence))
	if cleanTestOutputs(scratch(), evidence, info) == nil {
		t.Fatal("replaced evidence accepted")
	}
	_, err = os.Stat(filepath.Join(outside, "web"))
	must(t, err)
}
