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

var frameID = regexp.MustCompile(`^[0-9]+:[0-9]+$`)
var figmaTarget = regexp.MustCompile(`https://(?:www\.)?figma\.com/(?:design|file)/([A-Za-z0-9_-]+)`)

type design struct {
	Acknowledged []string `json:"acknowledged,omitempty"`
	Status       string   `json:"status"`
	URL          string   `json:"url"`
	Detail       string   `json:"detail"`
	Frames       []string `json:"frames"`
}

const designSchema = `{"type":"object","additionalProperties":false,"required":["status","url","detail","frames"],"properties":{"status":{"type":"string","enum":["PASS","BLOCKED","ERROR"]},"url":{"type":"string"},"detail":{"type":"string"},"frames":{"type":"array","items":{"type":"string"}}}}`

func (j *Job) readDesign() (design, error) {
	var d design
	b, e := os.ReadFile(j.path("figma.json"))
	if e != nil {
		return d, e
	}
	if e = decode(b, &d); e != nil {
		return d, e
	}
	return d, j.validateDesign(d)
}

func (j *Job) validateDesign(d design) error {
	if e := d.validate(); e != nil {
		return e
	}
	if j.Plan.designOnly() {
		if target := figmaTarget.FindStringSubmatch(j.Plan.Design); target != nil && target[1] != d.fileKey() {
			return errors.New("Designer returned a different Figma file than the one in the brief")
		}
	}
	return nil
}

func (d design) validate() error {
	u, e := url.Parse(d.URL)
	if e != nil || u.Scheme != "https" || u.User != nil || (u.Host != "www.figma.com" && u.Host != "figma.com") || (!strings.HasPrefix(u.Path, "/design/") && !strings.HasPrefix(u.Path, "/file/")) || d.fileKey() == "" || d.Status != "PASS" || len(d.Frames) == 0 || strings.TrimSpace(d.Detail) == "" {
		return errors.New("invalid Figma URL, frames or specification")
	}
	for _, frame := range d.Frames {
		if !frameID.MatchString(frame) {
			return errors.New("invalid Figma frame ID, expected a node ID like 12:34")
		}
	}
	return nil
}

func (d design) fileKey() string {
	u, e := url.Parse(d.URL)
	if e != nil {
		return ""
	}
	parts := strings.Split(u.Path, "/")
	if len(parts) < 3 || parts[2] == "." || parts[2] == ".." {
		return ""
	}
	return parts[2]
}

func (j *Job) runDesign(ctx context.Context) error {
	if _, e := j.readDesign(); os.IsNotExist(e) {
		if e = j.mark("designing"); e != nil {
			return e
		}
		if e = j.design(ctx, false); e != nil {
			return e
		}
	} else if e != nil {
		return fmt.Errorf("cannot reuse saved Figma handoff: %w", e)
	}
	if e := j.syncDecisions(ctx); e != nil {
		return e
	}
	j.trimWorkers(ctx, true)
	return ctx.Err()
}

func (j *Job) designDir() string { return j.path("trees/designer") }

func (j *Job) design(ctx context.Context, recheck bool) error {
	var previous design
	var dir, base string
	var e error
	if recheck {
		previous, e = j.readDesign()
		if e != nil {
			return e
		}
	}
	prompt := j.brief() + `
You are the Figma Designer. Use the installed Figma plugin. Work only within the brief and preserve unrelated work. Do not edit code. Check fresh renders against the acceptance criteria. Return the actual file URL, top-level frame node IDs in 12:34 format and a verified specification in detail. If access, tools or renders are missing, return BLOCKED with empty URL and frames and explain why.`
	if j.Plan.designOnly() {
		dir = j.designDir()
		e = os.MkdirAll(dir, 0700)
		prompt += `
This is a Figma-only run in an isolated directory with no checkout. Inspect existing work before editing and avoid duplicating earlier changes. The first Figma file link in the design brief is the destination. Never substitute another file if it is inaccessible. Create a file only for a new design without a destination. For an edit with an unclear destination, ask Chef. Change only the requested nodes. Do not modify code, documentation or Git, or run app checks. Summarize the changes and how you verified them.`
	} else {
		r := j.designer()
		base = r.Base
		if recheck {
			base = r.Candidate
		}
		dir, e = r.taskTree(ctx, "designer", base)
		if !recheck {
			prompt += `
Use the specified file when provided, otherwise create a new design file. Use editable frames, components, variants, color and type styles, auto layout and appropriate themes. Show the specified web and mobile states and transitions. Include spacing, typography, colors, interaction and motion in the developer specification.`
		}
	}
	if e != nil {
		return e
	}
	if recheck {
		prompt += `
Recheck the existing handoff against the shared decisions. Inspect the existing frames and update only the affected design in the same file if needed. Never create another file. Return the same file URL, complete frame IDs and a refreshed specification describing the change or why none was needed.`
	}
	var d design
	if e = j.agent(ctx, dir, "designer", "claude", "high", prompt, designSchema, &d); e != nil {
		return e
	}
	return j.saveDesign(ctx, dir, base, previous, d)
}

