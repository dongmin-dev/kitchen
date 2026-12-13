package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

type member struct {
	Name, Identity string
}

type project struct {
	Root    string
	Members []member
}

type repository struct {
	Name                                              string `json:",omitempty"`
	Identity                                          string `json:",omitempty"`
	ReadOnly                                          bool   `json:",omitempty"`
	Repo, Base, BaseRef, Origin, Candidate, Saved, PR string
	Published                                         bool `json:",omitempty"`
}

type target struct {
	*Job
	*repository
}

func memberName(s string) bool {
	return filepath.IsLocal(s) && filepath.Base(s) == s && !strings.HasPrefix(s, ".") && strings.TrimSpace(s) == s && utf8.ValidString(s) && strings.IndexFunc(s, unicode.IsControl) < 0
}

func identify(ctx context.Context, dir string) (string, error) {
	info, e := os.Lstat(dir)
	if e != nil || !info.IsDir() {
		return "", fmt.Errorf("expected a repository directory at %q", dir)
	}
	root, e := git(ctx, dir, "rev-parse", "--show-toplevel")
	if e != nil || root != dir {
		return "", fmt.Errorf("not a repository root: %q", dir)
	}
	common, e := git(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if e != nil {
		return "", e
	}
	stat, e := os.Stat(common)
	if e != nil {
		return "", e
	}
	id := stat.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d", id.Dev, id.Ino), nil
}

func discover(ctx context.Context, dir string) (project, error) {
	var p project
	abs, e := filepath.Abs(dir)
	if e != nil {
		return p, e
	}
	p.Root, e = filepath.EvalSymlinks(abs)
	if e != nil {
		return p, e
	}
	if repo, err := git(ctx, p.Root, "rev-parse", "--show-toplevel"); err == nil && repo != "" {
		p.Root = repo
		return p, nil
	}
	if _, err := os.Lstat(filepath.Join(p.Root, ".git")); !os.IsNotExist(err) {
		return p, errors.New("cannot open the current Git repository")
	}
	entries, e := os.ReadDir(p.Root)
	if e != nil {
		return p, e
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		path := filepath.Join(p.Root, name)
		marker, err := os.Lstat(filepath.Join(path, ".git"))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return p, err
		}
		if !memberName(name) || (!marker.IsDir() && !marker.Mode().IsRegular()) {
			return p, fmt.Errorf("unsupported Git directory %q", path)
		}
		key, err := identify(ctx, path)
		if err != nil {
			return p, err
		}
		p.Members = append(p.Members, member{name, key})
	}
	if len(p.Members) == 0 {
		return p, errors.New("run kitchen inside a Git repository or in the parent of Git repositories")
	}
	return p, nil
}

func (p project) names() []string {
	names := make([]string, len(p.Members))
	for i, m := range p.Members {
		names[i] = m.Name
	}
	return names
}

func (p project) bind(j *Job, plan Plan) error {
	j.Repo = p.Root
	if len(p.Members) == 0 {
		if len(plan.ReadOnly) != 0 || len(plan.Journeys) != 0 {
			return errors.New("use web, ios and macos for a single repository")
		}
		for _, t := range plan.Tasks {
			if t.Repo != "" {
				return errors.New("omit task.repo inside a single repository")
			}
		}
		return nil
	}
	selected := map[string]bool{}
	valid := p.names()
	for _, t := range plan.Tasks {
		if !slices.Contains(valid, t.Repo) {
			return fmt.Errorf("set each task.repo to one of %s", stringify(valid))
		}
		selected[t.Repo] = true
	}
	for _, name := range plan.ReadOnly {
		_, exists := selected[name]
		if exists || !slices.Contains(valid, name) {
			return fmt.Errorf("invalid or already assigned read_only repository %q", name)
		}
		selected[name] = false
	}
	for _, m := range p.Members {
		if write, ok := selected[m.Name]; ok {
			j.Repositories = append(j.Repositories, repository{Name: m.Name, Identity: m.Identity, Repo: filepath.Join(p.Root, m.Name), ReadOnly: !write})
		}
	}
	return nil
}

func (j *Job) validateProject() error {
	if len(j.Repositories) == 0 {
		return nil
	}
	if j.Plan == nil || len(j.Plan.Tasks) != len(j.Tasks) || len(j.Tasks) == 0 || !filepath.IsAbs(j.Repo) {
		return errors.New("invalid project plan")
	}
	assigned := map[string]bool{}
	for _, t := range j.Plan.Tasks {
		assigned[t.Repo] = true
	}
	for _, name := range j.Plan.ReadOnly {
		if _, exists := assigned[name]; exists {
			return errors.New("duplicate repository assignment")
		}
		assigned[name] = false
	}
	identities := map[string]bool{}
	for _, r := range j.Repositories {
		write, ok := assigned[r.Name]
		if !ok || write == r.ReadOnly || !memberName(r.Name) || r.Repo != filepath.Join(j.Repo, r.Name) || r.Identity == "" {
			return fmt.Errorf("invalid project member %q", r.Name)
		}
		if identities[r.Identity] {
			return errors.New("select only one checkout of each Git repository")
		}
		identities[r.Identity] = true
		delete(assigned, r.Name)
	}
	if len(assigned) > 0 {
		return errors.New("missing project repository")
	}
	return nil
}

