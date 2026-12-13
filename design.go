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
	return d, d.validate()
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

func (j *Job) design(ctx context.Context) error {
	base := j.Base
	var previous design
	if j.Candidate != "" {
		var e error
		previous, e = j.readDesign()
		if e != nil {
			return e
		}
		base = j.Candidate
	}
	dir, e := j.taskTree(ctx, "designer", base)
	if e != nil {
		return e
	}
	var d design
	prompt := j.brief() + `
You are the Figma Designer. Use the installed Figma plugin's design creation tools, not a local mock. This task authorizes Figma work within the brief only. Use the specified file when provided, otherwise create a new design file. Preserve unrelated work. Use editable frames, components, variants, color and type styles, auto layout and appropriate themes. Show the specified web and mobile states and transitions. Check the rendered frames before handoff. Return the actual file URL, top-level frame node IDs in 12:34 format and detailed developer specification with spacing, typography, colors, interaction and motion. If access or tools are missing return BLOCKED with empty URL/frames and reason. Do not edit code.`
	if previous.URL != "" {
		prompt = j.brief() + "\nYou are the Figma Designer. Recheck the existing handoff against the shared decisions. Inspect the existing frames with the Figma plugin and update only the affected design in the same file if needed. Never create another file. Return the same file URL, complete frame IDs and a refreshed specification describing the change or why none was needed. Do not edit code."
	}
	if e = j.agent(ctx, dir, "designer", "claude", "high", prompt, designSchema, &d); e != nil {
		return e
	}
	if d.Status != "PASS" {
		return fmt.Errorf("Figma %s: %s", d.Status, d.Detail)
	}
	if e = pristine(ctx, dir, base); e != nil {
		return e
	}
	if e = d.validate(); e != nil {
		return e
	}
	if previous.URL != "" && previous.fileKey() != d.fileKey() {
		return errors.New("designer changed Figma file during decision recheck")
	}
	ids := d.Acknowledged
	d.Acknowledged = nil
	if e = save(j.path("figma.json"), d); e != nil {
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

// The coordinator alone mutates the checkpoint. Only tasks whose inputs
// are ready consume a slot. Index -1 represents the independent design job.
func (j *Job) build(ctx context.Context) error {
	if e := j.mark("implementing"); e != nil {
		return e
	}
	// Schedule ready tasks even when all permits are in use. A worker
	// waiting on Chef lends its permit to the next independent task.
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
			start(-1, func() (string, error) { return "", j.design(ctx) })
		}
		for i, t := range j.Plan.Tasks {
			if ctx.Err() != nil {
				break
			}
			if started[i] || j.Tasks[i] != "" || t.NeedsDesign && !ready {
				continue
			}
			var inputs []string
			for _, n := range t.After {
				if j.Tasks[n-1] != "" {
					inputs = append(inputs, j.Tasks[n-1])
				}
			}
			if len(inputs) != len(t.After) {
				continue
			}
			started[i] = true
			active++
			start(i, func() (string, error) { return j.executeTask(ctx, i, t, inputs) })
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
	sha, e := j.combine(ctx, j.Tasks)
	if e != nil {
		return e
	}
	j.Candidate = sha
	return nil
}

func (j *Job) executeTask(ctx context.Context, i int, t Task, inputs []string) (string, error) {
	base, e := j.combine(ctx, inputs)
	if e != nil {
		return "", e
	}
	name := fmt.Sprintf("worker-%d", i+1)
	dir, e := j.taskTree(ctx, name, base)
	if e != nil {
		return "", e
	}
	ids, e := j.implement(ctx, dir, name, t.Agent, fmt.Sprintf("Implement only task %d: %s", i+1, t.Task))
	if e != nil {
		return "", e
	}
	sha, e := record(ctx, dir, base, fmt.Sprintf("%s (task %d)", j.Plan.Title, i+1))
	if e != nil {
		return "", e
	}
	return sha, j.acknowledge(ctx, name, ids)
}
