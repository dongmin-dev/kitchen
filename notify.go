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

func chefHooks(executable, host string) (string, error) {
	var key [16]byte
	if _, err := rand.Read(key[:]); err != nil {
		return "", err
	}
	if err := os.Setenv("KITCHEN_WATCH_KEY", hex.EncodeToString(key[:])); err != nil {
		return "", err
	}
	hook := map[string]any{"type": "command", "command": executable, "args": []string{"_watch"}, "timeout": 86400, "asyncRewake": true}
	settings := map[string]any{"hooks": map[string]any{
		"PostToolUse": []any{map[string]any{"matcher": "Bash", "hooks": []any{hook}}},
		"Stop":        []any{map[string]any{"hooks": []any{hook}}},
	}}
	if host != "" {
		if err := installBuildBin(chefBuildBin(), host, ""); err != nil {
			return "", err
		}
		settings["env"] = buildEnvironment(chefBuildBin(), host, "")
	}
	return toJSON(settings), nil
}

func notifyPath() string {
	id := os.Getenv("KITCHEN_WATCH_KEY")
	if data, err := hex.DecodeString(id); err != nil || len(data) != 16 {
		return ""
	}
	return filepath.Join(stateDir(), "notify-"+id+".json")
}

func armWatcher(run *Run) error {
	if path := notifyPath(); path != "" {
		return saveJSON(path, run.ID)
	}
	return nil
}

const controllerStartGrace = 30 * time.Second

func notifyFileReplaced(path string, opened os.FileInfo) (bool, error) {
	current, err := os.Stat(path)
	if os.IsNotExist(err) || err == nil && !os.SameFile(current, opened) {
		return true, nil
	}
	return false, err
}

func (run *Run) controllerExited(watched time.Duration) bool {
	if run.Phase.controllerStopped() {
		return true
	}
	if watched <= controllerStartGrace {
		return false
	}
	lock, err := run.lock()
	if err != nil {
		return false
	}
	lock.Close()
	return true
}

func announceControllerExit(ctx context.Context, stdout io.Writer, path string, opened os.FileInfo, id string) (bool, error) {
	channel, err := acquireLock(ctx, filepath.Base(path))
	if err != nil {
		return false, err
	}
	defer channel.Close()
	if replaced, err := notifyFileReplaced(path, opened); replaced || err != nil {
		return false, err
	}
	if err := os.Remove(path); err != nil {
		return false, err
	}
	fmt.Fprintf(stdout, "Kitchen controller stopped for %s. Read \"$KITCHEN_CLI\" status %s now. Report the verified outcome or continue this same run if recoverable. Do not dispatch a duplicate.\n", id, id)
	return true, nil
}

func watchChef(ctx context.Context, stdout io.Writer, poll time.Duration) (bool, error) {
	path := notifyPath()
	if path == "" {
		return false, nil
	}
	file, err := os.Open(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer file.Close()
	if err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	var id string
	if err = json.NewDecoder(file).Decode(&id); err != nil {
		return false, err
	}
	opened, err := file.Stat()
	if err != nil {
		return false, err
	}
	watchStart := time.Now()
	for {
		if replaced, err := notifyFileReplaced(path, opened); replaced || err != nil {
			return false, err
		}
		run, err := loadRun(id)
		if err != nil {
			return false, err
		}
		if run.controllerExited(time.Since(watchStart)) {
			return announceControllerExit(ctx, stdout, path, opened, id)
		}
		questions, err := run.claimUnnotifiedQuestions(ctx)
		if err != nil {
			return false, err
		}
		if len(questions) > 0 {
			fmt.Fprintf(stdout, "Kitchen run %s is still active. Workers need your decision (%v). Read \"$KITCHEN_CLI\" questions %s and answer each pending ASK now using the answer command. Do not stop, resume or dispatch.\n", id, questions, id)
			return true, nil
		}
		if err = sleep(ctx, poll); err != nil {
			return false, err
		}
	}
}

func (run *Run) extendFixes(extra int) error {
	if extra < 1 || extra > 3 {
		return errors.New("extra-fixes must be 1–3")
	}
	lock, err := run.lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	actual, err := loadRun(run.ID)
	if err != nil {
		return err
	}
	if actual.Phase != phaseBlocked || actual.Problem != fixLimitReached || actual.Round < actual.Config.MaxFixes || actual.Config.MaxFixes+extra > 10 {
		return errors.New("extend only a run blocked at its fix limit, up to 10 total rounds")
	}
	actual.Config.MaxFixes += extra
	return actual.enterPhase(phaseBlocked)
}

func reserveChef(ctx context.Context, resumeID string) (func(), error) {
	path := notifyPath()
	if path == "" {
		return func() {}, nil
	}
	if err := os.MkdirAll(stateDir(), 0700); err != nil {
		return nil, err
	}
	lock, err := acquireLock(ctx, filepath.Base(path))
	if err != nil {
		return nil, err
	}
	unlock := func() { lock.Close() }
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return unlock, nil
	}
	var id string
	if err == nil {
		err = json.Unmarshal(data, &id)
	}
	if err == nil && id != resumeID {
		var run *Run
		run, err = loadRun(id)
		if err == nil && !run.Phase.controllerStopped() {
			err = fmt.Errorf("Chef already has run %s. Check its status or resume that ID before dispatching again", id)
		}
	}
	if err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}
