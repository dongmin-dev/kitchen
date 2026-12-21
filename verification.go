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

func hasTestLog(dir string) bool {
	if dir == "" {
		return false
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	log, err := os.Lstat(filepath.Join(dir, "results.log"))
	return err == nil && log.Mode().IsRegular() && log.Size() > 0
}

func (target Target) cachedCheck(ctx context.Context, check Check) Report {
	if check.walksUI() {
		return target.runCheck(ctx, check)
	}
	directions, err := target.chefAnswers("")
	if err != nil {
		return Report{Repo: target.Name, Name: check.name, Status: verdictError, Detail: err.Error()}
	}
	key := sha256.Sum256([]byte(toJSON([]any{version, directions, target.Name, target.Base, target.Candidate, target.candidateHeads(), target.Plan, target.Clarifications, target.Config, target.Goal, check.instructions, check.provider, check.name})))
	path := target.path(fmt.Sprintf("pass-%x.json", key))
	var report Report
	if data, err := os.ReadFile(path); err == nil && decodeStrict(data, &report) == nil && report.Repo == target.Name && report.Name == check.name && report.Status == verdictPass && report.Detail != "" && target.evidenceAvailable(check, report) {
		fmt.Println("  ↻", target.label()+check.name, "already passed for", target.Candidate[:8])
		return report
	}
	report = target.runCheck(ctx, check)
	if report.Status == verdictPass {
		if err := saveJSON(path, report); err != nil {
			fmt.Println("cache:", err)
		}
	}
	return report
}
func (target Target) evidenceAvailable(check Check, report Report) bool {
	if check.reviews() {
		return report.Comments.verdict() == verdictPass
	}
	if report.Name != testsCheck {
		return true
	}
	if target.Config.TestCommand == "" {
		return hasTestLog(report.Evidence)
	}
	info, err := os.Lstat(report.Evidence)
	return err == nil && info.Mode().IsRegular()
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
		file, err := os.Open(path)
		if err != nil {
			continue
		}
		conf, _, err := image.DecodeConfig(file)
		if err == nil && conf.Width >= 100 && conf.Height >= 100 && int64(conf.Width)*int64(conf.Height) <= 32_000_000 {
			if _, err = file.Seek(0, 0); err == nil {
				if _, _, err = image.Decode(file); err == nil {
					paths = append(paths, path)
				}
			}
		}
		file.Close()
	}
	return paths
}
func (target Target) compareWithFigma(ctx context.Context, reports []Report) (report Report) {
	report.Status = verdictError
	defer func() {
		report.Name = figmaReviewCheck
		if report.Repo == "" {
			report.Repo = target.Name
		}
	}()
	var files []string
	sources := map[string]string{}
	for _, report := range reports {
		if isUICheck(report.Name) {
			if report.Status != verdictPass {
				return Report{Status: verdictBlocked, Detail: "UI evidence unavailable"}
			}
			for _, file := range screenshots(report.Evidence) {
				files = append(files, file)
				sources[file] = report.label()
			}
		}
	}
	if len(files) == 0 {
		return Report{Status: verdictBlocked, Detail: "no UI evidence to compare"}
	}
	dir, err := target.workerTree(ctx, designerRole, target.Candidate)
	if err != nil {
		report.Detail = err.Error()
		return
	}
	prompt := target.brief() + "\nCompare the implementation screenshots with the actual Figma frames via the Figma plugin. Open every PNG/JPEG and fetch a fresh render of each target frame. Check spacing, type, colors, content hierarchy and states. Report concrete differences with frame and screenshot references. Do not modify the design or code. If you cannot view either source report BLOCKED.\nScreenshots: " + toJSON(files) + verdictRules
	if len(target.Repositories) > 1 {
		prompt += "\nScreenshots by repository and platform: " + toJSON(sources) + "\nOn FAIL set repo to the exact repository that needs the UI fix."
	}
	var answer Report
	if _, err = target.runAgent(ctx, Assignment{Dir: dir, Role: designerRole, Provider: claude, Effort: "high", Prompt: prompt, Schema: target.projectReportSchema()}, &answer); err != nil {
		report.Detail = err.Error()
		return
	}
	if err = requirePristine(ctx, dir, target.Candidate); err != nil {
		report.Detail = err.Error()
		return
	}
	if strings.TrimSpace(answer.Detail) == "" {
		return Report{Status: verdictError, Detail: "no comparison evidence"}
	}
	if len(target.Repositories) == 1 {
		answer.Repo = target.Name
	}
	if len(target.Repositories) > 1 && answer.Status == verdictFail {
		if target := target.target(answer.Repo); target.Repository == nil || target.journey().Repo == "" {
			return Report{Status: verdictBlocked, Detail: "Missing or invalid UI repair repository. " + answer.Detail}
		}
	}
	return target.projectVerdict(answer)
}

