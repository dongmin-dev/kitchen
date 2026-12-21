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

type Member struct {
	Name, Identity string
}

type Project struct {
	Root    string
	Members []Member
}

type Repository struct {
	Name      string `json:",omitempty"`
	Identity  string `json:",omitempty"`
	ReadOnly  bool   `json:",omitempty"`
	Dir       string `json:"Repo"`
	Base      string
	BaseRef   string
	Origin    string
	Candidate string
	Saved     string
	PR        string
	Published bool `json:",omitempty"`
}

type Target struct {
	*Run
	*Repository
}

func validMemberName(name string) bool {
	return filepath.IsLocal(name) && filepath.Base(name) == name && !strings.HasPrefix(name, ".") && strings.TrimSpace(name) == name && utf8.ValidString(name) && strings.IndexFunc(name, unicode.IsControl) < 0
}

func repositoryIdentity(ctx context.Context, dir string) (string, error) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("expected a repository directory at %q", dir)
	}
	root, err := git(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil || root != dir {
		return "", fmt.Errorf("not a repository root: %q", dir)
	}
	common, err := git(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	stat, err := os.Stat(common)
	if err != nil {
		return "", err
	}
	inode := stat.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d", inode.Dev, inode.Ino), nil
}

func discoverProject(ctx context.Context, dir string) (Project, error) {
	var project Project
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return project, err
	}
	project.Root, err = filepath.EvalSymlinks(absolute)
	if err != nil {
		return project, err
	}
	if repo, err := git(ctx, project.Root, "rev-parse", "--show-toplevel"); err == nil && repo != "" {
		project.Root = repo
		return project, nil
	}
	if _, err := os.Lstat(filepath.Join(project.Root, ".git")); !os.IsNotExist(err) {
		return project, errors.New("cannot open the current Git repository")
	}
	entries, err := os.ReadDir(project.Root)
	if err != nil {
		return project, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		path := filepath.Join(project.Root, name)
		marker, err := os.Lstat(filepath.Join(path, ".git"))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return project, err
		}
		if !validMemberName(name) || (!marker.IsDir() && !marker.Mode().IsRegular()) {
			return project, fmt.Errorf("unsupported Git directory %q", path)
		}
		key, err := repositoryIdentity(ctx, path)
		if err != nil {
			return project, err
		}
		project.Members = append(project.Members, Member{name, key})
	}
	if len(project.Members) == 0 {
		return project, errors.New("run kitchen inside a Git repository or in the parent of Git repositories")
	}
	return project, nil
}

func (project Project) memberNames() []string {
	names := make([]string, len(project.Members))
	for i, member := range project.Members {
		names[i] = member.Name
	}
	return names
}

func (project Project) selectRepositories(run *Run, plan Plan) error {
	run.Dir = project.Root
	if len(project.Members) == 0 {
		if len(plan.ReadOnly) != 0 || len(plan.Journeys) != 0 {
			return errors.New("use web, ios and macos for a single repository")
		}
		for _, task := range plan.Tasks {
			if task.Repo != "" {
				return errors.New("omit task.repo inside a single repository")
			}
		}
		return nil
	}
	selected := map[string]bool{}
	valid := project.memberNames()
	for _, task := range plan.Tasks {
		if !slices.Contains(valid, task.Repo) {
			return fmt.Errorf("set each task.repo to one of %s", toJSON(valid))
		}
		selected[task.Repo] = true
	}
	for _, name := range plan.ReadOnly {
		_, exists := selected[name]
		if exists || !slices.Contains(valid, name) {
			return fmt.Errorf("invalid or already assigned read_only repository %q", name)
		}
		selected[name] = false
	}
	for _, member := range project.Members {
		if write, ok := selected[member.Name]; ok {
			run.Repositories = append(run.Repositories, Repository{Name: member.Name, Identity: member.Identity, Dir: filepath.Join(project.Root, member.Name), ReadOnly: !write})
		}
	}
	return nil
}

func (run *Run) validateProject() error {
	if len(run.Repositories) == 0 {
		return nil
	}
	if run.Plan == nil || len(run.Plan.Tasks) != len(run.TaskCommits) || len(run.TaskCommits) == 0 || !filepath.IsAbs(run.Dir) {
		return errors.New("invalid project plan")
	}
	assigned := map[string]bool{}
	for _, task := range run.Plan.Tasks {
		assigned[task.Repo] = true
	}
	for _, name := range run.Plan.ReadOnly {
		if _, exists := assigned[name]; exists {
			return errors.New("duplicate repository assignment")
		}
		assigned[name] = false
	}
	identities := map[string]bool{}
	for _, repo := range run.Repositories {
		write, ok := assigned[repo.Name]
		if !ok || write == repo.ReadOnly || !validMemberName(repo.Name) || repo.Dir != filepath.Join(run.Dir, repo.Name) || repo.Identity == "" {
			return fmt.Errorf("invalid project member %q", repo.Name)
		}
		if identities[repo.Identity] {
			return errors.New("select only one checkout of each Git repository")
		}
		identities[repo.Identity] = true
		delete(assigned, repo.Name)
	}
	if len(assigned) > 0 {
		return errors.New("missing project repository")
	}
	return nil
}

