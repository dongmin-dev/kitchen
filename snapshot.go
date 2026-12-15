package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// A build sees only the checkouts that Kitchen placed in this task's tree
// group. A cross-repository check starts in the group itself.
type buildWorkspace struct {
	root  string
	cwd   string
	repos []string
}

func (run *Run) buildWorkspace(ctx context.Context, dir string) (buildWorkspace, error) {
	var ws buildWorkspace
	trees, err := filepath.EvalSymlinks(run.path("trees"))
	if err != nil {
		return ws, err
	}
	abs, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return ws, err
	}
	rel, err := filepath.Rel(trees, abs)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return ws, errors.New("build from a Kitchen task checkout")
	}
	group, inside, _ := strings.Cut(rel, string(os.PathSeparator))
	ws.root = filepath.Join(trees, group)
	ws.cwd = filepath.Clean(inside)
	for _, repo := range run.targets() {
		path := filepath.Join(ws.root, repo.Name)
		if _, err := os.Lstat(path); os.IsNotExist(err) && repo.Name != "" {
			continue
		}
		key, err := repositoryIdentity(ctx, path)
		if err != nil {
			return ws, err
		}
		if repo.Name == "" {
			// Single-repository runs do not persist a member identity.
			original, err := filepath.EvalSymlinks(repo.Dir)
			if err != nil {
				return ws, err
			}
			same, err := repositoryIdentity(ctx, original)
			if err != nil || key != same {
				return ws, errors.New("wrong build checkout")
			}
		} else if key != repo.Identity {
			return ws, fmt.Errorf("wrong build checkout for %q", repo.Name)
		}
		ws.repos = append(ws.repos, repo.Name)
	}
	if len(ws.repos) == 0 {
		return ws, errors.New("no assigned checkouts to build")
	}
	return ws, nil
}

// Transport only the tip commit and its tree, plus the current files. This
// retains the real HEAD for build scripts without sending history, remotes,
// hooks, ignored credentials or the developer's index to the builder.
func (ws buildWorkspace) pack(ctx context.Context, temp string) (string, error) {
	var setup strings.Builder
	setup.WriteString("mkdir sources\ntar -xf - -C sources\nmkdir checkout\n")
	for i, name := range ws.repos {
		if name != "" && !validMemberName(name) {
			return "", errors.New("invalid build member")
		}
		pack := fmt.Sprintf("%d.pack", i)
		dir := filepath.Join(ws.root, name)
		head, tree, err := packCheckout(ctx, dir, filepath.Join(temp, pack))
		if err != nil {
			return "", err
		}
		format := "sha1"
		if len(head) == 64 {
			format = "sha256"
		}
		if name != "" {
			setup.WriteString("mkdir " + shellQuote(filepath.Join("checkout", name)) + "\n")
		}
		fmt.Fprintf(&setup, `(
 cd %s
 git init -q --template= --object-format=%s
 git index-pack --stdin < "$stage/sources/%s" >/dev/null
 echo %s > .git/shallow
 git update-ref --no-deref HEAD %s
 git read-tree --reset -u %s
 git read-tree HEAD
)
`, shellQuote(filepath.Join("checkout", name)), format, pack, shellQuote(head), shellQuote(head), shellQuote(tree))
	}
	if !filepath.IsLocal(ws.cwd) {
		return "", errors.New("invalid build directory")
	}
	setup.WriteString("cd " + shellQuote(filepath.Join("checkout", ws.cwd)) + "\n")
	return setup.String(), nil
}

func packCheckout(ctx context.Context, dir, path string) (string, string, error) {
	head, err := git(ctx, dir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", "", err
	}
	objects, err := git(ctx, dir, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return "", "", err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(path), ".index-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(tmp)
	isolated := func(args ...string) ([]byte, error) {
		cmd := newProcess(ctx, dir, append([]string{"git", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+filepath.Join(tmp, "index"), "GIT_OBJECT_DIRECTORY="+tmp, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+strconv.Quote(objects))
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		output, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("snapshot git %s: %w: %.600s", args[0], err, stderr.String())
		}
		return output, nil
	}
	if _, err = isolated("read-tree", head); err != nil {
		return "", "", err
	}
	if _, err = isolated("add", "-A", "--", "."); err != nil {
		return "", "", err
	}
	treeRaw, err := isolated("write-tree")
	if err != nil {
		return "", "", err
	}
	tree := strings.TrimSpace(string(treeRaw))
	ids, err := isolated("rev-list", "--objects", "--no-object-names", "--no-walk", head, tree)
	if err != nil {
		return "", "", err
	}
	output, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", "", err
	}
	cmd := newProcess(ctx, dir, "git", "pack-objects", "--stdout", "--quiet")
	cmd.Env = append(cmd.Env, "GIT_OBJECT_DIRECTORY="+tmp, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+strconv.Quote(objects))
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(ids), output, &stderr
	if err = errors.Join(cmd.Run(), output.Close()); err != nil {
		return "", "", fmt.Errorf("pack checkout: %w: %.600s", err, stderr.String())
	}
	return head, tree, nil
}
