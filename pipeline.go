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

type Check struct {
	name         string
	provider     Provider
	instructions string
}

const (
	testsCheck       = "tests"
	integrationCheck = "integration"
	figmaReviewCheck = "figma-review"
)

func reviewCheck(reviewer Provider) string { return "review-" + string(reviewer) }
func uiCheck(platform string) string       { return "ui-" + platform }
func isUICheck(name string) bool           { return strings.HasPrefix(name, "ui-") }
func (check Check) walksUI() bool          { return isUICheck(check.name) }
func (check Check) reviews() bool          { return strings.HasPrefix(check.name, "review-") }

const reviewInstructions = `Independently review the complete diff and surrounding code for correctness, regressions and missed acceptance criteria. Report only actionable findings with file and line references. State severity, reproducible trigger and observable impact. FAIL for a demonstrated defect, data loss or missing requirement. Separate optional polish from blockers. Do not require compatibility with private development snapshots unless explicitly required. Verify the UI coverage specified by the plan. A required journey missing from the plan is BLOCKED. Check each task's proof against its expected outcome. Challenge checks that pass without exercising the change. Trace one consequential consumer outside the diff and test the assumption it relies on. For performance inspect comparable before and after samples. Cite evidence and distinguish observations from inferences. Do not duplicate the test runner.`

const testInstructions = `Install dependencies if needed. Prefer npm ci --prefer-offline, Jest --runInBand and low parallelism on memory-constrained machines. Discover and run the relevant automated tests, build or static checks. For documentation-only work or repositories without runnable tests inspect the actual diff against acceptance criteria and run git diff --check against the base. State exactly what was and was not executed. Missing required tests or dependencies cannot be silently skipped.`

func (target Target) plannedChecks() []Check {
	var checks []Check
	reviewers := map[Provider]bool{}
	for _, task := range target.Plan.Tasks {
		reviewer := task.Agent.other()
		if task.Repo != target.Name || reviewers[reviewer] {
			continue
		}
		reviewers[reviewer] = true
		checks = append(checks, Check{reviewCheck(reviewer), reviewer, commentReviewInstructions + reviewInstructions})
	}
	checks = append(checks, Check{testsCheck, codex, testInstructions})
	flow := target.journey()
	for _, ui := range []struct{ platform, journey, tool string }{
		{"web", flow.Web, "Use an isolated Playwright browser context against a local server on a free port."},
		{"ios", flow.IOS, "Follow Kitchen simulator instructions exactly."},
		{"macos", flow.Mac, "Prefer Computer Use with a separate testing profile. If unavailable try agent-device --platform macos. Never change system privacy permissions or operate unrelated apps."},
	} {
		if strings.TrimSpace(ui.journey) != "" {
			checks = append(checks, Check{uiCheck(ui.platform), codex, ui.tool + " Actually walk this flow: " + ui.journey + ". Check each matching task expectation, including any persisted effect after reopening. Save PNG or JPEG screenshots showing the interaction and result in the specified evidence directory and cite the filenames. A build alone cannot pass. If you cannot exercise the actual UI return BLOCKED."})
		}
	}
	return checks
}
func acquireLock(ctx context.Context, name string) (*os.File, error) {
	file, err := os.OpenFile(filepath.Join(stateDir(), name+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	return waitForFlock(ctx, file, time.Second)
}

func waitForFlock(ctx context.Context, file *os.File, retry time.Duration) (*os.File, error) {
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return file, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			file.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			file.Close()
			return nil, ctx.Err()
		case <-time.After(retry):
		}
	}
}
func (target Target) runCheck(ctx context.Context, check Check) (report Report) {
	report.Status = verdictError
	defer func() {
		report.Name = check.name
		report.Repo = target.Name
		fmt.Printf("  ← %-16s %s\n", target.label()+check.name, report.Status)
	}()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(target.Config.TimeoutMinutes)*time.Minute)
	defer cancel()
	if check.name == uiCheck("macos") || check.name == uiCheck("ios") {
		deviceLock, err := acquireLock(ctx, check.name)
		if err != nil {
			report.Detail = err.Error()
			return
		}
		defer deviceLock.Close()
	}
	dir, err := target.newTree(ctx, check.name, target.Candidate)
	if err != nil {
		report.Detail = err.Error()
		return
	}
	defer target.retireCheck(dir)
	heads := target.candidateHeads()
	if err = target.placeSiblings(ctx, filepath.Dir(dir), target.Name, heads); err != nil {
		report.Detail = err.Error()
		return
	}
	defer func() {
		if err := target.verifySiblings(ctx, filepath.Dir(dir), target.Name, heads); err != nil {
			report.Status = verdictError
			report.Detail = err.Error()
		}
	}()
	if check.name == uiCheck("ios") {
		simulatorInstructions, cleanup, err := target.prepareSimulator(ctx, dir)
		if cleanup != nil {
			defer func() {
				if err := cleanup(); err != nil {
					report.Status = verdictError
					report.Detail += " Simulator cleanup: " + err.Error()
				}
			}()
		}
		if err != nil {
			report.Status = verdictBlocked
			report.Detail = err.Error()
			return
		}
		check.instructions = simulatorInstructions + " " + check.instructions
	}
	if check.name == testsCheck && target.Config.TestCommand != "" {
		log, err := target.runTestCommand(ctx, dir)
		defer func() { report.Evidence = log }()
		switch {
		case log == "":
			report.Detail = err.Error()
			return
		case err == nil:
			report.Status = verdictPass
			report.Detail = "Command exited 0. Log: " + log
		case ctx.Err() != nil:
			report.Detail = ctx.Err().Error()
		default:
			check.instructions = fmt.Sprintf("The required command %q exited unsuccessfully. Inspect %s to classify as FAIL for product defects, BLOCKED for setup problems or ERROR for tool issues. Never return PASS.", target.Config.TestCommand, log)
		}
	}
	if report.Detail == "" {
		answer, accepted := target.askCheck(ctx, dir, check, heads)
		if !accepted {
			return answer
		}
		report = answer
	}
	if err = requirePristine(ctx, dir, target.Candidate); err != nil {
		report.Status = verdictError
		report.Detail = err.Error()
	}
	return
}

