package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const fixLimitReached = "automatic fix limit reached, inspect the findings with status"

type Check struct{ name, provider, instructions string }

func (j Target) plannedChecks() []Check {
	var checks []Check
	seen := map[string]bool{}
	for _, t := range j.Plan.Tasks {
		if t.Repo != j.Name {
			continue
		}
		a := otherProvider(t.Agent)
		if !seen[a] {
			checks = append(checks, Check{"review-" + a, a, `Independently review the complete diff and surrounding code for correctness, regressions and missed acceptance criteria. Report only actionable findings with file and line references. State severity, reproducible trigger and observable impact. FAIL for a demonstrated defect, data loss or missing requirement. Separate optional polish from blockers. Do not require compatibility with private development snapshots unless explicitly required. Verify the UI coverage specified by the plan. A required journey missing from the plan is BLOCKED. Do not duplicate the test runner.`})
			seen[a] = true
		}
	}
	checks = append(checks, Check{"tests", "codex", `Install dependencies if needed. Prefer npm ci --prefer-offline, Jest --runInBand and low parallelism on memory-constrained machines. Discover and run the relevant automated tests, build or static checks. For documentation-only work or repositories without runnable tests inspect the actual diff against acceptance criteria and run git diff --check against the base. State exactly what was and was not executed. Missing required tests or dependencies cannot be silently skipped.`})
	flow := j.journey()
	for _, ui := range []struct{ n, s, tool string }{
		{"web", flow.Web, "Use an isolated Playwright browser context against a local server on a free port."},
		{"ios", flow.IOS, "Follow Kitchen simulator instructions exactly."},
		{"macos", flow.Mac, "Prefer Computer Use with a separate testing profile. If unavailable try agent-device --platform macos. Never change system privacy permissions or operate unrelated apps."},
	} {
		if strings.TrimSpace(ui.s) != "" {
			checks = append(checks, Check{"ui-" + ui.n, "codex", ui.tool + " Actually walk this flow: " + ui.s + ". Save PNG or JPEG screenshots in the specified evidence directory and cite the filenames. A build alone cannot pass. If you cannot exercise the actual UI return BLOCKED."})
		}
	}
	return checks
}
func acquireLock(ctx context.Context, name string) (*os.File, error) {
	f, e := os.OpenFile(filepath.Join(stateDir(), name+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	return waitForFlock(ctx, f, time.Second)
}

func waitForFlock(ctx context.Context, f *os.File, retry time.Duration) (*os.File, error) {
	for {
		e := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if e == nil {
			return f, nil
		}
		if !errors.Is(e, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, e
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(retry):
		}
	}
}
func (j Target) runCheck(ctx context.Context, c Check) (r Report) {
	r.Status = "ERROR"
	defer func() { r.Name = c.name; r.Repo = j.Name; fmt.Printf("  ← %-16s %s\n", j.label()+c.name, r.Status) }()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(j.Config.TimeoutMinutes)*time.Minute)
	defer cancel()
	if c.name == "ui-macos" || c.name == "ui-ios" {
		f, e := acquireLock(ctx, c.name)
		if e != nil {
			r.Detail = e.Error()
			return
		}
		defer f.Close()
	}
	dir, e := j.newTree(ctx, c.name, j.Candidate)
	if e != nil {
		r.Detail = e.Error()
		return
	}
	defer j.retireCheck(dir)
	heads := j.candidateHeads()
	if e = j.placeSiblings(ctx, filepath.Dir(dir), j.Name, heads); e != nil {
		r.Detail = e.Error()
		return
	}
	defer func() {
		if e := j.verifySiblings(ctx, filepath.Dir(dir), j.Name, heads); e != nil {
			r.Status = "ERROR"
			r.Detail = e.Error()
		}
	}()
	if c.name == "ui-ios" {
		role, cleanup, e := j.prepareSimulator(ctx, dir)
		if cleanup != nil {
			defer func() {
				if err := cleanup(); err != nil {
					r.Status = "ERROR"
					r.Detail += " Simulator cleanup: " + err.Error()
				}
			}()
		}
		if e != nil {
			r.Status = "BLOCKED"
			r.Detail = e.Error()
			return
		}
		c.instructions = role + " " + c.instructions
	}
	if c.name == "tests" && j.Config.TestCommand != "" {
		log, e := j.runTestCommand(ctx, dir)
		switch {
		case log == "":
			r.Detail = e.Error()
			return
		case e == nil:
			r.Status = "PASS"
			r.Detail = "Command exited 0. Log: " + log
		case ctx.Err() != nil:
			r.Detail = ctx.Err().Error()
		default:
			c.instructions = fmt.Sprintf("The required command %q exited unsuccessfully. Inspect %s to classify as FAIL for product defects, BLOCKED for setup problems or ERROR for tool issues. Never return PASS.", j.Config.TestCommand, log)
		}
	}
	if r.Detail == "" {
		answer, accepted := j.askCheck(ctx, dir, c, heads)
		if !accepted {
			return answer
		}
		r = answer
	}
	if e = requirePristine(ctx, dir, j.Candidate); e != nil {
		r.Status = "ERROR"
		r.Detail = e.Error()
	}
	return
}

func (j Target) runTestCommand(ctx context.Context, dir string) (log string, err error) {
	f, err := os.CreateTemp(j.dir, "tests-*.log")
	if err != nil {
		return "", err
	}
	defer f.Close()
	cmd := newProcess(ctx, dir, "/bin/sh", "-c", j.Config.TestCommand)
	cmd.Stdout = f
	cmd.Stderr = f
	return f.Name(), cmd.Run()
}

func (j Target) askCheck(ctx context.Context, dir string, c Check, heads map[string]string) (r Report, accepted bool) {
	r.Status = "ERROR"
	evidence, e := os.MkdirTemp(j.dir, c.name+"-evidence-")
	if e != nil {
		r.Detail = e.Error()
		return
	}
	if c.name == "tests" {
		scratch, err := os.MkdirTemp(j.dir, "test-build-")
		if err != nil {
			r.Detail = err.Error()
			return
		}
		info, err := os.Lstat(evidence)
		if err != nil {
			r.Detail = err.Error()
			return
		}
		defer func() {
			if err := cleanTestOutputs(scratch, evidence, info); err != nil {
				r.Status = "ERROR"
				r.Detail += " Test cleanup: " + err.Error()
			}
		}()
		c.instructions += "\nDisposable build directory: " + scratch + "\nKeep build products, exports, dependencies and caches in the disposable directory or ignored checkout paths. Save logs, screenshots and diagnostics at the top level of the evidence directory. Its export, web, ios, dist, build and node_modules subdirectories are reserved for disposable builds and removed after the check.\n"
	}
	prompt := j.brief() + j.scopeNote(heads) + fmt.Sprintf("Inspect git diff %s..%s. Run ID %s. Evidence directory: %s\n", j.Base, j.Candidate, j.ID, evidence) + c.instructions + verdictRules
	effort := "medium"
	if strings.HasPrefix(c.name, "review-") {
		effort = "high"
	}
	var answer Report
	if e = j.runAgent(ctx, dir, j.checkRole(c.name), c.provider, effort, prompt, reportSchema, &answer); e != nil {
		r.Detail = e.Error()
		return
	}
	testCommandFailed := c.name == "tests" && j.Config.TestCommand != ""
	missingScreenshot := strings.HasPrefix(c.name, "ui-") && len(screenshots(evidence)) == 0
	switch answer.Status {
	case "PASS", "FAIL", "BLOCKED", "SKIPPED", "ERROR":
	default:
		r.Detail = "unknown verdict"
		return
	}
	switch {
	case strings.TrimSpace(answer.Detail) == "":
		r.Detail = "no evidence"
	case answer.Status == "PASS" && testCommandFailed:
		r.Detail = "test command failed, refusing agent override"
	case answer.Status == "PASS" && missingScreenshot:
		r.Status = "BLOCKED"
		r.Detail = "no screenshot produced"
	default:
		answer.Evidence = evidence
		return answer, true
	}
	return
}

func cleanTestOutputs(scratch, evidence string, original os.FileInfo) error {
	err := os.RemoveAll(scratch)
	info, e := os.Lstat(evidence)
	if e != nil || !info.IsDir() || !os.SameFile(original, info) {
		return errors.Join(err, errors.New("test evidence directory changed"))
	}
	for _, name := range []string{"export", "web", "ios", "dist", "build", "node_modules"} {
		path := filepath.Join(evidence, name)
		entry, e := os.Lstat(path)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			err = errors.Join(err, e)
			continue
		}
		if entry.IsDir() || entry.Mode()&os.ModeSymlink != 0 {
			err = errors.Join(err, os.RemoveAll(path))
		}
	}
	return err
}

