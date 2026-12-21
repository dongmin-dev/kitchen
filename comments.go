package main

import (
	"fmt"
	"slices"
	"strings"
)

const noCommentsRule = `Apply Kitchen's /no-comments rule to changed code and any cleanup scope the user names. Leave unrelated comments alone. Distinguish comments from documentation, strings and test data.
Remove narration, banners, commented-out code and justifications for internal workarounds. Keep legal notices, public API contracts, non-obvious behavior forced by external systems and issue or RFC links that explain what code cannot express. Preserve shebangs, required tool directives and formatting controls. Check the rule behind every lint or type suppression. Allow only faulty or style-only checks to be suppressed. Fix correctness and safety problems at their source.`

const commentReviewInstructions = `First audit the diff as a read-only reviewer. Apply the following rule directly.
` + noCommentsRule + `
Trace warnings and claimed constraints through callers and history. Cite a repository-relative path and line for each entry. In comments.keep give evidence for each exception. In comments.fix give the remedy for each violation, including lost directives or contracts. For surprising internal behavior name the symbol to clarify or the invariant to test. Use empty arrays when there are none. Any fix requires FAIL. Then continue the full review.
`

const commentList = `{"type":"array","items":{"type":"object","additionalProperties":false,"required":["path","line","reason"],"properties":{"path":{"type":"string","minLength":1},"line":{"type":"integer","minimum":1},"reason":{"type":"string","minLength":1}}}}`
const reviewSchema = `{"type":"object","additionalProperties":false,"required":["status","detail","comments"],"properties":{` + reportFields + `,
"comments":{"type":"object","additionalProperties":false,"required":["keep","fix"],"properties":{"keep":` + commentList + `,"fix":` + commentList + `}}}}`

type CommentNote struct {
	Path   string `json:"path"`
	Line   int    `json:"line"`
	Reason string `json:"reason"`
}

func (note CommentNote) String() string {
	return fmt.Sprintf("%s:%d %s", note.Path, note.Line, note.Reason)
}

func (note CommentNote) incomplete() bool {
	return !validOwnedPath(note.Path) || note.Line < 1 || strings.TrimSpace(note.Reason) == ""
}

type CommentReview struct {
	Keep []CommentNote `json:"keep"`
	Fix  []CommentNote `json:"fix"`
}

func (review *CommentReview) verdict() Verdict {
	switch {
	case review == nil || review.Keep == nil || review.Fix == nil:
		return verdictBlocked
	case slices.ContainsFunc(review.Keep, CommentNote.incomplete) || slices.ContainsFunc(review.Fix, CommentNote.incomplete):
		return verdictBlocked
	case len(review.Fix) > 0:
		return verdictFail
	default:
		return verdictPass
	}
}

func (report *Report) applyCommentReview() {
	if report.Status != verdictPass && report.Status != verdictFail {
		return
	}
	switch report.Comments.verdict() {
	case verdictBlocked:
		if report.Status == verdictPass {
			report.Status = verdictBlocked
			report.Detail = "incomplete /no-comments review, provide comments.keep and comments.fix with a relative path, line and reason for each entry"
		}
	case verdictFail:
		report.Status = verdictFail
		for _, finding := range report.Comments.Fix {
			report.Detail += "\n/no-comments · " + finding.String()
		}
	}
}
