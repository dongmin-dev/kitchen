package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func proofRun(t *testing.T, proof string, options ...string) *Run {
	t.Helper()
	config, _, err := chefOptions(t.Context(), append([]string{"--local"}, options...))
	must(t, err)
	t.Setenv("KITCHEN_SESSION", toJSON(ChefSession{Root: gitOutput(t, "rev-parse", "--show-toplevel"), Config: config}))
	request := `{"goal":"exercise the product","plan":{"title":"Change","acceptance":"both files","tasks":[
		{"agent":"claude","task":"write a","proof":` + proof + `},
		{"agent":"codex","task":"write b","after":[1],"proof":{"mode":"verify","expect":"consumer reads both files","command":"test -s a && test -s b"}}
	],"web":"","ios":"","macos":""}}`
	run, err := dispatch(t.Context(), strings.NewReader(request))
	must(t, err)
	return run
}

func TestProofStopsBeforeWorker(t *testing.T) {
	for _, command := range []string{"echo broken", "echo unrelated; exit 1", "echo broken; exit 2", "echo not-broken; exit 1"} {
		t.Run(command, func(t *testing.T) {
			fixture(t, "")
			run := proofRun(t, `{"mode":"reproduce","expect":"a exists","failure":"broken","command":`+toJSON(command)+`}`)
			if runController(t.Context(), run) == nil {
				t.Fatal("accepted a different failure or a passing baseline")
			}
			after := reloaded(t, run)
			if !strings.Contains(after.Problem, "baseline") || after.TaskCommits[0] != "" || strings.Contains(read(t, os.Getenv("TRACE")+".herdr"), "agent start") {
				t.Fatal(after.Problem)
			}
		})
	}
}

func TestProofStopsDependentUntilResume(t *testing.T) {
	fixture(t, "")
	run := proofRun(t, `{"mode":"verify","expect":"a is ready","command":"test -s a && test -n \"$READY_FOR_TEST\""}`)
	t.Setenv("READY_FOR_TEST", "")
	if runController(t.Context(), run) == nil {
		t.Fatal("worker summary bypassed failed proof")
	}
	after := reloaded(t, run)
	if after.TaskCommits[0] != "" || after.TaskCommits[1] != "" || strings.Contains(read(t, os.Getenv("TRACE")), "worker2") {
		t.Fatal("unverified work released")
	}
	t.Setenv("READY_FOR_TEST", "yes")
	must(t, runController(t.Context(), after))
	if got := gitOutput(t, "show", run.resultBranch()+":b"); got != "b" {
		t.Fatal(got)
	}
}

func TestProofReplaysAtIntegration(t *testing.T) {
	fixture(t, "")
	const logOnly = "untrusted-output-for-log-only"
	t.Setenv("PROOF_OUTPUT", logOnly)
	run := proofRun(t, `{"mode":"reproduce","expect":"reads a even with b","failure":"broken","command":"if ! test -s a || (test -s b && ! test -s fixed); then echo broken; exit 1; fi; echo $PROOF_OUTPUT"}`)
	must(t, runController(t.Context(), run))
	after := reloaded(t, run)
	if after.Round != 1 || gitOutput(t, "show", run.resultBranch()+":fixed") != "corrected" {
		t.Fatal("integration regression escaped", after.Reports)
	}
	must(t, after.cleanup(t.Context(), false, false))
	var out bytes.Buffer
	must(t, after.writeProof(&out, true))
	var audit struct{ Attempts []proofRecord }
	must(t, json.Unmarshal(out.Bytes(), &audit))
	var sequence []string
	for _, record := range audit.Attempts {
		sequence = append(sequence, record.Name+" "+string(record.Stage)+" "+string(record.Status))
		if record.Stage == integratedStage && record.Status == verdictPass && record.Head != after.Candidate {
			t.Fatal("wrong integrated revision", record)
		}
		if record.Task == 1 {
			want := logOnly
			if record.Stage == baselineStage || record.Status == verdictFail {
				want = "broken"
			}
			if got := strings.TrimSpace(read(t, record.Evidence)); got != want {
				t.Fatal(got, record)
			}
		}
	}
	want := []string{"proof-1 baseline PASS", "proof-1 worktree PASS", "proof-2 worktree PASS", "proof-1 integrated FAIL", "proof-1 integrated PASS", "proof-2 integrated PASS"}
	if !slices.Equal(sequence, want) {
		t.Fatal(sequence)
	}
	reviews := prompts(t, after, "r1-review-codex")
	if len(reviews) != 1 || !strings.Contains(reviews[0], audit.Attempts[0].Evidence) || !strings.Contains(reviews[0], audit.Attempts[4].Evidence) || strings.Contains(reviews[0], audit.Attempts[3].Evidence) {
		t.Fatal("reviewer lacked the baseline or received stale evidence")
	}
	if strings.Contains(reviews[0], logOnly) {
		t.Fatal("inlined untrusted log output in the review prompt")
	}
	must(t, os.Remove(audit.Attempts[0].Evidence))
	if _, err := after.target("").reviewProofPaths(); err == nil {
		t.Fatal("accepted missing baseline")
	}
	if read(t, "README") != "uncommitted" || strings.Count(gitOutput(t, "worktree", "list"), "worktrees/") != 0 {
		t.Fatal("leaked a worktree or changed original")
	}
}

func reviewProof(expect string) *Proof {
	return &Proof{Mode: "review", Expect: expect}
}

