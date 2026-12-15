package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

var codexThreadIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
var codexRolePattern = regexp.MustCompile(`^(worker-[1-9][0-9]*|conflict|r[0-9]+-(integration|review-codex|tests|ui-(web|ios|macos))(-[0-9]+)?)$`)

type CodexThread struct {
	ID, Cwd                                          string
	ParentThreadID, ForkedFromID, AttachedToThreadID string
	Status                                           struct{ Type string }
}

func (thread CodexThread) topLevel() bool {
	return thread.ParentThreadID == "" && thread.ForkedFromID == "" && thread.AttachedToThreadID == ""
}

func (thread CodexThread) settled() bool {
	return thread.Status.Type == "notLoaded" || thread.Status.Type == "idle"
}

func (thread CodexThread) startedIn(panel Panel, checkouts []string) bool {
	return codexThreadIDPattern.MatchString(thread.ID) && (panel.CodexThreadID == "" || panel.CodexThreadID == thread.ID) && slices.Contains(checkouts, thread.Cwd) && thread.topLevel()
}

type CodexAppServer struct {
	cmd   *exec.Cmd
	stdin io.Closer
	in    *json.Encoder
	out   *json.Decoder
	id    int
}

func startCodexAppServer(ctx context.Context) (*CodexAppServer, error) {
	cmd := newProcess(ctx, ".", "codex", "app-server", "--stdio")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		stdin.Close()
		return nil, err
	}
	server := &CodexAppServer{cmd: cmd, stdin: stdin, in: json.NewEncoder(stdin), out: json.NewDecoder(out)}
	client := map[string]any{"clientInfo": map[string]string{"name": "kitchen", "version": version}}
	if err = server.call("initialize", client, &struct{}{}); err == nil {
		err = server.in.Encode(map[string]string{"method": "initialized"})
	}
	if err != nil {
		server.stop()
		return nil, err
	}
	return server, nil
}

func (server *CodexAppServer) stop() {
	server.stdin.Close()
	_ = server.cmd.Wait()
}

func (server *CodexAppServer) call(method string, params, result any) error {
	server.id++
	if err := server.in.Encode(map[string]any{"id": server.id, "method": method, "params": params}); err != nil {
		return err
	}
	for {
		var reply struct {
			ID     int
			Result json.RawMessage
			Error  *struct{ Message string }
		}
		if err := server.out.Decode(&reply); err != nil {
			return fmt.Errorf("Codex %s: %w", method, err)
		}
		if reply.ID != server.id {
			continue
		}
		if reply.Error != nil {
			return fmt.Errorf("Codex %s: %s", method, reply.Error.Message)
		}
		return json.Unmarshal(reply.Result, result)
	}
}

func (server *CodexAppServer) threadsIn(checkouts []string) ([]CodexThread, error) {
	var list struct {
		Data       []CodexThread
		NextCursor string
	}
	params := map[string]any{"cwd": checkouts, "sourceKinds": []string{"cli"}, "limit": 20, "useStateDbOnly": true, "archived": false}
	if err := server.call("thread/list", params, &list); err != nil {
		return nil, err
	}
	if list.Data == nil || list.NextCursor != "" {
		return nil, errors.New("incomplete Codex thread list")
	}
	return list.Data, nil
}

func (run *Run) recordedCheckouts(panel Panel) []string {
	checkouts := []string{panel.Dir}
	// On macOS the CLI can store /private/var for a /var checkout.
	if physical, err := filepath.EvalSymlinks(run.dir); err == nil && physical != run.dir {
		checkouts = append(checkouts, physical+strings.TrimPrefix(panel.Dir, run.dir))
	}
	return checkouts
}

func (run *Run) retiredThread(ctx context.Context, panel Panel) (id string, found bool, err error) {
	if run.treeGroup(panel.Dir) == "" {
		return "", false, errors.New("Codex panel is outside this run's checkouts")
	}
	server, err := startCodexAppServer(ctx)
	if err != nil {
		return "", false, err
	}
	defer server.stop()
	checkouts := run.recordedCheckouts(panel)
	threads, err := server.threadsIn(checkouts)
	if err != nil {
		return "", false, err
	}
	for _, thread := range threads {
		if !thread.startedIn(panel, checkouts) {
			continue
		}
		if found {
			return "", false, errors.New("more than one Codex thread in the panel checkout")
		}
		if !thread.settled() {
			return "", false, errors.New("Codex thread not idle")
		}
		id, found = thread.ID, true
	}
	return id, found, nil
}

func (run *Run) deleteThread(ctx context.Context, panel Panel) error {
	if !panel.DeletePending || panel.State != panelClosed || panel.Provider != "codex" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	id, found, err := run.retiredThread(ctx, panel)
	if err != nil {
		return err
	}
	if found {
		if _, err = runCommand(ctx, ".", "codex", "delete", id, "--force"); err != nil {
			return err
		}
		panel.CodexThreadID = id
	}
	panel.DeletePending = false
	return saveJSON(panel.path, panel)
}

func (run *Run) retryDeletes(ctx context.Context) error {
	var errs []error
	for _, panel := range panelRecords(run, true) {
		if err := run.deleteThread(ctx, panel); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", panel.AgentName, err))
		}
	}
	return errors.Join(errs...)
}
