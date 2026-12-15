package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
)

var frameIDPattern = regexp.MustCompile(`^[0-9]+:[0-9]+$`)
var figmaFilePattern = regexp.MustCompile(`https://(?:www\.)?figma\.com/(?:design|file)/([A-Za-z0-9_-]+)`)

type Design struct {
	Status Verdict  `json:"status"`
	URL    string   `json:"url"`
	Detail string   `json:"detail"`
	Frames []string `json:"frames"`
}

const designSchema = `{"type":"object","additionalProperties":false,"required":["status","url","detail","frames"],"properties":{"status":{"type":"string","enum":["PASS","BLOCKED","ERROR"]},"url":{"type":"string"},"detail":{"type":"string"},"frames":{"type":"array","items":{"type":"string"}}}}`

func (run *Run) readDesign() (Design, error) {
	var design Design
	data, err := os.ReadFile(run.path("figma.json"))
	if err != nil {
		return design, err
	}
	if err = decodeStrict(data, &design); err != nil {
		return design, err
	}
	return design, run.validateDesign(design)
}

func (run *Run) validateDesign(design Design) error {
	if err := design.validate(); err != nil {
		return err
	}
	if run.Plan.designOnly() {
		if target := figmaFilePattern.FindStringSubmatch(run.Plan.Design); target != nil && target[1] != design.fileKey() {
			return errors.New("Designer returned a different Figma file than the one in the brief")
		}
	}
	return nil
}

func (design Design) validate() error {
	parsed, err := url.Parse(design.URL)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil || (parsed.Host != "www.figma.com" && parsed.Host != "figma.com") || (!strings.HasPrefix(parsed.Path, "/design/") && !strings.HasPrefix(parsed.Path, "/file/")) || design.fileKey() == "" || design.Status != verdictPass || len(design.Frames) == 0 || strings.TrimSpace(design.Detail) == "" {
		return errors.New("invalid Figma URL, frames or specification")
	}
	for _, frame := range design.Frames {
		if !frameIDPattern.MatchString(frame) {
			return errors.New("invalid Figma frame ID, expected a node ID like 12:34")
		}
	}
	return nil
}

func (design Design) fileKey() string {
	parsed, err := url.Parse(design.URL)
	if err != nil {
		return ""
	}
	parts := strings.Split(parsed.Path, "/")
	if len(parts) < 3 || parts[2] == "." || parts[2] == ".." {
		return ""
	}
	return parts[2]
}

func (run *Run) runDesignOnly(ctx context.Context) error {
	if _, err := run.readDesign(); os.IsNotExist(err) {
		if err = run.enterPhase(phaseDesigning); err != nil {
			return err
		}
		if err = run.requestDesign(ctx, false); err != nil {
			return err
		}
	} else if err != nil {
		return fmt.Errorf("cannot reuse saved Figma handoff: %w", err)
	}
	if err := run.confirmSharedDecisions(ctx); err != nil {
		return err
	}
	run.trimWorkers(ctx, true)
	return ctx.Err()
}

func (run *Run) designDir() string { return run.path("trees/designer") }

func (run *Run) requestDesign(ctx context.Context, recheck bool) error {
	var previous Design
	var dir, base string
	var err error
	if recheck {
		previous, err = run.readDesign()
		if err != nil {
			return err
		}
	}
	prompt := run.brief() + `
You are the Figma Designer. Use the installed Figma plugin. Work only within the brief and preserve unrelated work. Do not edit code. Check fresh renders against the acceptance criteria. Return the actual file URL, top-level frame node IDs in 12:34 format and a verified specification in detail. If access, tools or renders are missing, return BLOCKED with empty URL and frames and explain why.`
	if run.Plan.designOnly() {
		dir = run.designDir()
		err = os.MkdirAll(dir, 0700)
		prompt += `
This is a Figma-only run in an isolated directory with no checkout. Inspect existing work before editing and avoid duplicating earlier changes. The first Figma file link in the design brief is the destination. Never substitute another file if it is inaccessible. Create a file only for a new design without a destination. For an edit with an unclear destination, ask Chef. Change only the requested nodes. Do not modify code, documentation or Git, or run app checks. Summarize the changes and how you verified them.`
	} else {
		target := run.designTarget()
		base = target.Base
		if recheck {
			base = target.Candidate
		}
		dir, err = target.workerTree(ctx, designerRole, base)
		if !recheck {
			prompt += `
Use the specified file when provided, otherwise create a new design file. Use editable frames, components, variants, color and type styles, auto layout and appropriate themes. Show the specified web and mobile states and transitions. Include spacing, typography, colors, interaction and motion in the developer specification.`
		}
	}
	if err != nil {
		return err
	}
	if recheck {
		prompt += `
Recheck the existing handoff against the shared decisions. Inspect the existing frames and update only the affected design in the same file if needed. Never create another file. Return the same file URL, complete frame IDs and a refreshed specification describing the change or why none was needed.`
	}
	var design Design
	applied, err := run.runAgent(ctx, Assignment{Dir: dir, Role: designerRole, Provider: claude, Effort: "high", Prompt: prompt, Schema: designSchema}, &design)
	if err != nil {
		return err
	}
	return run.saveDesign(ctx, dir, base, previous, design, applied)
}