type Device struct{ Name, UDID string }

func (run *Run) closeDeviceSession(ctx context.Context, device Device) error {
	home, _ := os.UserHomeDir()
	if _, err := os.Stat(filepath.Join(home, ".agent-device", "sessions", run.ID)); os.IsNotExist(err) {
		return nil
	}
	sessionsJSON, err := runCommand(ctx, run.Dir, "agent-device", "session", "list")
	if err != nil {
		return err
	}
	var sessionList struct {
		Sessions []struct {
			Name string
			UDID string `json:"device_udid"`
		}
	}
	if err = json.Unmarshal([]byte(sessionsJSON), &sessionList); err != nil {
		return err
	}
	for _, session := range sessionList.Sessions {
		if session.Name == run.ID && session.UDID == device.UDID {
			_, err = runCommand(ctx, run.Dir, "agent-device", "close", "--session", run.ID, "--udid", device.UDID)
			return err
		}
	}
	return nil
}

func (run *Run) removeSimulator(ctx context.Context) error {
	path := run.path("simulator.json")
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var device Device
	if decodeStrict(data, &device) != nil || device.Name != "Kitchen-"+run.ID || device.UDID == "" {
		return errors.New("invalid simulator record")
	}
	sessionErr := run.closeDeviceSession(ctx, device)
	devicesJSON, err := runCommand(ctx, run.Dir, "xcrun", "simctl", "list", "devices", "--json")
	if err != nil {
		return err
	}
	var simulatorList struct{ Devices map[string][]Device }
	if err = json.Unmarshal([]byte(devicesJSON), &simulatorList); err != nil || simulatorList.Devices == nil {
		return errors.New("cannot verify simulator ownership")
	}
	for _, devices := range simulatorList.Devices {
		for _, simulator := range devices {
			if simulator.UDID != device.UDID {
				continue
			}
			if simulator.Name != device.Name {
				return errors.New("refusing to remove a renamed device")
			}
			_, _ = runCommand(ctx, run.Dir, "xcrun", "simctl", "shutdown", device.UDID)
			if _, err = runCommand(ctx, run.Dir, "xcrun", "simctl", "delete", device.UDID); err != nil {
				return err
			}
		}
	}
	if sessionErr != nil {
		return sessionErr
	}
	return os.Remove(path)
}
func (target Target) prepareSimulator(ctx context.Context, dir string) (string, func() error, error) {
	if err := target.removeSimulator(ctx); err != nil {
		return "", nil, err
	}
	app := ""
	if isExpo(dir) {
		var err error
		app, err = target.expoSimulatorApp(ctx, dir)
		if err != nil {
			return "", nil, err
		}
	}
	cleanup := func() error {
		bounded, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		var err error
		if app != "" && filepath.Dir(filepath.Dir(app)) == target.dir && strings.HasPrefix(filepath.Base(filepath.Dir(app)), "repacked-") {
			err = os.RemoveAll(filepath.Dir(app))
		}
		return errors.Join(err, target.removeSimulator(bounded))
	}
	device := Device{Name: "Kitchen-" + target.ID}
	id, err := runCommand(ctx, dir, "xcrun", "simctl", "create", device.Name, envOr("KITCHEN_SIM_DEVICE", "iPhone 17"))
	if err != nil {
		return "", cleanup, err
	}
	device.UDID = id
	if err = saveJSON(target.path("simulator.json"), device); err != nil {
		_, _ = runCommand(context.Background(), dir, "xcrun", "simctl", "delete", id)
		return "", cleanup, err
	}
	if _, err = runCommand(ctx, dir, "xcrun", "simctl", "bootstatus", id, "-b"); err != nil {
		return "", cleanup, err
	}
	role := fmt.Sprintf("Kitchen owns the booted simulator %s. Use agent-device with --udid %s --session %s for every interaction. Never create, delete, or operate other devices. Kitchen cleans up.", id, id, target.ID)
	if app != "" {
		if _, err = runCommand(ctx, dir, "xcrun", "simctl", "install", id, app); err != nil {
			return "", cleanup, err
		}
		role += " The current Expo simulator app is installed from " + app + ". Launch by bundle ID from its Info.plist. Do not rebuild."
	} else {
		if target.Config.BuildHost != "" {
			role += " Use kitchen-build --out to return a generic simulator .app from the builder. The local UDID does not exist on the builder. Install here with xcrun simctl install."
		} else {
			role += " Build and install this app for that UDID."
		}
	}
	return role, cleanup, nil
}