func (target Target) runTestCommand(ctx context.Context, dir string) (log string, err error) {
	file, err := os.CreateTemp(target.dir, "tests-*.log")
	if err != nil {
		return "", err
	}
	defer file.Close()
	start := time.Now()
	defer func() { target.recordBuild(start, "--test", target.Name, err == nil) }()
	args := []string{"/bin/sh", "-c", target.Config.TestCommand}
	if target.Config.BuildHost == "" {
		cmd := newProcess(ctx, dir, args...)
		cmd.Stdout, cmd.Stderr = file, file
		return file.Name(), cmd.Run()
	}
	workspace, err := target.buildWorkspace(ctx, dir)
	if err != nil {
		return "", err
	}
	fmt.Fprintln(file, "Kitchen test host:", target.Config.BuildHost)
	job := buildJob{dir: dir, host: target.Config.BuildHost, workspace: &workspace, args: args, stdout: file, stderr: file}
	err = job.run(ctx)
	if err != nil {
		fmt.Fprintln(file, err)
	}
	return file.Name(), err
}

func (target Target) askCheck(ctx context.Context, dir string, check Check, heads map[string]string) (report Report, accepted bool) {
	report.Status = verdictError
	evidence, err := os.MkdirTemp(target.dir, check.name+"-evidence-")
	if err != nil {
		report.Detail = err.Error()
		return
	}
	if check.name == testsCheck {
		info, err := os.Lstat(evidence)
		if err != nil {
			report.Detail = err.Error()
			return
		}
		scratch := ""
		if target.Config.BuildHost == "" {
			scratch, err = os.MkdirTemp(target.dir, "test-build-")
			if err != nil {
				report.Detail = err.Error()
				return
			}
			check.instructions += "\nDisposable build directory: " + scratch + "\nKeep build products, exports, dependencies and caches in the disposable directory or ignored checkout paths."
		} else {
			check.instructions += "\nBuild and test only via kitchen-build from the assigned checkout. It provides a disposable remote workspace. Do not create a second local project or build in the evidence directory. Save command output with a local redirection outside the remote command."
		}
		defer func() {
			if err := cleanTestOutputs(scratch, evidence, info); err != nil {
				report.Status = verdictError
				report.Detail += " Test cleanup: " + err.Error()
			}
		}()
		check.instructions += "\nSave the commands and their actual output (including git diff --check and its exit code for documentation) in results.log at the top level of the evidence directory. A PASS requires this nonempty log. Redact secrets. The evidence directory's export, web, ios, dist, build and node_modules subdirectories are disposable and removed after the check.\n"
	}
	prompt := target.brief() + target.scopeNote(heads) + fmt.Sprintf("Inspect git diff %s..%s. Run ID %s. Evidence directory: %s\n", target.Base, target.Candidate, target.ID, evidence) + check.instructions + verdictRules
	effort := "medium"
	schema := reportSchema
	if check.reviews() {
		effort = "high"
		schema = reviewSchema
	}
	var answer Report
	if _, err = target.runAgent(ctx, Assignment{Dir: dir, Role: target.checkRole(check.name), Provider: check.provider, Effort: effort, Prompt: prompt, Schema: schema}, &answer); err != nil {
		report.Detail = err.Error()
		return
	}
	testCommandFailed := check.name == testsCheck && target.Config.TestCommand != ""
	missingScreenshot := check.walksUI() && len(screenshots(evidence)) == 0
	switch answer.Status {
	case verdictPass, verdictFail, verdictBlocked, verdictSkipped, verdictError:
	default:
		report.Detail = "unknown verdict"
		return
	}
	switch {
	case strings.TrimSpace(answer.Detail) == "":
		report.Detail = "no evidence"
	case answer.Status == verdictPass && testCommandFailed:
		report.Detail = "test command failed, refusing agent override"
	case answer.Status == verdictPass && check.name == testsCheck && !hasTestLog(evidence):
		report.Status = verdictBlocked
		report.Detail = "missing or empty results.log in " + evidence
	case answer.Status == verdictPass && missingScreenshot:
		report.Status = verdictBlocked
		report.Detail = "no screenshot produced"
	default:
		if check.reviews() {
			answer.applyCommentReview()
		}
		answer.Evidence = evidence
		return answer, true
	}
	return
}

