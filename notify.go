package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// A random per-Chef channel prevents another Chef (even in the same repo)
// from receiving this run's completion. Nothing is typed into a pane.
func chefHooks(exe string) (string, error) {
	var key [16]byte
	if _, e := rand.Read(key[:]); e != nil {
		return "", e
	}
	if e := os.Setenv("KITCHEN_WATCH_KEY", hex.EncodeToString(key[:])); e != nil {
		return "", e
	}
	hook := map[string]any{"type": "command", "command": exe, "args": []string{"_watch"}, "timeout": 86400, "asyncRewake": true}
	return stringify(map[string]any{"hooks": map[string]any{
		"PostToolUse": []any{map[string]any{"matcher": "Bash", "hooks": []any{hook}}},
		"Stop":        []any{map[string]any{"hooks": []any{hook}}},
	}}), nil
}

func channelPath() string {
	id := os.Getenv("KITCHEN_WATCH_KEY")
	if b, e := hex.DecodeString(id); e != nil || len(b) != 16 {
		return ""
	}
	return filepath.Join(root(), "notify-"+id+".json")
}

func armWatcher(j *Job) error {
	if p := channelPath(); p != "" {
		return save(p, j.ID)
	}
	return nil
}

func watchChef(ctx context.Context, stdout io.Writer, poll time.Duration) (bool, error) {
	path := channelPath()
	if path == "" {
		return false, nil
	}
	f, e := os.Open(path)
	if os.IsNotExist(e) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	defer f.Close()
	if e = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); errors.Is(e, syscall.EWOULDBLOCK) {
		return false, nil
	} else if e != nil {
		return false, e
	}
	var id string
	if e = json.NewDecoder(f).Decode(&id); e != nil {
		return false, e
	}
	info, e := f.Stat()
	if e != nil {
		return false, e
	}
	start := time.Now()
	for {
		fi, e := os.Stat(path)
		if os.IsNotExist(e) || e == nil && !os.SameFile(fi, info) {
			return false, nil
		}
		if e != nil {
			return false, e
		}
		j, e := load(id)
		if e != nil {
			return false, e
		}
		terminal := terminalPhase(j.Phase)
		if !terminal && time.Since(start) > 30*time.Second {
			if lock, err := j.lock(); err == nil {
				lock.Close()
				terminal = true
			}
		}
		if !terminal {
			ids, err := j.wakeQuestions(ctx)
			if err != nil {
				return false, err
			}
			if len(ids) > 0 {
				// Keep the channel armed. The next Bash or Stop hook will
				// continue watching later questions and final completion.
				fmt.Fprintf(stdout, "Kitchen run %s is still active. Workers need your decision (%v). Read \"$KITCHEN_CLI\" questions %s and answer each pending ASK now using the answer command. Do not stop, resume or dispatch.\n", id, ids, id)
				return true, nil
			}
		}
		if terminal {
			// A new assignment may have replaced this file since the poll.
			channel, err := resourceLock(ctx, filepath.Base(path))
			if err != nil {
				return false, err
			}
			defer channel.Close()
			current, err := os.Stat(path)
			if os.IsNotExist(err) || err == nil && !os.SameFile(current, info) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			if err := os.Remove(path); err != nil {
				return false, err
			}
			fmt.Fprintf(stdout, "Kitchen controller stopped for %s. Read \"$KITCHEN_CLI\" status %s now. Report the verified outcome or continue this same run if recoverable. Do not dispatch a duplicate.\n", id, id)
			return true, nil
		}
		if e = delay(ctx, poll); e != nil {
			return false, e
		}
	}
}

// A revised repair budget belongs to the same run. No new base, design,
// worker plan, or history copy. Explicit limit even across resumes.
func (j *Job) extend(extra int) error {
	if extra < 1 || extra > 3 {
		return errors.New("extra-fixes must be 1–3")
	}
	lock, e := j.lock()
	if e != nil {
		return e
	}
	defer lock.Close()
	actual, e := load(j.ID)
	if e != nil {
		return e
	}
	if actual.Phase != "blocked" || actual.Problem != fixLimit || actual.Round < actual.Config.Fixes || actual.Config.Fixes+extra > 10 {
		return errors.New("extend only a run blocked at its fix limit, up to 10 total rounds")
	}
	actual.Config.Fixes += extra
	return actual.mark("blocked")
}

// Serialize submission and notification replacement within one Chef. A
// repeated dispatch must not strand a running controller with no watcher.
func reserveChef(ctx context.Context, resumeID string) (func(), error) {
	path := channelPath()
	if path == "" {
		return func() {}, nil
	}
	if e := os.MkdirAll(root(), 0700); e != nil {
		return nil, e
	}
	lock, e := resourceLock(ctx, filepath.Base(path))
	if e != nil {
		return nil, e
	}
	unlock := func() { lock.Close() }
	b, e := os.ReadFile(path)
	if os.IsNotExist(e) {
		return unlock, nil
	}
	var id string
	if e == nil {
		e = json.Unmarshal(b, &id)
	}
	if e == nil && id != resumeID {
		var j *Job
		j, e = load(id)
		if e == nil && !terminalPhase(j.Phase) {
			e = fmt.Errorf("Chef already has run %s. Check its status or resume that ID before dispatching again", id)
		}
	}
	if e != nil {
		unlock()
		return nil, e
	}
	return unlock, nil
}

func terminalPhase(phase string) bool {
	return phase == "done" || phase == "interrupted" || phase == "blocked" || phase == "cleaned"
}
