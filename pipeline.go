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

const fixLimit = "automatic fix limit reached, inspect the findings with status"

type check struct{ name, provider, role string }

func (j target) checks() []check {
	var checks []check
	seen := map[string]bool{}
	for _, t := range j.Plan.Tasks {
		if t.Repo != j.Name {
			continue
		}
		a := other(t.Agent)
		if !seen[a] {
			checks = append(checks, check{"review-" + a, a, `Independently review the complete diff and surrounding code for correctness, regressions and missed acceptance criteria. Report only actionable findings with file and line references. State severity, reproducible trigger and observable impact. FAIL for a demonstrated defect, data loss or missing requirement. Separate optional polish from blockers. Do not require compatibility with private development snapshots unless explicitly required. Verify the UI coverage specified by the plan. A required journey missing from the plan is BLOCKED. Do not duplicate the test runner.`})
			seen[a] = true
		}
	}
	checks = append(checks, check{"tests", "codex", `Install dependencies if needed. Prefer npm ci --prefer-offline, Jest --runInBand and low parallelism on memory-constrained machines. Discover and run the relevant automated tests, build or static checks. For documentation-only work or repositories without runnable tests inspect the actual diff against acceptance criteria and run git diff --check against the base. State exactly what was and was not executed. Missing required tests or dependencies cannot be silently skipped.`})
	flow := j.journey()
	for _, ui := range []struct{ n, s, tool string }{
		{"web", flow.Web, "Use an isolated Playwright browser context against a local server on a free port."},
		{"ios", flow.IOS, "Follow Kitchen simulator instructions exactly."},
		{"macos", flow.Mac, "Prefer Computer Use with a separate testing profile. If unavailable try agent-device --platform macos. Never change system privacy permissions or operate unrelated apps."},
	} {
		if strings.TrimSpace(ui.s) != "" {
			checks = append(checks, check{"ui-" + ui.n, "codex", ui.tool + " Actually walk this flow: " + ui.s + ". Save PNG or JPEG screenshots in the specified evidence directory and cite the filenames. A build alone cannot pass. If you cannot exercise the actual UI return BLOCKED."})
		}
	}
	return checks
}
func resourceLock(ctx context.Context, name string) (*os.File, error) {
	f, e := os.OpenFile(filepath.Join(root(), name+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	return takeLock(ctx, f, time.Second)
}

func takeLock(ctx context.Context, f *os.File, retry time.Duration) (*os.File, error) {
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
func (j target) verify(ctx context.Context, c check) (r Report) {
	r.Status = "ERROR"
	defer func() { r.Name = c.name; r.Repo = j.Name; fmt.Printf("  ← %-16s %s\n", j.label()+c.name, r.Status) }()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(j.Config.Minutes)*time.Minute)
	defer cancel()
	if c.name == "ui-macos" || c.name == "ui-ios" {
		f, e := resourceLock(ctx, c.name)
		if e != nil {
			r.Detail = e.Error()
			return
		}
		defer f.Close()
	}
	dir, e := j.tree(ctx, c.name, j.Candidate)
	if e != nil {
		r.Detail = e.Error()
		return
	}
	defer j.releaseCheck(dir)
	heads := j.revisions()
	if e = j.assemble(ctx, filepath.Dir(dir), j.Name, heads); e != nil {
		r.Detail = e.Error()
		return
	}
	defer func() {
		if e := j.verifyGroup(ctx, filepath.Dir(dir), j.Name, heads); e != nil {
			r.Status = "ERROR"
			r.Detail = e.Error()
		}
	}()
	if c.name == "ui-ios" {
		role, cleanup, e := j.ios(ctx, dir)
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
		c.role = role + " " + c.role
	}
	if c.name == "tests" && j.Config.Test != "" {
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
			c.role = fmt.Sprintf("The required command %q exited unsuccessfully. Inspect %s to classify as FAIL for product defects, BLOCKED for setup problems or ERROR for tool issues. Never return PASS.", j.Config.Test, log)
		}
	}
	if r.Detail == "" {
		answer, accepted := j.askCheck(ctx, dir, c, heads)
		if !accepted {
			return answer
		}
		r = answer
	}
	if e = pristine(ctx, dir, j.Candidate); e != nil {
		r.Status = "ERROR"
		r.Detail = e.Error()
	}
	return
}

func (j target) runTestCommand(ctx context.Context, dir string) (log string, err error) {
	f, err := os.CreateTemp(j.dir, "tests-*.log")
	if err != nil {
		return "", err
	}
	defer f.Close()
	cmd := process(ctx, dir, "/bin/sh", "-c", j.Config.Test)
	cmd.Stdout = f
	cmd.Stderr = f
	return f.Name(), cmd.Run()
}

func (j target) askCheck(ctx context.Context, dir string, c check, heads map[string]string) (r Report, accepted bool) {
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
		c.role += "\nDisposable build directory: " + scratch + "\nKeep build products, exports, dependencies and caches in the disposable directory or ignored checkout paths. Save logs, screenshots and diagnostics at the top level of the evidence directory. Its export, web, ios, dist, build and node_modules subdirectories are reserved for disposable builds and removed after the check.\n"
	}
	prompt := j.brief() + j.scope(heads) + fmt.Sprintf("Inspect git diff %s..%s. Run ID %s. Evidence directory: %s\n", j.Base, j.Candidate, j.ID, evidence) + c.role + verdict
	effort := "medium"
	if strings.HasPrefix(c.name, "review-") {
		effort = "high"
	}
	var answer Report
	if e = j.agent(ctx, dir, j.checkName(c.name), c.provider, effort, prompt, reportSchema, &answer); e != nil {
		r.Detail = e.Error()
		return
	}
	testCommandFailed := c.name == "tests" && j.Config.Test != ""
	missingScreenshot := strings.HasPrefix(c.name, "ui-") && len(pictures(evidence)) == 0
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
func (j *Job) run(ctx context.Context) error {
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
	if err := j.resolvePending(ctx, "", "controller restarted"); err != nil {
		return err
	}
	j.restoreLayout(ctx)
	if err := j.reconcile(ctx, j.RetryMissing); err != nil {
		return err
	}
	if j.Plan.designOnly() {
		return j.runDesign(ctx)
	}
	if !j.ready() {
		if e := j.build(ctx); e != nil {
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
		if e := j.syncDecisions(ctx); e != nil {
			return e
		}
		j.trimWorkers(ctx, false)
		j.Reports = nil
		if e := j.mark(fmt.Sprintf("checking #%d", j.Round+1)); e != nil {
			return e
		}
		results := j.inspect(ctx)
		j.Reports = results
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if e := save(j.path(fmt.Sprintf("checks-%d-%d.json", j.Refreshes, j.Round)), results); e != nil {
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
				blocks = append(blocks, r.display()+" "+r.Status+": "+r.Detail)
			}
		}
		if len(blocks) > 0 {
			return errors.New(strings.Join(blocks, "\n"))
		}
		if len(failures) == 0 {
			changed, e := j.refresh(ctx)
			if e != nil {
				return e
			}
			if changed {
				continue
			}
			break
		}
		if j.Round >= j.Config.Fixes {
			return errors.New(fixLimit)
		}
		if e := j.mark(fmt.Sprintf("fixing #%d", j.Round+1)); e != nil {
			return e
		}
		if e := j.repair(ctx, failures); e != nil {
			return e
		}
	}
	return j.publish(ctx)
}
