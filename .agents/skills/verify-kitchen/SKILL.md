---
name: verify-kitchen
description: Verify changes to Kitchen's Go controller and macOS CLI in throwaway Git repositories with simulated Herdr, model, Figma and GitHub clients. Use for Kitchen development, not to start a real Chef session.
---

# Verify Kitchen

Work from this repository's root on macOS. Use the binary built from the change. A bare `kitchen` starts a real session with full permissions, so drive it through the fixtures below.

## Build and check readiness

With Kitchen installed, use the configured builder. Review non-ignored new files before sending a worktree.

```sh
git status --short
KITCHEN_TEST_BINARY="$(kitchen build --worktree --out kitchen -- go build -trimpath -o kitchen .)"
export KITCHEN_TEST_BINARY
test -x "$KITCHEN_TEST_BINARY" && "$KITCHEN_TEST_BINARY" proof --help
```

On the builder itself, build with `go build -trimpath -o kitchen .` and export `KITCHEN_TEST_BINARY="$PWD/kitchen"`. Use an absolute path because the fixtures change directories. Expect help for `proof [--json]`. Stop if the build fails. The scripts need Git, Python 3 and macOS `/usr/bin/script`.

## Exercise the changed behavior

| User path | Run from the root | Evidence |
| --- | --- | --- |
| Ask Chef, answer workers, inspect proof after cleanup | `bash testdata/decisions.sh` | Two local runs finish. The bug probe exits 1, then 0 twice. All five logs per run survive cleanup. |
| Coordinate a change across repositories | `bash testdata/project.sh` | The interface round trip passes, three simulated PRs open, and original drafts survive. |
| Edit only a Figma file | `bash testdata/design.sh` | The Designer returns frame IDs. No Git ref, SSH build or Codex session is created. |
| Reject incorrect evidence and resume | `kitchen build --worktree -- go test -race -count=1 -run 'Test(Proof|LateProof|PassingTestReport)' ./...` | A wrong baseline stops dispatch, failed proofs hold dependents and an integrated regression reaches repair. |
| Review code comments | `kitchen build --worktree -- go test -race -count=1 -run '^TestNoComments' ./...` | The owner removes narration and keeps the executable shebang. A missing review blocks publication until resume. |

Use each script's **exit status**. The completion banner can appear before the last assertions. Redirect output to a fresh log outside the repo if you need a transcript. The scripts remove their own temporary state. Never run cleanup on real user sessions for these tests.

For controller changes also run `kitchen build --worktree -- sh -ec 'go vet ./... && go test -race -count=1 -timeout 10m ./...'`. On the builder run the Go commands directly. Check formatting with `gofmt -l *.go` and scripts with `shellcheck -S warning builder.sh expo.sh testdata/*.sh`. Report which paths ran and which boundaries used fixtures. Real provider behavior, simulator rendering and GitHub publication require separate evidence.
