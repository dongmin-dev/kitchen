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

// Only a previous pass for the same inputs in this run can be reused.
// Screens and design reviews always run against fresh evidence.
func (j *Job) checked(ctx context.Context, c check) Report {
	if strings.HasPrefix(c.name, "ui-") {
		return j.verify(ctx, c)
	}
	directions, err := j.directions("")
	if err != nil {
		return Report{Name: c.name, Status: "ERROR", Detail: err.Error()}
	}
	key := sha256.Sum256([]byte(stringify([]any{version, directions, j.Base, j.Candidate, j.Plan, j.Notes, j.Config, j.Goal, c.role, c.provider, c.name})))
	path := j.path(fmt.Sprintf("pass-%x.json", key))
	var r Report
	if b, e := os.ReadFile(path); e == nil && decode(b, &r) == nil && r.Name == c.name && r.Status == "PASS" && r.Detail != "" {
		fmt.Println("  ↻", c.name, "already passed for", j.Candidate[:8])
		return r
	}
	r = j.verify(ctx, c)
	if r.Status == "PASS" {
		if e := save(path, r); e != nil {
			fmt.Println("cache:", e)
		}
	}
	return r
}
func pictures(dir string) []string {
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
func (j *Job) compare(ctx context.Context, reports []Report) (r Report) {
	r.Status = "ERROR"
	defer func() { r.Name = "figma-review" }()
	var files []string
	for _, report := range reports {
		if strings.HasPrefix(report.Name, "ui-") {
			if report.Status != "PASS" {
				return Report{Status: "BLOCKED", Detail: "UI evidence unavailable"}
			}
			files = append(files, pictures(report.Evidence)...)
		}
	}
	if len(files) == 0 {
		return Report{Status: "BLOCKED", Detail: "no UI evidence to compare"}
	}
	dir, e := j.taskTree(ctx, "designer", j.Candidate)
	if e != nil {
		r.Detail = e.Error()
		return
	}
	prompt := j.brief() + "\nCompare the implementation screenshots with the actual Figma frames via the Figma plugin. Open every PNG/JPEG and fetch a fresh render of each target frame. Check spacing, type, colors, content hierarchy and states. Report concrete differences with frame and screenshot references. Do not modify the design or code. If you cannot view either source report BLOCKED.\nScreenshots: " + stringify(files) + verdict
	var answer Report
	if e = j.agent(ctx, dir, "designer", "claude", "high", prompt, reportSchema, &answer); e != nil {
		r.Detail = e.Error()
		return
	}
	if e = pristine(ctx, dir, j.Candidate); e != nil {
		r.Detail = e.Error()
		return
	}
	if strings.TrimSpace(answer.Detail) == "" {
		return Report{Status: "ERROR", Detail: "no comparison evidence"}
	}
	return answer
}

type device struct{ Name, UDID string }

// The daemon can outlive a simulator. Close only the exact run and device.
func (j *Job) closeDevice(ctx context.Context, d device) error {
	home, _ := os.UserHomeDir()
	if _, e := os.Stat(filepath.Join(home, ".agent-device", "sessions", j.ID)); os.IsNotExist(e) {
		return nil
	}
	raw, e := command(ctx, j.Repo, "agent-device", "session", "list")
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
			_, e = command(ctx, j.Repo, "agent-device", "close", "--session", j.ID, "--udid", d.UDID)
			return e
		}
	}
	return nil
}

func (j *Job) removeSimulator(ctx context.Context) error {
	path := j.path("simulator.json")
	b, e := os.ReadFile(path)
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	var d device
	if decode(b, &d) != nil || d.Name != "Kitchen-"+j.ID || d.UDID == "" {
		return errors.New("invalid simulator record")
	}
	sessionErr := j.closeDevice(ctx, d)
	raw, e := command(ctx, j.Repo, "xcrun", "simctl", "list", "devices", "--json")
	if e != nil {
		return e
	}
	var list struct{ Devices map[string][]device }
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
			_, _ = command(ctx, j.Repo, "xcrun", "simctl", "shutdown", d.UDID)
			if _, e = command(ctx, j.Repo, "xcrun", "simctl", "delete", d.UDID); e != nil {
				return e
			}
		}
	}
	if sessionErr != nil {
		return sessionErr
	}
	return os.Remove(path)
}
func (j *Job) ios(ctx context.Context, dir string) (string, func() error, error) {
	if e := j.removeSimulator(ctx); e != nil {
		return "", nil, e
	}
	app := ""
	if isExpo(dir) {
		var e error
		app, e = j.expo(ctx, dir)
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
	d := device{Name: "Kitchen-" + j.ID}
	id, e := command(ctx, dir, "xcrun", "simctl", "create", d.Name, env("KITCHEN_SIM_DEVICE", "iPhone 17"))
	if e != nil {
		return "", cleanup, e
	}
	d.UDID = id
	if e = save(j.path("simulator.json"), d); e != nil {
		_, _ = command(context.Background(), dir, "xcrun", "simctl", "delete", id)
		return "", cleanup, e
	}
	if _, e = command(ctx, dir, "xcrun", "simctl", "bootstatus", id, "-b"); e != nil {
		return "", cleanup, e
	}
	role := fmt.Sprintf("Kitchen owns the booted simulator %s. Use agent-device with --udid %s --session %s for every interaction. Never create, delete, or operate other devices. Kitchen cleans up.", id, id, j.ID)
	if app != "" {
		if _, e = command(ctx, dir, "xcrun", "simctl", "install", id, app); e != nil {
			return "", cleanup, e
		}
		role += " The current Expo simulator app is installed from " + app + ". Launch by bundle ID from its Info.plist. Do not rebuild."
	} else {
		role += " Build and install this app for that UDID."
	}
	return role, cleanup, nil
}