func (run *Run) checkProject(ctx context.Context) error {
	if err := run.validateProject(); err != nil {
		return err
	}
	for _, repo := range run.Repositories {
		key, err := repositoryIdentity(ctx, repo.Dir)
		if err != nil {
			return err
		}
		if key != repo.Identity {
			return fmt.Errorf("repository %q was replaced, restore the original checkout", repo.Name)
		}
	}
	return nil
}

func (run *Run) targets() []Target {
	if len(run.Repositories) == 0 {
		return []Target{{run, &run.Repository}}
	}
	items := make([]Target, len(run.Repositories))
	for i := range run.Repositories {
		items[i] = Target{run, &run.Repositories[i]}
	}
	return items
}

func (run *Run) target(name string) Target {
	for _, target := range run.targets() {
		if target.Name == name {
			return target
		}
	}
	return Target{run, nil}
}

func (run *Run) designTarget() Target {
	for _, task := range run.Plan.Tasks {
		if task.NeedsDesign {
			return run.target(task.Repo)
		}
	}
	return run.targets()[0]
}

func (run *Run) integrated() bool {
	for _, target := range run.targets() {
		if target.Candidate == "" {
			return false
		}
	}
	return true
}

func (target Target) label() string {
	if target.Name == "" {
		return ""
	}
	return "[" + target.Name + "] "
}

func (target Target) resolveBase(ctx context.Context) error {
	var err error
	target.BaseRef = "HEAD"
	if target.Config.Local {
		target.Base, err = git(ctx, target.Dir, "rev-parse", "--verify", "HEAD")
	} else {
		target.Origin, err = originID(ctx, target.Dir)
		if err == nil {
			target.BaseRef, target.Base, err = remoteBase(ctx, target.Dir)
		}
	}
	if err != nil {
		return fmt.Errorf("%s%w", target.label(), err)
	}
	if target.ReadOnly {
		target.Candidate = target.Base
	}
	return nil
}

func (run *Run) resolveBases(ctx context.Context) error {
	if err := run.checkProject(ctx); err != nil {
		return err
	}
	if run.Plan.designOnly() {
		return nil
	}
	if !run.Config.Local {
		if _, err := runCommand(ctx, run.Dir, "gh", "auth", "status", "--active"); err != nil {
			return err
		}
	}
	origins := map[string]bool{}
	for _, target := range run.targets() {
		if err := target.resolveBase(ctx); err != nil {
			return err
		}
		if target.Origin != "" && origins[target.Origin] {
			return errors.New("selected repositories share the same push destination")
		}
		origins[target.Origin] = true
	}
	return nil
}
func (run *Run) assignJourneys(plan *Plan) error {
	seen := map[string]bool{}
	for _, flow := range plan.Journeys {
		target := run.target(flow.Repo)
		if target.Repository == nil || target.ReadOnly || seen[flow.Repo] || strings.TrimSpace(flow.Web+flow.IOS+flow.Mac) == "" {
			return fmt.Errorf("specify one set of UI journeys per affected repository, got %q", flow.Repo)
		}
		seen[flow.Repo] = true
	}
	for _, platform := range strings.Split(run.Config.RequiredUI, ",") {
		field := map[string]*string{"web": &plan.Web, "ios": &plan.IOS, "macos": &plan.Mac}[platform]
		if field == nil || strings.TrimSpace(*field) != "" {
			continue
		}
		covered := false
		for _, flow := range plan.Journeys {
			journey := map[string]string{"web": flow.Web, "ios": flow.IOS, "macos": flow.Mac}[platform]
			if strings.TrimSpace(journey) != "" {
				covered = true
				break
			}
		}
		if !covered {
			*field = "Exercise and verify the goal on " + platform + " against the acceptance criteria."
		}
	}
	if len(run.Repositories) == 0 {
		return nil
	}
	if strings.TrimSpace(plan.Web+plan.IOS+plan.Mac) != "" {
		var name string
		for _, repo := range run.Repositories {
			if repo.ReadOnly {
				continue
			}
			if name != "" || seen[repo.Name] {
				return errors.New("use plan.journeys with explicit repo and each required UI flow, leave top-level journeys empty")
			}
			name = repo.Name
		}
		plan.Journeys = append(plan.Journeys, Journey{name, plan.Web, plan.IOS, plan.Mac})
		plan.Web, plan.IOS, plan.Mac = "", "", ""
		seen[name] = true
	}
	for _, task := range plan.Tasks {
		if task.NeedsDesign && !seen[task.Repo] {
			return fmt.Errorf("include a UI journey for the design in %q", task.Repo)
		}
	}
	return nil
}

func (target Target) journey() Journey { return target.Plan.journey(target.Name) }

func (plan *Plan) journey(repo string) Journey {
	if repo == "" {
		return Journey{"", plan.Web, plan.IOS, plan.Mac}
	}
	for _, flow := range plan.Journeys {
		if flow.Repo == repo {
			return flow
		}
	}
	return Journey{}
}
