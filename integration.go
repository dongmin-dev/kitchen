package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"
)

func (run *Run) projectReportSchema() string {
	if len(run.Repositories) < 2 {
		return reportSchema
	}
	var names []string
	for _, repo := range run.Repositories {
		if !repo.ReadOnly {
			names = append(names, repo.Name)
		}
	}
	return strings.Replace(reportSchema, `"properties":{`, `"properties":{"repo":{"type":"string","enum":`+toJSON(names)+`},`, 1)
}

func (run *Run) projectVerdict(answer Report) Report {
	switch answer.Status {
	case verdictPass, verdictBlocked, verdictError, verdictSkipped:
		answer.Repo = ""
	case verdictFail:
		if target := run.target(answer.Repo); target.Repository == nil || target.ReadOnly {
			return Report{Status: verdictBlocked, Detail: "Identify the changed repository responsible for the failure. " + answer.Detail}
		}
	default:
		return Report{Status: verdictError, Detail: "unknown verdict"}
	}
	if strings.TrimSpace(answer.Detail) == "" {
		return Report{Status: verdictError, Detail: "no verification evidence"}
	}
	return answer
}

func (run *Run) checkIntegration(ctx context.Context) (result Report) {
	defer func() { result.Name = integrationCheck; fmt.Printf("  ← %-16s %s\n", result.Name, result.Status) }()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(run.Config.TimeoutMinutes)*time.Minute)
	defer cancel()
	fail := func(err error) Report { return Report{Status: verdictError, Detail: err.Error()} }
	group, err := os.MkdirTemp(run.path("trees"), "integration-")
	if err != nil {
		return fail(err)
	}
	defer run.retireCheck(group)
	heads := run.candidateHeads()
	if err = run.placeSiblings(ctx, group, "", heads); err != nil {
		return fail(err)
	}
	evidence, err := os.MkdirTemp(run.dir, "integration-evidence-")
	if err != nil {
		return fail(err)
	}
	builder, err := run.builderRules(false)
	if err != nil {
		return fail(err)
	}
	prompt := run.brief() + fmt.Sprintf(`
Verify cross-repository integration of these exact checkouts. The current directory is an isolated parent, not a Git repository. The following JSON maps its assigned child directories to committed revisions: %s
Exercise the interfaces and end-to-end acceptance criteria across them. Inspect producers and consumers, run the applicable integration or contract tests, and verify compatibility of the combined changes. For independent changes demonstrate that there is no shared contract. Cite concrete commands, paths, results and any limits. Missing prerequisites are BLOCKED. On FAIL set repo to the exact changed repository responsible for the repair and include repository-relative paths. Use no other checkout. Keep generated files in ignored paths or temporary directories. Evidence directory: %s
`, toJSON(heads), evidence) + builder + verdictRules
	var answer Report
	role := fmt.Sprintf("r%d-integration", run.Round)
	if _, err = run.runAgent(ctx, Assignment{Dir: group, Role: role, Provider: codex, Effort: "high", Prompt: prompt, Schema: run.projectReportSchema()}, &answer); err != nil {
		return fail(err)
	}
	if err = run.verifySiblings(ctx, group, "", heads); err != nil {
		return fail(err)
	}
	result = run.projectVerdict(answer)
	result.Evidence = evidence
	return result
}