func (j *Job) checkProject(ctx context.Context) error {
	if err := j.validateProject(); err != nil {
		return err
	}
	for _, r := range j.Repositories {
		key, e := identify(ctx, r.Repo)
		if e != nil {
			return e
		}
		if key != r.Identity {
			return fmt.Errorf("repository %q was replaced, restore the original checkout", r.Name)
		}
	}
	return nil
}

func (j *Job) targets() []target {
	if len(j.Repositories) == 0 {
		return []target{{j, &j.repository}}
	}
	items := make([]target, len(j.Repositories))
	for i := range j.Repositories {
		items[i] = target{j, &j.Repositories[i]}
	}
	return items
}

func (j *Job) target(name string) target {
	for _, r := range j.targets() {
		if r.Name == name {
			return r
		}
	}
	return target{j, nil}
}

func (j *Job) designer() target {
	for _, t := range j.Plan.Tasks {
		if t.NeedsDesign {
			return j.target(t.Repo)
		}
	}
	return j.targets()[0]
}

func (j *Job) ready() bool {
	for _, r := range j.targets() {
		if r.Candidate == "" {
			return false
		}
	}
	return true
}

func (r target) label() string {
	if r.Name == "" {
		return ""
	}
	return "[" + r.Name + "] "
}

func (r target) start(ctx context.Context) error {
	var e error
	r.BaseRef = "HEAD"
	if r.Config.Local {
		r.Base, e = git(ctx, r.Repo, "rev-parse", "--verify", "HEAD")
	} else {
		r.Origin, e = originID(ctx, r.Repo)
		if e == nil {
			r.BaseRef, r.Base, e = remoteBase(ctx, r.Repo)
		}
	}
	if e != nil {
		return fmt.Errorf("%s%w", r.label(), e)
	}
	if r.ReadOnly {
		r.Candidate = r.Base
	}
	return nil
}

func (j *Job) initialize(ctx context.Context) error {
	if err := j.checkProject(ctx); err != nil {
		return err
	}
	if j.Plan.designOnly() {
		return nil
	}
	if !j.Config.Local {
		if _, e := command(ctx, j.Repo, "gh", "auth", "status", "--active"); e != nil {
			return e
		}
	}
	origins := map[string]bool{}
	for _, r := range j.targets() {
		if e := r.start(ctx); e != nil {
			return e
		}
		if r.Origin != "" && origins[r.Origin] {
			return errors.New("selected repositories share the same push destination")
		}
		origins[r.Origin] = true
	}
	return nil
}
func (j *Job) bindJourneys(p *Plan) error {
	seen := map[string]bool{}
	for _, flow := range p.Journeys {
		r := j.target(flow.Repo)
		if r.repository == nil || r.ReadOnly || seen[flow.Repo] || strings.TrimSpace(flow.Web+flow.IOS+flow.Mac) == "" {
			return fmt.Errorf("specify one set of UI journeys per affected repository, got %q", flow.Repo)
		}
		seen[flow.Repo] = true
	}
	for _, platform := range strings.Split(j.Config.UI, ",") {
		field := map[string]*string{"web": &p.Web, "ios": &p.IOS, "macos": &p.Mac}[platform]
		if field == nil || strings.TrimSpace(*field) != "" {
			continue
		}
		covered := false
		for _, flow := range p.Journeys {
			v := map[string]string{"web": flow.Web, "ios": flow.IOS, "macos": flow.Mac}[platform]
			if strings.TrimSpace(v) != "" {
				covered = true
				break
			}
		}
		if !covered {
			*field = "Exercise and verify the goal on " + platform + " against the acceptance criteria."
		}
	}
	if len(j.Repositories) == 0 {
		return nil
	}
	if strings.TrimSpace(p.Web+p.IOS+p.Mac) != "" {
		var name string
		for _, r := range j.Repositories {
			if r.ReadOnly {
				continue
			}
			if name != "" || seen[r.Name] {
				return errors.New("use plan.journeys with explicit repo and each required UI flow, leave top-level journeys empty")
			}
			name = r.Name
		}
		p.Journeys = append(p.Journeys, Journey{name, p.Web, p.IOS, p.Mac})
		p.Web, p.IOS, p.Mac = "", "", ""
		seen[name] = true
	}
	for _, t := range p.Tasks {
		if t.NeedsDesign && !seen[t.Repo] {
			return fmt.Errorf("include a UI journey for the design in %q", t.Repo)
		}
	}
	return nil
}

func (r target) journey() Journey {
	if r.Name == "" {
		return Journey{"", r.Plan.Web, r.Plan.IOS, r.Plan.Mac}
	}
	for _, flow := range r.Plan.Journeys {
		if flow.Repo == r.Name {
			return flow
		}
	}
	return Journey{}
}