func (run *Run) saveDesign(ctx context.Context, dir, base string, previous, design Design, applied []string) error {
	if design.Status != verdictPass {
		return fmt.Errorf("Figma %s: %s", design.Status, design.Detail)
	}
	if run.Plan.designOnly() {
		if dir != run.designDir() {
			return errors.New("unexpected Figma workspace")
		}
	} else if err := requirePristine(ctx, dir, base); err != nil {
		return err
	}
	if err := run.validateDesign(design); err != nil {
		return err
	}
	if previous.URL != "" && previous.fileKey() != design.fileKey() {
		return errors.New("designer changed Figma file during decision recheck")
	}
	if err := saveJSON(run.path("figma.json"), design); err != nil {
		return err
	}
	fmt.Println("  Figma ·", design.URL)
	return run.acknowledge(ctx, designerRole, applied)
}

type Completion struct {
	index int
	sha   string
	err   error
}

func (run *Run) implementTasks(ctx context.Context) error {
	if err := run.enterPhase(phaseImplementing); err != nil {
		return err
	}
	run.workerSlots = make(chan struct{}, run.Config.MaxParallel)
	defer func() { run.workerSlots = nil }()
	done := make(chan Completion, len(run.TaskCommits)+1)
	start := func(index int, work func() (string, error)) {
		go func() {
			select {
			case <-ctx.Done():
				done <- Completion{index, "", ctx.Err()}
			case run.workerSlots <- struct{}{}:
				var sha string
				err := ctx.Err()
				if err == nil {
					sha, err = work()
				}
				<-run.workerSlots
				done <- Completion{index, sha, err}
			}
		}()
	}
	started := map[int]bool{}
	_, designErr := run.readDesign()
	ready := run.Plan.Design == "" || designErr == nil
	active := 0
	var errs []error
	for {
		if !ready && !started[-1] && ctx.Err() == nil {
			started[-1] = true
			active++
			start(-1, func() (string, error) { return "", run.requestDesign(ctx, false) })
		}
		for i, task := range run.Plan.Tasks {
			if ctx.Err() != nil {
				break
			}
			if started[i] || run.TaskCommits[i] != "" || task.NeedsDesign && !ready {
				continue
			}
			waiting := false
			for _, dependency := range task.After {
				if run.TaskCommits[dependency-1] == "" {
					waiting = true
					break
				}
			}
			if waiting {
				continue
			}
			inputs := run.taskInputs(i)
			started[i] = true
			active++
			start(i, func() (string, error) { return run.target(task.Repo).executeTask(ctx, i, task, inputs) })
		}
		if active == 0 {
			break
		}
		completed := <-done
		active--
		if completed.err != nil {
			errs = append(errs, completed.err)
			continue
		}
		if completed.index < 0 {
			ready = true
		} else {
			if err := run.pinTask(ctx, completed.index, completed.sha); err != nil {
				errs = append(errs, err)
				continue
			}
			run.TaskCommits[completed.index] = completed.sha
		}
		if err := saveJSON(run.path("run.json"), run); err != nil {
			errs = append(errs, err)
		}
		run.trimWorkers(ctx, false)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for _, sha := range run.TaskCommits {
		if sha == "" {
			return errors.New("dependency incomplete")
		}
	}
	if err := run.enterPhase(phaseIntegrating); err != nil {
		return err
	}
	return run.integrate(ctx)
}

func (target Target) executeTask(ctx context.Context, i int, task Task, inputs map[string][]string) (string, error) {
	base, err := target.mergeCommits(ctx, inputs[target.Name])
	if err != nil {
		return "", err
	}
	heads, err := target.siblingHeads(ctx, inputs)
	if err != nil {
		return "", err
	}
	name := workerRole(i)
	dir, err := target.workerTree(ctx, name, base)
	if err != nil {
		return "", err
	}
	ids, err := target.implementBesideSiblings(ctx, dir, name, task.Agent, fmt.Sprintf("Implement only task %d: %s", i+1, task.Task), heads)
	if err != nil {
		return "", err
	}
	sha, err := commitWork(ctx, dir, base, fmt.Sprintf("%s (task %d)", target.Plan.Title, i+1))
	if err != nil {
		return "", err
	}
	return sha, target.acknowledge(ctx, name, ids)
}
