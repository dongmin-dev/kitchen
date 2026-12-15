package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var codexUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
var codexRole = regexp.MustCompile(`^(worker-[1-9][0-9]*|conflict|r[0-9]+-(integration|review-codex|tests|ui-(web|ios|macos))(-[0-9]+)?)$`)

type codexThread struct {
	ID, Cwd, Originator, Source, Preview                        string
	ParentThreadID, ForkedFromID, AttachedToThreadID, ProjectID string
	Section                                                     any
	Ephemeral, IsPinned                                         bool
	Status                                                      struct{ Type string }
}

type codexTurn struct {
	Status string
	Items  []struct {
		Type    string
		Content []struct{ Type, Text string }
	}
}

// Use the installed Codex protocol, independent of its local database layout.
type codexRPC struct {
	in  *json.Encoder
	out *json.Decoder
	id  int
}

func (c *codexRPC) call(method string, params, result any) error {
	c.id++
	if err := c.in.Encode(map[string]any{"id": c.id, "method": method, "params": params}); err != nil {
		return err
	}
	for {
		var msg struct {
			ID     int
			Result json.RawMessage
			Error  *struct{ Message string }
		}
		if err := c.out.Decode(&msg); err != nil {
			return fmt.Errorf("Codex %s: %w", method, err)
		}
		if msg.ID != c.id {
			continue
		}
		if msg.Error != nil {
			return fmt.Errorf("Codex %s: %s", method, msg.Error.Message)
		}
		return json.Unmarshal(msg.Result, result)
	}
}

// A UUID or a job directory alone cannot establish ownership. Reconstruct only
// this panel's random assignment paths, including its original pre-2.3 prompt.
func (j *Job) codexPrompts(p panel) (map[string]bool, error) {
	if !validID.MatchString(j.ID) || j.dir != filepath.Join(root(), j.ID) || j.treeRoot(p.Dir) == "" || !codexRole.MatchString(p.Role) || filepath.Dir(p.path) != j.dir {
		return nil, errors.New("unverified Codex panel path or role")
	}
	stem := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p.path), "panel-"), ".json")
	re := regexp.MustCompile(`^[0-9]{19}-` + regexp.QuoteMeta(p.Role) + `-([a-f0-9]{12})\.md$`)
	first := stem + ".md"
	m := re.FindStringSubmatch(first)
	if m == nil || (p.Name != "k-"+p.Role+"-"+m[1] && p.Name != "k-"+m[1]) {
		return nil, errors.New("unverified Codex panel identity")
	}
	expected := map[string]bool{}
	for _, name := range append([]string{first}, p.Assignments...) {
		if !re.MatchString(name) {
			return nil, errors.New("unverified Codex assignment")
		}
		path := j.path(name)
		info, e := os.Lstat(path)
		if e != nil || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("missing Codex assignment %s", name)
		}
		text := assignmentPrompt(p.Role, path)
		expected[text] = true
		if name == first {
			expected[text+fmt.Sprintf(" Goal preview: %.180s", strings.Join(strings.Fields(j.Goal), " "))] = true
		}
	}
	return expected, nil
}

func (t codexThread) matches(p panel, prompts map[string]bool) bool {
	return codexUUID.MatchString(t.ID) && (p.CodexID == "" || p.CodexID == t.ID) &&
		sameDir(p.Dir, t.Cwd) && t.Source == "cli" && t.Originator == "codex-tui" && prompts[t.Preview] &&
		t.ParentThreadID == "" && t.ForkedFromID == "" && t.AttachedToThreadID == "" && !t.Ephemeral &&
		t.Section == nil && t.ProjectID == "" && !t.IsPinned
}

func (t codexTurn) own(prompts map[string]bool) bool {
	found := false
	for _, item := range t.Items {
		if item.Type != "userMessage" {
			continue
		}
		if len(item.Content) != 1 || item.Content[0].Type != "text" || !prompts[item.Content[0].Text] {
			return false
		}
		found = true
	}
	return found
}

// Return an empty ID for already-removed or unowned threads. In particular,
// do not follow forks or delete a conversation a user has since continued.
func (j *Job) closedThread(ctx context.Context, p panel) (string, error) {
	prompts, err := j.codexPrompts(p)
	if err != nil {
		return "", err
	}
	cmd := process(ctx, ".", "codex", "app-server", "--stdio")
	in, err := cmd.StdinPipe()
	if err != nil {
		return "", err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return "", err
	}
	if err = cmd.Start(); err != nil {
		in.Close()
		out.Close()
		return "", err
	}
	defer func() {
		in.Close()
		out.Close()
		_ = cmd.Wait()
	}()
	rpc := codexRPC{in: json.NewEncoder(in), out: json.NewDecoder(out)}
	init := map[string]any{"clientInfo": map[string]string{"name": "kitchen", "version": version}}
	if err = rpc.call("initialize", init, &struct{}{}); err != nil {
		return "", err
	}
	if err = rpc.in.Encode(map[string]string{"method": "initialized"}); err != nil {
		return "", err
	}
	dirs := []string{p.Dir}
	// On macOS the CLI can store /private/var for a /var checkout. The
	// checkout itself may have been removed before a cleanup retry.
	if physical, e := filepath.EvalSymlinks(j.dir); e == nil && physical != j.dir {
		dirs = append(dirs, physical+strings.TrimPrefix(p.Dir, j.dir))
	}
	var list struct {
		Data       []codexThread
		NextCursor string
	}
	params := map[string]any{"cwd": dirs, "sourceKinds": []string{"cli"}, "limit": 20, "useStateDbOnly": true, "archived": false}
	if err = rpc.call("thread/list", params, &list); err != nil {
		return "", err
	}
	if list.Data == nil || list.NextCursor != "" {
		return "", errors.New("incomplete Codex thread list")
	}
	var id string
	for _, t := range list.Data {
		if len(dirs) == 2 && t.Cwd == dirs[1] {
			t.Cwd = p.Dir
		}
		if !t.matches(p, prompts) {
			continue
		}
		if id != "" {
			return "", errors.New("ambiguous Codex thread ownership")
		}
		if t.Status.Type != "notLoaded" && t.Status.Type != "idle" {
			return "", errors.New("Codex thread not idle")
		}
		id = t.ID
	}
	if id == "" {
		if len(list.Data) > 0 {
			fmt.Println("  Retained unverified Codex conversation for", p.Name)
		}
		return "", nil
	}
	var history struct {
		Data       []codexTurn
		NextCursor string
	}
	if err = rpc.call("thread/turns/list", map[string]any{"threadId": id, "itemsView": "summary", "limit": 100}, &history); err != nil {
		return "", err
	}
	if len(history.Data) == 0 || history.NextCursor != "" {
		return "", errors.New("incomplete Codex turn history")
	}
	for _, turn := range history.Data {
		if turn.Status != "completed" && turn.Status != "failed" && turn.Status != "interrupted" {
			return "", errors.New("Codex turn still active")
		}
		if !turn.own(prompts) {
			fmt.Println("  Retained Codex conversation with other input for", p.Name)
			return "", nil
		}
	}
	return id, nil
}

func (j *Job) deleteThread(ctx context.Context, p panel) error {
	if !p.DeletePending || p.State != "closed" || p.Provider != "codex" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	id, err := j.closedThread(ctx, p)
	if err != nil {
		return err
	}
	if id != "" {
		p.CodexID = id
		if err = save(p.path, p); err != nil {
			return err
		}
		if _, err = command(ctx, ".", "codex", "delete", id, "--force"); err != nil {
			return err
		}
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