func parallel(ctx context.Context, n, limit int, job func(int)) {
	done := make(chan struct{}, n)
	slots := make(chan struct{}, limit)
	for i := 0; i < n; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
				if ctx.Err() == nil {
					job(i)
				}
			case <-ctx.Done():
			}
		}()
	}
	for i := 0; i < n; i++ {
		<-done
	}
}
func (j *Run) execute(ctx context.Context) error {
	if j.Plan == nil {
		return errors.New("no plan supplied by the Orchestrator")
	}
	if err := j.retryDeletes(ctx); err != nil {
		fmt.Println("Codex cleanup pending:", err)
	}
	if err := j.checkProject(ctx); err != nil {
		return err
	}
	if j.Releasing {
		return j.publish(ctx)
	}
	if err := j.closePendingQuestions(ctx, "", "controller restarted"); err != nil {
		return err
	}
	j.restoreLayout(ctx)
	if err := j.settlePendingHandoffs(ctx, j.RetryMissing); err != nil {
		return err
	}
	if j.Plan.designOnly() {
		return j.runDesignOnly(ctx)
	}
	if !j.integrated() {
		if e := j.implementTasks(ctx); e != nil {
			return e
		}
	}
	for {
		for _, r := range j.targets() {
			if !r.ReadOnly {
				if e := r.checkpoint(ctx); e != nil {
					return fmt.Errorf("%s%w", r.label(), e)
				}
			}
		}
		if e := j.confirmSharedDecisions(ctx); e != nil {
			return e
		}
		j.trimWorkers(ctx, false)
		j.Reports = nil
		if e := j.enterPhase(fmt.Sprintf("checking #%d", j.Round+1)); e != nil {
			return e
		}
		results := j.runChecks(ctx)
		j.Reports = results
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if e := saveJSON(j.path(fmt.Sprintf("checks-%d-%d.json", j.BaseUpdates, j.Round)), results); e != nil {
			return e
		}
		var failures []Report
		var blocks []string
		for _, r := range results {
			switch r.Status {
			case "PASS":
			case "FAIL":
				failures = append(failures, r)
			default:
				blocks = append(blocks, r.label()+" "+r.Status+": "+r.Detail)
			}
		}
		if len(blocks) > 0 {
			return errors.New(strings.Join(blocks, "\n"))
		}
		if len(failures) == 0 {
			changed, e := j.updateBase(ctx)
			if e != nil {
				return e
			}
			if changed {
				continue
			}
			break
		}
		if j.Round >= j.Config.MaxFixes {
			return errors.New(fixLimitReached)
		}
		if e := j.enterPhase(fmt.Sprintf("fixing #%d", j.Round+1)); e != nil {
			return e
		}
		if e := j.repair(ctx, failures); e != nil {
			return e
		}
	}
	return j.publish(ctx)
}
