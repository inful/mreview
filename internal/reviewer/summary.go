package reviewer

import (
	"fmt"
	"strings"

	"github.com/inful/mreview/internal/gitlab"
)

// SummaryRow is one entry in the findings table. Carries
// everything the renderer needs to draw a row for any of
// the three categories (new / carried-over / resolved).
//
// The orchestrator builds SummaryRow values from the LLM's
// response: new findings from resp.Findings, carried-over
// and resolved rows from resp.PriorFindings joined with
// the prior-finding data (file, line, body, GitLab
// discussion/note IDs). The Status field drives both the
// Status column's emoji and the row's display position.
type SummaryRow struct {
	File      string
	Line      int
	Severity  string // LLM-assigned for new; "(prior)" for carried-over / resolved
	Category  string // LLM-assigned for new; "(prior)" for carried-over / resolved
	Body      string
	Status    FindingStatus
	Rationale string // resolved / out_of_scope only; suffixed to body
}

// renderSummary is the human-readable verdict the
// orchestrator posts (or edits in place) as a single
// MR-level note.
//
// The Findings section is rendered as a Markdown table
// (Status, Severity, File, Line, Category, Description)
// with each row's status driving a leading emoji. The
// Status column is the new piece: it tells the operator
// at a glance which findings are new since the last run,
// which were carried over (still valid in the new diff),
// and which were resolved by the new changes. A table
// rather than a bullet list (the older form) so each
// finding keeps its own line in GitLab's rendering and
// multi-line bodies stay readable via in-cell `<br>`
// separators.
//
// The whole table is wrapped in GitLab-Flavored
// Markdown's <details> collapsible block, with the row
// count in the <summary>. Default GitLab rendering
// collapses the body of the comment to a single
// click-to-expand row, which keeps the human-readable
// summary at top without a long table pushing it
// off-screen on MRs with many findings. Reviewers who
// want the table click the summary; the summary itself
// is always visible.
//
// Body escaping: pipe characters in the body would
// otherwise terminate the table row; backslash-escape
// them. Newlines inside bodies become `<br>` so each
// sentence keeps its own visual line inside the table
// cell.
//
// Dedup marker: when mr.SHA is non-empty, the body is
// preceded by a hidden HTML comment carrying the commit
// SHA and the inline-finding discussion IDs that this run
// considers "live" (new + carried-over — resolved
// findings are auto-collapsed and don't need to be
// tracked by the next run). The next mreview run on
// this MR reads the marker to (1) skip if the SHA
// matches, or (2) extract the prior findings for the
// LLM to evaluate if the SHA differs. The marker is
// invisible in GitLab's rendered view. See marker.go
// (FormatMarkerLine / ParseMarkerLine) for the wire
// format.
func renderSummary(mr *gitlab.MergeRequest, summary string, rows []SummaryRow, findingIDs []string) string {
	var b strings.Builder
	if mr != nil && mr.SHA != "" {
		b.WriteString(FormatMarkerLine(mr.SHA, findingIDs))
		b.WriteString("\n")
	}
	b.WriteString("# mreview summary\n\n")
	if summary != "" {
		b.WriteString(summary)
		b.WriteString("\n\n")
	}
	// Wrap the findings in <details> so the table
	// collapses by default. The blank line between
	// <summary> and the table is required — GitLab's
	// markdown parser only recognises a markdown table
	// when it follows an empty line, even inside an
	// HTML block.
	fmt.Fprintf(&b, "<details>\n<summary>Findings (%d)</summary>\n\n", len(rows))
	if len(rows) == 0 {
		b.WriteString("No issues found.\n")
	} else {
		b.WriteString("| Status | Severity | File | Line | Category | Description |\n")
		b.WriteString("|--------|----------|------|-----:|----------|-------------|\n")
		for _, r := range rows {
			// Severity column: LLM-assigned severity
			// with a leading emoji (🛑 error / ⚠️
			// warning / ℹ️ info) for new findings,
			// "(prior)" placeholder for carried-over
			// and resolved. The carried-over /
			// resolved rows show the original finding
			// body (from the GitLab note), not a
			// re-rendered severity — the original
			// severity is visible by clicking
			// through to the (open or auto-resolved)
			// discussion.
			severity := r.Severity
			severityPrefix := ""
			if r.Status == StatusStillValid || r.Status == StatusResolved || r.Status == StatusOutOfScope {
				severity = "(prior)"
			} else {
				severityPrefix = severityEmoji(r.Severity) + " "
			}
			category := r.Category
			if r.Status == StatusStillValid || r.Status == StatusResolved || r.Status == StatusOutOfScope {
				category = "(prior)"
			}
			body := strings.TrimSpace(r.Body)
			// For resolved / out_of_scope, append the
			// LLM's rationale so the operator can
			// see WHY the prior finding was marked
			// resolved (without clicking through to
			// the now-collapsed thread).
			if r.Rationale != "" && (r.Status == StatusResolved || r.Status == StatusOutOfScope) {
				body = body + "<br><em>Resolved: " + strings.TrimSpace(r.Rationale) + "</em>"
			}
			// Markdown tables render newlines as a
			// literal space inside a cell; <br> is
			// the documented GitLab-Flavored
			// Markdown escape for an in-cell line
			// break.
			body = strings.ReplaceAll(body, "\r\n", "<br>")
			body = strings.ReplaceAll(body, "\n", "<br>")
			// Pipe would terminate the row;
			// backslash-escape.
			body = strings.ReplaceAll(body, "|", `\|`)
			fmt.Fprintf(&b, "| %s %s | %s%s | `%s` | %d | %s | %s |\n",
				r.Status.Emoji(), r.Status.DisplayLabel(),
				severityPrefix, severity, r.File, r.Line, category, body)
		}
	}
	// Trailing blank line then </details> — same
	// reason as the leading blank: GitLab's
	// HTML/Markdown boundary rules want whitespace
	// there.
	b.WriteString("\n</details>\n")
	return b.String()
}