func (j *Job) saveDesign(ctx context.Context, dir, base string, previous, d design) error {
	if d.Status != "PASS" {
		return fmt.Errorf("Figma %s: %s", d.Status, d.Detail)
	}
	if j.Plan.designOnly() {
		if dir != j.designDir() {
			return errors.New("unexpected Figma workspace")
		}
	} else if e := pristine(ctx, dir, base); e != nil {
		return e
	}
	if e := j.validateDesign(d); e != nil {
		return e
	}
	if previous.URL != "" && previous.fileKey() != d.fileKey() {
		return errors.New("designer changed Figma file during decision recheck")
	}
	ids := d.Acknowledged
	d.Acknowledged = nil
	if e := save(j.path("figma.json"), d); e != nil {
		return e
	}
	fmt.Println("  Figma ·", d.URL)
	return j.acknowledge(ctx, "designer", ids)
}

type completion struct {
	index int
	sha   string
	err   error
}

func (j *Job) build(ctx context.Context) error {
	if e := j.mark("implementing"); e != nil {
		return e
	}
	j.slots = make(chan struct{}, j.Config.Jobs)
	defer func() { j.slots = nil }()
	done := make(chan completion, len(j.Tasks)+1)
	start := func(index int, fn func() (string, error)) {
		go func() {
			select {
			case <-ctx.Done():
				done <- completion{index, "", ctx.Err()}
			case j.slots <- struct{}{}:
				var sha string
				e := ctx.Err()
				if e == nil {
					sha, e = fn()
				}
				<-j.slots
				done <- completion{index, sha, e}
			}
		}()
	}
	started := map[int]bool{}
	_, de := j.readDesign()
	ready := j.Plan.Design == "" || de == nil
	active := 0
	var errs []error
	for {
		if !ready && !started[-1] && ctx.Err() == nil {
			started[-1] = true
			active++
			start(-1, func() (string, error) { return "", j.design(ctx, false) })
		}
		for i, t := range j.Plan.Tasks {
			if ctx.Err() != nil {
				break
			}
			if started[i] || j.Tasks[i] != "" || t.NeedsDesign && !ready {
				continue
			}
			waiting := false
			for _, n := range t.After {
				if j.Tasks[n-1] == "" {
					waiting = true
					break
				}
			}
			if waiting {
				continue
			}
			inputs := j.inputs(i)
			started[i] = true
			active++
			start(i, func() (string, error) { return j.target(t.Repo).executeTask(ctx, i, t, inputs) })
		}
		if active == 0 {
			break
		}
		r := <-done
		active--
		if r.err != nil {
			errs = append(errs, r.err)
			continue
		}
		if r.index < 0 {
			ready = true
		} else {
			if err := j.pinTask(ctx, r.index, r.sha); err != nil {
				errs = append(errs, err)
				continue
			}
			j.Tasks[r.index] = r.sha
		}
		if e := save(j.path("run.json"), j); e != nil {
			errs = append(errs, e)
		}
		j.trimWorkers(ctx, false)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if e := errors.Join(errs...); e != nil {
		return e
	}
	for _, sha := range j.Tasks {
		if sha == "" {
			return errors.New("dependency incomplete")
		}
	}
	if e := j.mark("integrating"); e != nil {
		return e
	}
	return j.integrate(ctx)
}

func (j target) executeTask(ctx context.Context, i int, t Task, inputs map[string][]string) (string, error) {
	base, e := j.combine(ctx, inputs[j.Name])
	if e != nil {
		return "", e
	}
	heads, e := j.prerequisites(ctx, inputs)
	if e != nil {
		return "", e
	}
	name := workerName(i)
	dir, e := j.taskTree(ctx, name, base)
	if e != nil {
		return "", e
	}
	ids, e := j.work(ctx, dir, name, t.Agent, fmt.Sprintf("Implement only task %d: %s", i+1, t.Task), heads)
	if e != nil {
		return "", e
	}
	sha, e := record(ctx, dir, base, fmt.Sprintf("%s (task %d)", j.Plan.Title, i+1))
	if e != nil {
		return "", e
	}
	return sha, j.acknowledge(ctx, name, ids)
}