func cleanTestOutputs(scratch, evidence string, original os.FileInfo) error {
	var failures error
	if scratch != "" {
		failures = os.RemoveAll(scratch)
	}
	info, err := os.Lstat(evidence)
	if err != nil || !info.IsDir() || !os.SameFile(original, info) {
		return errors.Join(failures, errors.New("test evidence directory changed"))
	}
	for _, name := range []string{"export", "web", "ios", "dist", "build", "node_modules"} {
		path := filepath.Join(evidence, name)
		entry, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			failures = errors.Join(failures, err)
			continue
		}
		if entry.IsDir() || entry.Mode()&os.ModeSymlink != 0 {
			failures = errors.Join(failures, os.RemoveAll(path))
		}
	}
	return failures
}

func parallel(ctx context.Context, count, limit int, work func(int)) {
	done := make(chan struct{}, count)
	slots := make(chan struct{}, limit)
	for i := 0; i < count; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
				if ctx.Err() == nil {
					work(i)
				}
			case <-ctx.Done():
			}
		}()
	}
	for i := 0; i < count; i++ {
		<-done
	}
}
func (run *Run) execute(ctx context.Context) error {
	if run.Plan == nil {
		return errors.New("no plan supplied by the Orchestrator")
	}
	if err := run.installBuildTools(); err != nil {
		return err
	}
	if err := run.retryDeletes(ctx); err != nil {
		fmt.Println("Codex cleanup pending:", err)
	}
	if err := run.checkProject(ctx); err != nil {
		return err
	}
	if run.Releasing {
		return run.publish(ctx)
	}
	if err := run.closePendingQuestions(ctx, "", "controller restarted"); err != nil {
		return err
	}
	run.restoreLayout(ctx)
	if err := run.settlePendingHandoffs(ctx, run.RetryMissing); err != nil {
		return err
	}
	if run.Plan.designOnly() {
		return run.runDesignOnly(ctx)
	}
	if !run.integrated() {
		if err := run.implementTasks(ctx); err != nil {
			return err
		}
	}
	if err := run.checkUntilPassing(ctx); err != nil {
		return err
	}
	return run.publish(ctx)
}

func (run *Run) checkpointChangedRepositories(ctx context.Context) error {
	for _, target := range run.targets() {
		if target.ReadOnly {
			continue
		}
		if err := target.checkpoint(ctx); err != nil {
			return fmt.Errorf("%s%w", target.label(), err)
		}
	}
	return nil
}

func failuresAndBlocks(results []Report) (failures []Report, blocks []string) {
	for _, report := range results {
		switch report.Status {
		case verdictPass:
		case verdictFail:
			failures = append(failures, report)
		default:
			blocks = append(blocks, fmt.Sprintf("%s %s: %s", report.label(), report.Status, report.Detail))
		}
	}
	return failures, blocks
}

func (run *Run) checkRound(ctx context.Context) ([]Report, error) {
	run.Reports = nil
	if err := run.enterPhase(phaseChecking(run.Round + 1)); err != nil {
		return nil, err
	}
	results := run.runChecks(ctx)
	run.Reports = results
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return results, saveJSON(run.path(fmt.Sprintf("checks-%d-%d.json", run.BaseUpdates, run.Round)), results)
}

func (run *Run) checkUntilPassing(ctx context.Context) error {
	for {
		if err := run.checkpointChangedRepositories(ctx); err != nil {
			return err
		}
		if err := run.confirmSharedDecisions(ctx); err != nil {
			return err
		}
		run.trimWorkers(ctx, false)
		results, err := run.checkRound(ctx)
		if err != nil {
			return err
		}
		failures, blocks := failuresAndBlocks(results)
		if len(blocks) > 0 {
			return errors.New(strings.Join(blocks, "\n"))
		}
		if len(failures) == 0 {
			baseMoved, err := run.updateBase(ctx)
			if err != nil || !baseMoved {
				return err
			}
			continue
		}
		if run.Round >= run.Config.MaxFixes {
			return errors.New(fixLimitReached)
		}
		if err := run.enterPhase(phaseFixing(run.Round + 1)); err != nil {
			return err
		}
		if err := run.repair(ctx, failures); err != nil {
			return err
		}
	}
}
