package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func (j Target) cachedCheck(ctx context.Context, c Check) Report {
	if strings.HasPrefix(c.name, "ui-") {
		return j.runCheck(ctx, c)
	}
	directions, err := j.chefAnswers("")
	if err != nil {
		return Report{Repo: j.Name, Name: c.name, Status: "ERROR", Detail: err.Error()}
	}
	key := sha256.Sum256([]byte(toJSON([]any{version, directions, j.Name, j.Base, j.Candidate, j.candidateHeads(), j.Plan, j.Clarifications, j.Config, j.Goal, c.instructions, c.provider, c.name})))
	path := j.path(fmt.Sprintf("pass-%x.json", key))
	var r Report
	if b, e := os.ReadFile(path); e == nil && decodeStrict(b, &r) == nil && r.Repo == j.Name && r.Name == c.name && r.Status == "PASS" && r.Detail != "" {
		fmt.Println("  ↻", j.label()+c.name, "already passed for", j.Candidate[:8])
		return r
	}
	r = j.runCheck(ctx, c)
	if r.Status == "PASS" {
		if e := saveJSON(path, r); e != nil {
			fmt.Println("cache:", e)
		}
	}
	return r
}
func screenshots(dir string) []string {
	var paths []string
	if dir == "" {
		return nil
	}
	items, _ := os.ReadDir(dir)
	for _, item := range items {
		if !item.Type().IsRegular() {
			continue
		}
		path := filepath.Join(dir, item.Name())
		f, e := os.Open(path)
		if e != nil {
			continue
		}
		conf, _, e := image.DecodeConfig(f)
		if e == nil && conf.Width >= 100 && conf.Height >= 100 && int64(conf.Width)*int64(conf.Height) <= 32_000_000 {
			if _, e = f.Seek(0, 0); e == nil {
				if _, _, e = image.Decode(f); e == nil {
					paths = append(paths, path)
				}
			}
		}
		f.Close()
	}
	return paths
}
func (j Target) compareWithFigma(ctx context.Context, reports []Report) (r Report) {
	r.Status = "ERROR"
	defer func() {
		r.Name = "figma-review"
		if r.Repo == "" {
			r.Repo = j.Name
		}
	}()
	var files []string
	sources := map[string]string{}
	for _, report := range reports {
		if strings.HasPrefix(report.Name, "ui-") {
			if report.Status != "PASS" {
				return Report{Status: "BLOCKED", Detail: "UI evidence unavailable"}
			}
			for _, file := range screenshots(report.Evidence) {
				files = append(files, file)
				sources[file] = report.label()
			}
		}
	}
	if len(files) == 0 {
		return Report{Status: "BLOCKED", Detail: "no UI evidence to compare"}
	}
	dir, e := j.workerTree(ctx, "designer", j.Candidate)
	if e != nil {
		r.Detail = e.Error()
		return
	}
	prompt := j.brief() + "\nCompare the implementation screenshots with the actual Figma frames via the Figma plugin. Open every PNG/JPEG and fetch a fresh render of each target frame. Check spacing, type, colors, content hierarchy and states. Report concrete differences with frame and screenshot references. Do not modify the design or code. If you cannot view either source report BLOCKED.\nScreenshots: " + toJSON(files) + verdictRules
	if len(j.Repositories) > 1 {
		prompt += "\nScreenshots by repository and platform: " + toJSON(sources) + "\nOn FAIL set repo to the exact repository that needs the UI fix."
	}
	var answer Report
	if e = j.runAgent(ctx, dir, "designer", "claude", "high", prompt, j.projectReportSchema(), &answer); e != nil {
		r.Detail = e.Error()
		return
	}
	if e = requirePristine(ctx, dir, j.Candidate); e != nil {
		r.Detail = e.Error()
		return
	}
	if strings.TrimSpace(answer.Detail) == "" {
		return Report{Status: "ERROR", Detail: "no comparison evidence"}
	}
	if len(j.Repositories) == 1 {
		answer.Repo = j.Name
	}
	if len(j.Repositories) > 1 && answer.Status == "FAIL" {
		if r := j.target(answer.Repo); r.Repository == nil || r.journey().Repo == "" {
			return Report{Status: "BLOCKED", Detail: "Missing or invalid UI repair repository. " + answer.Detail}
		}
	}
	return j.projectVerdict(answer)
}

