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

func chefHooks(exe string) (string, error) {
	var key [16]byte
	if _, e := rand.Read(key[:]); e != nil {
		return "", e
	}
	if e := os.Setenv("KITCHEN_WATCH_KEY", hex.EncodeToString(key[:])); e != nil {
		return "", e
	}
	hook := map[string]any{"type": "command", "command": exe, "args": []string{"_watch"}, "timeout": 86400, "asyncRewake": true}
	return toJSON(map[string]any{"hooks": map[string]any{
		"PostToolUse": []any{map[string]any{"matcher": "Bash", "hooks": []any{hook}}},
		"Stop":        []any{map[string]any{"hooks": []any{hook}}},
	}}), nil
}

func notifyPath() string {
	id := os.Getenv("KITCHEN_WATCH_KEY")
	if b, e := hex.DecodeString(id); e != nil || len(b) != 16 {
		return ""
	}
	return filepath.Join(stateDir(), "notify-"+id+".json")
}

func armWatcher(j *Run) error {
	if p := notifyPath(); p != "" {
		return saveJSON(p, j.ID)
	}
	return nil
}

func watchChef(ctx context.Context, stdout io.Writer, poll time.Duration) (bool, error) {
	path := notifyPath()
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
		j, e := loadRun(id)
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
			ids, err := j.claimUnnotifiedQuestions(ctx)
			if err != nil {
				return false, err
			}
			if len(ids) > 0 {
				fmt.Fprintf(stdout, "Kitchen run %s is still active. Workers need your decision (%v). Read \"$KITCHEN_CLI\" questions %s and answer each pending ASK now using the answer command. Do not stop, resume or dispatch.\n", id, ids, id)
				return true, nil
			}
		}
		if terminal {
			channel, err := acquireLock(ctx, filepath.Base(path))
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
		if e = sleep(ctx, poll); e != nil {
			return false, e
		}
	}
}

func (j *Run) extendFixes(extra int) error {
	if extra < 1 || extra > 3 {
		return errors.New("extra-fixes must be 1–3")
	}
	lock, e := j.lock()
	if e != nil {
		return e
	}
	defer lock.Close()
	actual, e := loadRun(j.ID)
	if e != nil {
		return e
	}
	if actual.Phase != "blocked" || actual.Problem != fixLimitReached || actual.Round < actual.Config.MaxFixes || actual.Config.MaxFixes+extra > 10 {
		return errors.New("extend only a run blocked at its fix limit, up to 10 total rounds")
	}
	actual.Config.MaxFixes += extra
	return actual.enterPhase("blocked")
}

func reserveChef(ctx context.Context, resumeID string) (func(), error) {
	path := notifyPath()
	if path == "" {
		return func() {}, nil
	}
	if e := os.MkdirAll(stateDir(), 0700); e != nil {
		return nil, e
	}
	lock, e := acquireLock(ctx, filepath.Base(path))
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
		var j *Run
		j, e = loadRun(id)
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
