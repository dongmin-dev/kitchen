package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCodexCheckStartup(t *testing.T) {
	for _, scenario := range []struct {
		mode            string
		starts, prompts int
	}{
		{"canonical-start", 2, 1},
		{"failed-start", 1, 0},
	} {
		t.Run(scenario.mode, func(t *testing.T) {
			fixture(t, scenario.mode)
			t.Setenv("PATH", os.Getenv("PATH")+strings.Repeat(":/extra tools/bin", 128))
			run, err := startRun(t, "--local", "--workers", "claude", "--build-host", "fixture")
			if scenario.mode == "failed-start" {
				if err == nil || run.Phase != phaseBlocked || !strings.Contains(run.Problem, "terminal write failed") {
					t.Fatal("expected an ambiguous launch to block the run", err, run.Reports)
				}
			} else {
				must(t, err)
			}
			trace := read(t, os.Getenv("TRACE")+".herdr")
			for _, role := range []string{"r0-review-codex", "r0-tests"} {
				starts := strings.Count(trace, "agent start k-"+role+"-")
				prompts := strings.Count(trace, "agent prompt k-"+role+"-")
				if starts != scenario.starts || prompts != scenario.prompts {
					t.Errorf("%s got %d starts and %d prompts, want %d and %d", role, starts, prompts, scenario.starts, scenario.prompts)
				}
			}
		})
	}
}

func TestPromptDelivery(t *testing.T) {
	for _, scenario := range []struct {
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
		t.Run(scenario.mode+"-"+scenario.provider, func(t *testing.T) {
			fixture(t, scenario.mode)
			run, err := dispatchTestRun(t, "--local")
			must(t, err)
			dir, err := run.target("").newTree(t.Context(), "worker-1", run.Base)
			must(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var report Report
			_, err = run.runAgent(ctx, Assignment{Dir: dir, Role: "worker-1", Provider: Provider(scenario.provider), Effort: "high", Prompt: "Implement only task 1: write a", Schema: reportSchema}, &report)
			panels := openPanels(run)
			if len(panels) != 1 {
				t.Fatal(panels)
			}
			panel := panels[0]
			if scenario.problem != "" {
				if err == nil || !strings.Contains(err.Error(), scenario.problem) || panel.PendingResult == "" || panel.State != "stopped" {
					t.Fatal(err, panel)
				}
				t.Setenv("MODE", "disappeared")
				must(t, run.settlePendingHandoffs(t.Context(), false))
				if openPanels(run)[0].PendingResult != "" {
					t.Fatal("vanished agent still holds its assignment")
				}
			} else {
				must(t, err)
				if report.Status != "PASS" || panel.PendingResult != "" || panel.State != "finished" || read(t, filepath.Join(dir, "a")) != "a\n" {
					t.Fatal(panel, report)
				}
				if strings.Count(read(t, os.Getenv("TRACE")), "worker1 ") != 1 {
					t.Fatal("assignment executed more than once")
				}
			}
			trace := read(t, os.Getenv("TRACE")+".herdr")
			if strings.Count(trace, "agent prompt ") != scenario.prompts || strings.Count(trace, "agent send-keys ") != scenario.enters || strings.Count(trace, "--wait --until working --until blocked") != scenario.prompts || strings.Count(trace, "agent start ") != 1 {
				t.Fatal(trace)
			}
		})
	}
}

func TestComposer(t *testing.T) {
	for _, scenario := range []struct {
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
		if got, ok := composerDraft(scenario.screen, Provider(scenario.provider)); got != scenario.want || ok != scenario.ok {
			t.Errorf("composerDraft(%q) = %q %t", scenario.screen, got, ok)
		}
	}
}

func TestWrappedDraft(t *testing.T) {
	prompt := "Kitchen · worker-1. Read the assignment in \"/Users/example/file name.md\""
	for _, draft := range []string{
		prompt,
		strings.Replace(prompt, "file name", "file\nname", 1),
		strings.Replace(prompt, "example/file", "example/fi\nle", 1),
	} {
		if !matchesWrappedPrompt(draft, prompt) {
			t.Errorf("rejected wrapped draft %q", draft)
		}
	}
	for _, draft := range []string{strings.Replace(prompt, "file name", "filename", 1), prompt + " x", "Kitchen"} {
		if matchesWrappedPrompt(draft, prompt) {
			t.Errorf("accepted a different draft %q", draft)
		}
	}
}