type Device struct{ Name, UDID string }

// The daemon can outlive a simulator.
func (j *Run) closeDeviceSession(ctx context.Context, d Device) error {
	home, _ := os.UserHomeDir()
	if _, e := os.Stat(filepath.Join(home, ".agent-device", "sessions", j.ID)); os.IsNotExist(e) {
		return nil
	}
	raw, e := runCommand(ctx, j.Dir, "agent-device", "session", "list")
	if e != nil {
		return e
	}
	var result struct {
		Sessions []struct {
			Name string
			UUID string `json:"device_udid"`
		}
	}
	if e = json.Unmarshal([]byte(raw), &result); e != nil {
		return e
	}
	for _, s := range result.Sessions {
		if s.Name == j.ID && s.UUID == d.UDID {
			_, e = runCommand(ctx, j.Dir, "agent-device", "close", "--session", j.ID, "--udid", d.UDID)
			return e
		}
	}
	return nil
}

func (j *Run) removeSimulator(ctx context.Context) error {
	path := j.path("simulator.json")
	b, e := os.ReadFile(path)
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	var d Device
	if decodeStrict(b, &d) != nil || d.Name != "Kitchen-"+j.ID || d.UDID == "" {
		return errors.New("invalid simulator record")
	}
	sessionErr := j.closeDeviceSession(ctx, d)
	raw, e := runCommand(ctx, j.Dir, "xcrun", "simctl", "list", "devices", "--json")
	if e != nil {
		return e
	}
	var list struct{ Devices map[string][]Device }
	if e = json.Unmarshal([]byte(raw), &list); e != nil || list.Devices == nil {
		return errors.New("cannot verify simulator ownership")
	}
	for _, devices := range list.Devices {
		for _, item := range devices {
			if item.UDID != d.UDID {
				continue
			}
			if item.Name != d.Name {
				return errors.New("refusing to remove a renamed device")
			}
			_, _ = runCommand(ctx, j.Dir, "xcrun", "simctl", "shutdown", d.UDID)
			if _, e = runCommand(ctx, j.Dir, "xcrun", "simctl", "delete", d.UDID); e != nil {
				return e
			}
		}
	}
	if sessionErr != nil {
		return sessionErr
	}
	return os.Remove(path)
}
func (j Target) prepareSimulator(ctx context.Context, dir string) (string, func() error, error) {
	if e := j.removeSimulator(ctx); e != nil {
		return "", nil, e
	}
	app := ""
	if isExpo(dir) {
		var e error
		app, e = j.expoSimulatorApp(ctx, dir)
		if e != nil {
			return "", nil, e
		}
	}
	cleanup := func() error {
		c, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		var e error
		if app != "" && filepath.Dir(filepath.Dir(app)) == j.dir && strings.HasPrefix(filepath.Base(filepath.Dir(app)), "repacked-") {
			e = os.RemoveAll(filepath.Dir(app))
		}
		return errors.Join(e, j.removeSimulator(c))
	}
	d := Device{Name: "Kitchen-" + j.ID}
	id, e := runCommand(ctx, dir, "xcrun", "simctl", "create", d.Name, envOr("KITCHEN_SIM_DEVICE", "iPhone 17"))
	if e != nil {
		return "", cleanup, e
	}
	d.UDID = id
	if e = saveJSON(j.path("simulator.json"), d); e != nil {
		_, _ = runCommand(context.Background(), dir, "xcrun", "simctl", "delete", id)
		return "", cleanup, e
	}
	if _, e = runCommand(ctx, dir, "xcrun", "simctl", "bootstatus", id, "-b"); e != nil {
		return "", cleanup, e
	}
	role := fmt.Sprintf("Kitchen owns the booted simulator %s. Use agent-device with --udid %s --session %s for every interaction. Never create, delete, or operate other devices. Kitchen cleans up.", id, id, j.ID)
	if app != "" {
		if _, e = runCommand(ctx, dir, "xcrun", "simctl", "install", id, app); e != nil {
			return "", cleanup, e
		}
		role += " The current Expo simulator app is installed from " + app + ". Launch by bundle ID from its Info.plist. Do not rebuild."
	} else {
		role += " Build and install this app for that UDID."
	}
	return role, cleanup, nil
}
