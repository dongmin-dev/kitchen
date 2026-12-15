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

type buildWorkspace struct {
	root          string
	relativeDir   string
	checkoutNames []string
}

func (run *Run) buildWorkspace(ctx context.Context, dir string) (buildWorkspace, error) {
	var workspace buildWorkspace
	treesDir, err := filepath.EvalSymlinks(run.path("trees"))
	if err != nil {
		return workspace, err
	}
	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return workspace, err
	}
	pathFromTrees, err := filepath.Rel(treesDir, resolvedDir)
	if err != nil || !filepath.IsLocal(pathFromTrees) || pathFromTrees == "." {
		return workspace, errors.New("build from a Kitchen task checkout")
	}
	group, pathInGroup, _ := strings.Cut(pathFromTrees, string(os.PathSeparator))
	workspace.root = filepath.Join(treesDir, group)
	workspace.relativeDir = filepath.Clean(pathInGroup)
	for _, repo := range run.targets() {
		path := filepath.Join(workspace.root, repo.Name)
		if _, err := os.Lstat(path); os.IsNotExist(err) && repo.Name != "" {
			continue
		}
		if err := repo.verifyBuildCheckout(ctx, path); err != nil {
			return workspace, err
		}
		workspace.checkoutNames = append(workspace.checkoutNames, repo.Name)
	}
	if len(workspace.checkoutNames) == 0 {
		return workspace, errors.New("no assigned checkouts to build")
	}
	return workspace, nil
}

func (target Target) verifyBuildCheckout(ctx context.Context, checkoutDir string) error {
	checkoutID, err := repositoryIdentity(ctx, checkoutDir)
	if err != nil {
		return err
	}
	if target.Name == "" {
		originalDir, err := filepath.EvalSymlinks(target.Dir)
		if err != nil {
			return err
		}
		originalID, err := repositoryIdentity(ctx, originalDir)
		if err != nil || checkoutID != originalID {
			return errors.New("wrong build checkout")
		}
	} else if checkoutID != target.Identity {
		return fmt.Errorf("wrong build checkout for %q", target.Name)
	}
	return nil
}

func (workspace buildWorkspace) pack(ctx context.Context, packDir string) (string, error) {
	var setup strings.Builder
	setup.WriteString("mkdir sources\ntar -xf - -C sources\nmkdir checkout\n")
	for i, name := range workspace.checkoutNames {
		if name != "" && !validMemberName(name) {
			return "", errors.New("invalid build member")
		}
		packName := fmt.Sprintf("%d.pack", i)
		dir := filepath.Join(workspace.root, name)
		head, snapshotTree, err := packCheckout(ctx, dir, filepath.Join(packDir, packName))
		if err != nil {
			return "", err
		}
		objectFormat := "sha1"
		if len(head) == 64 {
			objectFormat = "sha256"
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
`, shellQuote(filepath.Join("checkout", name)), objectFormat, packName, shellQuote(head), shellQuote(head), shellQuote(snapshotTree))
	}
	if !filepath.IsLocal(workspace.relativeDir) {
		return "", errors.New("invalid build directory")
	}
	setup.WriteString("cd " + shellQuote(filepath.Join("checkout", workspace.relativeDir)) + "\n")
	return setup.String(), nil
}

func packCheckout(ctx context.Context, dir, packPath string) (string, string, error) {
	head, err := git(ctx, dir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", "", err
	}
	objectsDir, err := git(ctx, dir, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return "", "", err
	}
	snapshotDir, err := os.MkdirTemp(filepath.Dir(packPath), ".index-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(snapshotDir)
	objectEnv := []string{"GIT_OBJECT_DIRECTORY=" + snapshotDir, "GIT_ALTERNATE_OBJECT_DIRECTORIES=" + strconv.Quote(objectsDir)}
	snapshotGit := func(args ...string) ([]byte, error) {
		cmd := newProcess(ctx, dir, append([]string{"git", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
		cmd.Env = append(cmd.Env, objectEnv...)
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+filepath.Join(snapshotDir, "index"))
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		output, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("snapshot git %s: %w: %.600s", args[0], err, stderr.String())
		}
		return output, nil
	}
	if _, err = snapshotGit("read-tree", head); err != nil {
		return "", "", err
	}
	if _, err = snapshotGit("add", "-A", "--", "."); err != nil {
		return "", "", err
	}
	treeOutput, err := snapshotGit("write-tree")
	if err != nil {
		return "", "", err
	}
	snapshotTree := strings.TrimSpace(string(treeOutput))
	objectIDs, err := snapshotGit("rev-list", "--objects", "--no-object-names", "--no-walk", head, snapshotTree)
	if err != nil {
		return "", "", err
	}
	packFile, err := os.OpenFile(packPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", "", err
	}
	cmd := newProcess(ctx, dir, "git", "pack-objects", "--stdout", "--quiet")
	cmd.Env = append(cmd.Env, objectEnv...)
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(objectIDs), packFile, &stderr
	if err = errors.Join(cmd.Run(), packFile.Close()); err != nil {
		return "", "", fmt.Errorf("pack checkout: %w: %.600s", err, stderr.String())
	}
	return head, snapshotTree, nil
}
