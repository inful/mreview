package reviewer

import (
	"github.com/inful/mreview/internal/policy"
)

// applyPolicy runs the loaded policy against the agent's
// findings. Nil-safe: nil policy → pass-through with the
// agent-assigned severity as the verdict (and the
// HasError / HasWarning / HasInfo flags driven by that
// severity). Lives on *Orchestrator because the policy
// lives on the orchestrator's Config struct.
//
// Kept here (out of orchestrator.go) so the pipeline file
// stays a wiring diagram; the policy layer is one
// coherent unit.
func (o *Orchestrator) applyPolicy(in policy.Input) policy.Result {
	if o.cfg.Policy == nil {
		// No policy: pass through with agent-assigned
		// severity as the verdict.
		res := policy.Result{}
		for _, f := range in.Findings {
			res.Findings = append(res.Findings, policy.EnforcedFinding{
				File:     f.File,
				Line:     f.Line,
				Severity: f.Severity,
				Category: f.Category,
				Body:     f.Body,
				Verdict:  f.Severity,
				Reason:   "llm",
			})
			switch f.Severity {
			case policy.SeverityError:
				res.HasError = true
			case policy.SeverityWarning:
				res.HasWarning = true
			case policy.SeverityInfo:
				res.HasInfo = true
			}
		}
		return res
	}
	return o.cfg.Policy.Enforce(in)
}

// toPolicyFindings converts reviewer.Finding to
// policy.Finding. Lives here (not in the policy package)
// so the policy package doesn't import this package.
func toPolicyFindings(in []Finding) []policy.Finding {
	out := make([]policy.Finding, len(in))
	for i, f := range in {
		out[i] = policy.Finding{
			File:     f.File,
			Line:     f.Line,
			Severity: policy.Severity(f.Severity),
			Category: f.Category,
			Body:     f.Body,
		}
	}
	return out
}
