package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPromptDelivery(t *testing.T) {
	for _, tc := range []struct {
		mode, provider, problem string
		prompts, enters         int
	}{
		{"warming", "claude", "", 1, 0},
		{"ready-unknown", "codex", "", 1, 0},
		{"not-ready", "codex", "", 2, 0},
		{"uncertain", "codex", "unconfirmed", 1, 0},
		{"stalled-lost", "codex", "", 2, 0},
		{"stalled-draft", "claude", "", 1, 1},
		{"stalled-draft", "codex", "", 1, 1},
		{"stalled-late", "claude", "", 1, 0},
		{"stalled-repeat", "codex", "unconfirmed", 2, 0},
		{"stalled-dialog", "claude", "interactive dialog", 1, 0},
		{"stalled-replaced", "codex", "identity changed", 1, 0},
		{"stalled-session", "codex", "session changed", 1, 0},
		{"stalled-other", "claude", "unconfirmed", 1, 0},
		{"stalled-activity", "codex", "unconfirmed", 1, 0},
	} {
		t.Run(tc.mode+"-"+tc.provider, func(t *testing.T) {
			fixture(t, tc.mode)
			j, e := dispatchTestRun(t, "--local")
			must(t, e)
			dir, e := j.target("").newTree(t.Context(), "worker-1", j.Base)
			must(t, e)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var r Report
			e = j.runAgent(ctx, dir, "worker-1", tc.provider, "high", "Implement only task 1: write a", reportSchema, &r)
			ps := openPanels(j)
			if len(ps) != 1 {
				t.Fatal(ps)
			}
			p := ps[0]
			if tc.problem != "" {
				if e == nil || !strings.Contains(e.Error(), tc.problem) || p.PendingResult == "" || p.State != "stopped" {
					t.Fatal(e, p)
				}
				t.Setenv("MODE", "disappeared")
				must(t, j.settlePendingHandoffs(t.Context(), false))
				if openPanels(j)[0].PendingResult != "" {
					t.Fatal("vanished agent still holds its assignment")
				}
			} else {
				must(t, e)
				if r.Status != "PASS" || p.PendingResult != "" || p.State != "finished" || read(t, filepath.Join(dir, "a")) != "a\n" {
					t.Fatal(p, r)
				}
				if strings.Count(read(t, os.Getenv("TRACE")), "worker1 ") != 1 {
					t.Fatal("assignment executed more than once")
				}
			}
			trace := read(t, os.Getenv("TRACE")+".herdr")
			if strings.Count(trace, "agent prompt ") != tc.prompts || strings.Count(trace, "agent send-keys ") != tc.enters || strings.Count(trace, "--wait --until working --until blocked") != tc.prompts || strings.Count(trace, "agent start ") != 1 {
				t.Fatal(trace)
			}
		})
	}
}

func TestComposer(t *testing.T) {
	for _, tc := range []struct {
		screen, provider, want string
		ok                     bool
	}{
		{"❯ old\n───\n❯ Kitche\n  n · worker\n─────\nhelp", "claude", "Kitche\nn · worker", true},
		{"› old\n• completed\n──────\n› \n──────\n  gpt", "codex", "", true},
		{"❯ old\n❯ Accept\nenter to select", "claude", "", false},
		{"❯ old task\nworking", "claude", "", false},
		{"───\n❯ Submit\n───\nesc to cancel", "claude", "", false},
		{"───\n› Ask Codex to do anything\n───", "codex", "Ask Codex to do anything", true},
		{"no draft", "codex", "", false},
	} {
		if got, ok := composerDraft(tc.screen, tc.provider); got != tc.want || ok != tc.ok {
			t.Errorf("composerDraft(%q) = %q %t", tc.screen, got, ok)
		}
	}
}

func TestWrappedDraft(t *testing.T) {
	want := "Kitchen · worker-1. Read the assignment in \"/Users/example/file name.md\""
	if !sameDraft("Kitchen · worker-1. Read the assignment in \"/Users/\nexample/fi\nle name.md\"", want) || sameDraft(strings.Replace(want, "file name", "filename", 1), want) || sameDraft(want+" x", want) {
		t.Fatal("draft matching lost significant text")
	}
}
