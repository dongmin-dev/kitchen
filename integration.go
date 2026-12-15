package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"
)

func (j *Run) projectReportSchema() string {
	if len(j.Repositories) < 2 {
		return reportSchema
	}
	var names []string
	for _, r := range j.Repositories {
		if !r.ReadOnly {
			names = append(names, r.Name)
		}
	}
	return strings.Replace(reportSchema, `"properties":{`, `"properties":{"repo":{"type":"string","enum":`+toJSON(names)+`},`, 1)
}

func (j *Run) projectVerdict(answer Report) Report {
	switch answer.Status {
	case "PASS", "BLOCKED", "ERROR", "SKIPPED":
		answer.Repo = ""
	case "FAIL":
		if r := j.target(answer.Repo); r.Repository == nil || r.ReadOnly {
			return Report{Status: "BLOCKED", Detail: "Identify the changed repository responsible for the failure. " + answer.Detail}
		}
	default:
		return Report{Status: "ERROR", Detail: "unknown verdict"}
	}
	if strings.TrimSpace(answer.Detail) == "" {
		return Report{Status: "ERROR", Detail: "no verification evidence"}
	}
	return answer
}

func (j *Run) checkIntegration(ctx context.Context) (result Report) {
	defer func() { result.Name = "integration"; fmt.Printf("  ← %-16s %s\n", result.Name, result.Status) }()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(j.Config.TimeoutMinutes)*time.Minute)
	defer cancel()
	fail := func(e error) Report { return Report{Status: "ERROR", Detail: e.Error()} }
	group, e := os.MkdirTemp(j.path("trees"), "integration-")
	if e != nil {
		return fail(e)
	}
	defer j.retireCheck(group)
	heads := j.candidateHeads()
	if e = j.placeSiblings(ctx, group, "", heads); e != nil {
		return fail(e)
	}
	evidence, e := os.MkdirTemp(j.dir, "integration-evidence-")
	if e != nil {
		return fail(e)
	}
	prompt := j.brief() + fmt.Sprintf(`
Verify cross-repository integration of these exact checkouts. The current directory is an isolated parent, not a Git repository. The following JSON maps its assigned child directories to committed revisions: %s
Exercise the interfaces and end-to-end acceptance criteria across them. Inspect producers and consumers, run the applicable integration or contract tests, and verify compatibility of the combined changes. For independent changes demonstrate that there is no shared contract. Cite concrete commands, paths, results and any limits. Missing prerequisites are BLOCKED. On FAIL set repo to the exact changed repository responsible for the repair and include repository-relative paths. Use no other checkout. Keep generated files in ignored paths or temporary directories. Evidence directory: %s
`, toJSON(heads), evidence) + verdictRules
	var answer Report
	if e = j.runAgent(ctx, group, fmt.Sprintf("r%d-integration", j.Round), "codex", "high", prompt, j.projectReportSchema(), &answer); e != nil {
		return fail(e)
	}
	if e = j.verifySiblings(ctx, group, "", heads); e != nil {
		return fail(e)
	}
	result = j.projectVerdict(answer)
	result.Evidence = evidence
	return result
}
