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

var codexUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
var codexRole = regexp.MustCompile(`^(worker-[1-9][0-9]*|conflict|r[0-9]+-(integration|review-codex|tests|ui-(web|ios|macos))(-[0-9]+)?)$`)

type codexThread struct {
	ID, Cwd                                          string
	ParentThreadID, ForkedFromID, AttachedToThreadID string
	Status                                           struct{ Type string }
}

func (t codexThread) topLevel() bool {
	return t.ParentThreadID == "" && t.ForkedFromID == "" && t.AttachedToThreadID == ""
}

func (t codexThread) settled() bool {
	return t.Status.Type == "notLoaded" || t.Status.Type == "idle"
}

func (t codexThread) startedIn(p panel, checkouts []string) bool {
	return codexUUID.MatchString(t.ID) && (p.CodexID == "" || p.CodexID == t.ID) && slices.Contains(checkouts, t.Cwd) && t.topLevel()
}

type codexAppServer struct {
	cmd   *exec.Cmd
	stdin io.Closer
	in    *json.Encoder
	out   *json.Decoder
	id    int
}

func startCodexAppServer(ctx context.Context) (*codexAppServer, error) {
	cmd := process(ctx, ".", "codex", "app-server", "--stdio")
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		in.Close()
		return nil, err
	}
	server := &codexAppServer{cmd: cmd, stdin: in, in: json.NewEncoder(in), out: json.NewDecoder(out)}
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

func (s *codexAppServer) stop() {
	s.stdin.Close()
	_ = s.cmd.Wait()
}

func (s *codexAppServer) call(method string, params, result any) error {
	s.id++
	if err := s.in.Encode(map[string]any{"id": s.id, "method": method, "params": params}); err != nil {
		return err
	}
	for {
		var msg struct {
			ID     int
			Result json.RawMessage
			Error  *struct{ Message string }
		}
		if err := s.out.Decode(&msg); err != nil {
			return fmt.Errorf("Codex %s: %w", method, err)
		}
		if msg.ID != s.id {
			continue
		}
		if msg.Error != nil {
			return fmt.Errorf("Codex %s: %s", method, msg.Error.Message)
		}
		return json.Unmarshal(msg.Result, result)
	}
}

func (s *codexAppServer) threadsIn(checkouts []string) ([]codexThread, error) {
	var list struct {
		Data       []codexThread
		NextCursor string
	}
	params := map[string]any{"cwd": checkouts, "sourceKinds": []string{"cli"}, "limit": 20, "useStateDbOnly": true, "archived": false}
	if err := s.call("thread/list", params, &list); err != nil {
		return nil, err
	}
	if list.Data == nil || list.NextCursor != "" {
		return nil, errors.New("incomplete Codex thread list")
	}
	return list.Data, nil
}

func (j *Job) recordedCheckouts(p panel) []string {
	checkouts := []string{p.Dir}
	// On macOS the CLI can store /private/var for a /var checkout.
	if physical, err := filepath.EvalSymlinks(j.dir); err == nil && physical != j.dir {
		checkouts = append(checkouts, physical+strings.TrimPrefix(p.Dir, j.dir))
	}
	return checkouts
}

func (j *Job) retiredThread(ctx context.Context, p panel) (id string, found bool, err error) {
	if j.treeRoot(p.Dir) == "" {
		return "", false, errors.New("Codex panel is outside this run's checkouts")
	}
	server, err := startCodexAppServer(ctx)
	if err != nil {
		return "", false, err
	}
	defer server.stop()
	checkouts := j.recordedCheckouts(p)
	threads, err := server.threadsIn(checkouts)
	if err != nil {
		return "", false, err
	}
	for _, t := range threads {
		if !t.startedIn(p, checkouts) {
			continue
		}
		if found {
			return "", false, errors.New("more than one Codex thread in the panel checkout")
		}
		if !t.settled() {
			return "", false, errors.New("Codex thread not idle")
		}
		id, found = t.ID, true
	}
	return id, found, nil
}

func (j *Job) deleteThread(ctx context.Context, p panel) error {
	if !p.DeletePending || p.State != "closed" || p.Provider != "codex" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	id, found, err := j.retiredThread(ctx, p)
	if err != nil {
		return err
	}
	if found {
		if _, err = command(ctx, ".", "codex", "delete", id, "--force"); err != nil {
			return err
		}
		p.CodexID = id
	}
	p.DeletePending = false
	return save(p.path, p)
}

func (j *Job) retryDeletes(ctx context.Context) error {
	var errs []error
	for _, p := range panelRecords(j, true) {
		if e := j.deleteThread(ctx, p); e != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p.Name, e))
		}
	}
	return errors.Join(errs...)
}
