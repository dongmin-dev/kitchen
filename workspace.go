package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func (j *Job) treeRoot(dir string) string {
	trees := j.path("trees")
	if dir == "" || filepath.Clean(dir) != dir {
		return ""
	}
	if filepath.Dir(dir) == trees {
		return dir
	}
	if len(j.Repositories) > 0 && filepath.Dir(filepath.Dir(dir)) == trees && j.target(filepath.Base(dir)).repository != nil {
		return filepath.Dir(dir)
	}
	return ""
}

func (r target) owns(dir string) bool {
	group := r.treeRoot(dir)
	return group != "" && filepath.Join(group, r.Name) == dir
}

func (r target) removeTree(ctx context.Context, dir string, discard bool) error {
	if !r.owns(dir) {
		return fmt.Errorf("invalid checkout %q", dir)
	}
	if _, e := os.Lstat(filepath.Join(dir, ".git")); os.IsNotExist(e) {
		if err := os.Remove(dir); !os.IsNotExist(err) {
			return err
		}
		return nil
	} else if e != nil {
		return e
	}
	args := []string{"remove"}
	if discard {
		args = append(args, "--force")
	} else if _, e := git(ctx, dir, "symbolic-ref", "-q", "HEAD"); e == nil {
		return fmt.Errorf("checkout is on a named branch: %s", dir)
	}
	return r.worktree(ctx, append(args, dir)...)
}

func (j *Job) removeGroup(ctx context.Context, dir string, discard bool) error {
	if dir == "" || filepath.Dir(dir) != j.path("trees") {
		return errors.New("invalid checkout group")
	}
	if j.Plan.designOnly() {
		if dir != j.designDir() {
			return errors.New("unexpected Figma workspace")
		}
		return os.RemoveAll(dir)
	}
	if len(j.Repositories) == 0 {
		return j.target("").removeTree(ctx, dir, discard)
	}
	items, e := os.ReadDir(dir)
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	var errs []error
	for _, item := range items {
		r := j.target(item.Name())
		if r.repository == nil || !item.IsDir() {
			errs = append(errs, fmt.Errorf("unexpected file in checkout group %q: %q", dir, item.Name()))
			continue
		}
		if e := r.removeTree(ctx, filepath.Join(dir, r.Name), discard); e != nil {
			errs = append(errs, e)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return os.Remove(dir)
}

func (j *Job) revisions() map[string]string {
	heads := map[string]string{}
	for _, r := range j.Repositories {
		heads[r.Name] = r.Candidate
	}
	return heads
}

func (j *Job) assemble(ctx context.Context, group, owner string, heads map[string]string) error {
	if len(j.Repositories) == 0 {
		return nil
	}
	if filepath.Dir(group) != j.path("trees") {
		return errors.New("invalid workspace")
	}
	for _, r := range j.targets() {
		if r.Name == owner {
			continue
		}
		path := filepath.Join(group, r.Name)
		sha := heads[r.Name]
		if _, err := os.Lstat(path); err == nil {
			if sha != "" && pristine(ctx, path, sha) == nil {
				continue
			}
			if e := r.removeTree(ctx, path, false); e != nil {
				return e
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		if sha == "" {
			continue
		}
		if e := r.worktree(ctx, "add", "--detach", path, sha); e != nil {
			return e
		}
	}
	return nil
}

func (j *Job) verifyGroup(ctx context.Context, group, owner string, heads map[string]string) error {
	for name, sha := range heads {
		if name == owner {
			continue
		}
		if j.target(name).repository == nil || name == "" {
			return fmt.Errorf("invalid reference %q", name)
		}
		dir := filepath.Join(group, name)
		if e := pristine(ctx, dir, sha); e != nil {
			return fmt.Errorf("reference %q: %w", name, e)
		}
		if owner != "" {
			changes, e := git(ctx, dir, "status", "--porcelain")
			if e != nil {
				return e
			}
			if changes != "" {
				return fmt.Errorf("unexpected changes in reference %q", name)
			}
		}
	}
	return nil
}

func (r target) scope(heads map[string]string) string {
	if r.Name == "" {
		return ""
	}
	names := []string{}
	for _, repo := range r.Repositories {
		if repo.Name != r.Name && heads[repo.Name] != "" {
			names = append(names, "../"+repo.Name)
		}
	}
	return fmt.Sprintf("Assigned repository: %s. Paths in your task are relative to this checkout. Available read-only sibling checkouts: %s. Use only these committed snapshots for cross-repository references. Never edit them or seek out the user's working copies.\n", stringify(r.Name), stringify(names))
}

func (r target) work(ctx context.Context, dir, role, agent, assignment string, heads map[string]string) ([]string, error) {
	group := filepath.Dir(dir)
	if err := r.assemble(ctx, group, r.Name, heads); err != nil {
		return nil, err
	}
	ids, err := r.implement(ctx, dir, role, agent, r.scope(heads)+assignment, heads)
	if err != nil {
		return nil, err
	}
	return ids, r.verifyGroup(ctx, group, r.Name, heads)
}

func (j *Job) inputs(i int) map[string][]string {
	ancestors := make([]uint32, len(j.Tasks))
	for n, t := range j.Plan.Tasks {
		for _, k := range t.After {
			ancestors[n] |= ancestors[k-1] | (1 << (k - 1))
		}
	}
	required := ^uint32(0)
	if i >= 0 {
		required = ancestors[i]
	}
	included := map[string]uint32{}
	for n, t := range j.Plan.Tasks {
		if required&(1<<n) != 0 {
			included[t.Repo] |= ancestors[n]
		}
	}
	inputs := map[string][]string{}
	for n, t := range j.Plan.Tasks {
		if (required&^included[t.Repo])&(1<<n) != 0 {
			inputs[t.Repo] = append(inputs[t.Repo], j.Tasks[n])
		}
	}
	return inputs
}

func (r target) prerequisites(ctx context.Context, inputs map[string][]string) (map[string]string, error) {
	heads := map[string]string{}
	for _, peer := range r.targets() {
		if peer.ReadOnly {
			heads[peer.Name] = peer.Base
			continue
		}
		commits := inputs[peer.Name]
		if peer.Name == r.Name || len(commits) == 0 {
			continue
		}
		sha, e := peer.combine(ctx, commits)
		if e != nil {
			return nil, fmt.Errorf("%s%w", peer.label(), e)
		}
		heads[peer.Name] = sha
	}
	return heads, nil
}

func (j *Job) integrate(ctx context.Context) error {
	inputs := j.inputs(-1)
	for _, r := range j.targets() {
		if r.Candidate != "" {
			continue
		}
		sha, e := r.combine(ctx, inputs[r.Name])
		if e != nil {
			return fmt.Errorf("%s%w", r.label(), e)
		}
		r.Candidate = sha
	}
	return nil
}

func (j *Job) roleLabel(role string) string {
	if len(j.Repositories) == 0 {
		return ""
	}
	if strings.HasPrefix(role, "worker-") {
		var n int
		if _, e := fmt.Sscanf(role, "worker-%d", &n); e == nil && n >= 1 && n <= len(j.Tasks) {
			return j.target(j.Plan.Tasks[n-1].Repo).label()
		}
	}
	return ""
}