func TestProofPlanValidation(t *testing.T) {
	for _, test := range []struct {
		proof *Proof
		web   string
		valid bool
	}{
		{nil, "", false},
		{&Proof{Mode: "mystery", Expect: "x"}, "", false},
		{&Proof{Mode: "verify", Expect: "x", Command: " "}, "", false},
		{&Proof{Mode: "verify", Expect: " ", Command: "true"}, "", false},
		{&Proof{Mode: "reproduce", Expect: "x", Command: "true"}, "", false},
		{&Proof{Mode: "reproduce", Expect: "x", Command: "true", Failure: "a\nb"}, "", false},
		{&Proof{Mode: "preserve", Expect: "x", Command: "true", Failure: "bad"}, "", false},
		{&Proof{Mode: "review", Expect: "x", Command: "true"}, "", false},
		{&Proof{Mode: "web", Expect: "x"}, "", false},
		{&Proof{Mode: "ios", Expect: "x"}, "launch", false},
		{&Proof{Mode: "web", Expect: "x"}, "launch", true},
		{&Proof{Mode: "verify", Expect: "x", Command: "true"}, "", true},
	} {
		run := Run{Config: Config{Workers: chefPicksProvider}}
		err := run.setPlan(Plan{Title: "one", Acceptance: "x", Web: test.web, Tasks: []Task{{Task: "x", Agent: claude, Proof: test.proof}}})
		if (err == nil) != test.valid {
			t.Fatalf("%+v: %v", test, err)
		}
	}
}

func TestProofUsesBuilderAndDependencySnapshots(t *testing.T) {
	project := projectFixture(t, "project", false)
	fakeBuilder(t)
	plan := projectPlan()
	plan.Tasks[1].Proof = &Proof{Mode: "preserve", Expect: "producer remains readable", Command: `test "$BUILDER" = fixture
test "$(cat ../one/a)" = contract
test "$(cat README)" = "two words"
test ! -e ../notes
echo contract
echo disposable > README`}
	run := projectRun(t, project, plan, "--local", "--build-host", "fixture")
	must(t, runController(t.Context(), run))
	latest := reloaded(t, run)
	records, err := latest.proofRecords()
	must(t, err)
	if len(records) != 3 {
		t.Fatal(records)
	}
	for _, record := range records {
		if record.Repo != "two words" || record.Task != 2 || record.Siblings["one"] != latest.TaskCommits[0] || record.Status != verdictPass || !strings.Contains(read(t, record.Evidence), "contract") {
			t.Fatal(record)
		}
	}
	if strings.Contains(read(t, run.path("builds.jsonl")), "contract") {
		t.Fatal("leaked commands into build metadata")
	}
	if repoGit(t, "two words", "show", run.resultBranch()+":README") != "two words" {
		t.Fatal("committed probe edits")
	}
	must(t, latest.cleanup(t.Context(), false, false))
	checkOriginals(t, project, latest)
}

func TestProofRejectsBrokenBuilder(t *testing.T) {
	fixture(t, "")
	builder := fakeBuilder(t)
	must(t, os.WriteFile(filepath.Join(builder, "offline"), nil, 0600))
	run := proofRun(t, `{"mode":"reproduce","expect":"x","failure":"offline","command":"echo offline; exit 1"}`, "--build-host", "fixture")
	if runController(t.Context(), run) == nil {
		t.Fatal("accepted transport error")
	}
	records, err := run.proofRecords()
	must(t, err)
	if len(records) != 1 || records[0].Status != verdictError || records[0].Exit != nil {
		t.Fatal(records)
	}
}

func TestPassingTestReportNeedsRetainedLog(t *testing.T) {
	fixture(t, "")
	run, err := dispatchTestRun(t, "--local")
	must(t, err)
	run.Candidate = run.Base
	target := run.target("")
	check := Check{testsCheck, codex, testInstructions}
	for _, mode := range []string{"no-log", "empty-log", "linked-log"} {
		t.Setenv("MODE", mode)
		if got := target.cachedCheck(t.Context(), check); got.Status != verdictBlocked || !strings.Contains(got.Detail, "results.log") {
			t.Fatal(mode, got)
		}
	}
	t.Setenv("MODE", "")
	got := target.cachedCheck(t.Context(), check)
	if got.Status != verdictPass {
		t.Fatal(got)
	}
	must(t, os.Remove(filepath.Join(got.Evidence, "results.log")))
	t.Setenv("MODE", "no-log")
	if got := target.cachedCheck(t.Context(), check); got.Status != verdictBlocked {
		t.Fatal("reused missing evidence", got)
	}
}

func TestLateProofFailureCanRecover(t *testing.T) {
	fixture(t, "hang")
	run := proofRun(t, `{"mode":"verify","expect":"a exists","command":"test -s a"}`)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if runController(ctx, run) == nil {
		t.Fatal("expected timeout")
	}
	panels := openPanels(run)
	if len(panels) != 1 || panels[0].PendingResult == "" {
		t.Fatal(panels)
	}
	panel := panels[0]
	must(t, os.Remove(os.Getenv("TRACE")+".panes/"+panel.AgentName+".busy"))
	must(t, saveJSON(panel.PendingResult, Report{Status: verdictPass, Detail: "I finished"}))
	t.Setenv("MODE", "")
	if err := runController(t.Context(), run); !errors.Is(err, errProofRejected) {
		t.Fatal(err)
	}
	if latest := reloaded(t, run); latest.TaskCommits[0] != "" || openPanels(latest)[0].PendingResult != "" {
		t.Fatal("accepted or retained a bad handoff")
	}
	must(t, runController(t.Context(), run))
	if reloaded(t, run).Phase != phaseDone {
		t.Fatal("worker could not correct late delivery")
	}
}
