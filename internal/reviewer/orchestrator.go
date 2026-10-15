// Package reviewer orchestrates the end-to-end MR review
// pipeline. Migration step 3 of the architecture reset (#42)
// replaces the hand-rolled chunk-loop in the old reviewer.go
// with a harness-driven orchestrator; the orchestrator owns
// the lifecycle:
//
//  1. Fetch the MR + per-file diff from GitLab.
//  2. Chunk the diff via internal/diff.ChunkByFile.
//  3. Render the review prompt (system + user) via
//     internal/prompts.
//  4. Run the harness agent (Runner interface — production
//     wires HarnessRunner).
//  5. Parse the agent's JSON response into findings +
//     summary.
//  6. Apply policy (internal/policy from step 2). The
//     strongest verdict on any finding becomes the exit code
//     (ExitPolicy = 8).
//  7. Dedupe against existing GitLab discussions.
//  8. Post the summary note + inline discussions per
//     finding. Skip on `update` events so pushes don't pile
//     up stale summaries.
//
// The orchestrator owns no goroutines — caller-provided
// context controls cancellation.
package reviewer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/inful/mreview/internal/ci/artifact"
	"github.com/inful/mreview/internal/decision"
	"github.com/inful/mreview/internal/diff"
	"github.com/inful/mreview/internal/git"
	"github.com/inful/mreview/internal/gitlab"
	"github.com/inful/mreview/internal/policy"
	"github.com/inful/mreview/internal/prompts"
)

// Severity is the verdict the agent assigns to a finding, or
// the policy escalates it to. Same values as policy.Severity;
// duplicated here so this package doesn't pull in policy just
// for type references.
type Severity string

const (
	// SeverityInfo marks a non-blocking comment (nit,
	// suggestion).
	SeverityInfo Severity = "info"

	// SeverityWarning marks a real issue that should be
	// addressed before merge.
	SeverityWarning Severity = "warning"

	// SeverityError marks a blocker (broken behaviour,
	// policy violation).
	SeverityError Severity = "error"
)

// Finding is the shape the orchestrator consumes. Mirrors
// internal/llm.Finding's old shape; the field set is the
// minimum the GitLab inline-discussion payload needs.
type Finding struct {
	File       string   `json:"file"`
	Line       int      `json:"line"`
	Severity   Severity `json:"severity,omitempty"`
	Category   string   `json:"category,omitempty"`
	Body       string   `json:"body"`
	Suggestion string   `json:"suggestion,omitempty"`
}

// ReviewResponse is the JSON envelope the agent emits. Same
// shape the old internal/llm package used, extended with a
// PriorFindings array for the "is each prior finding still
// valid?" judgement (see PriorFindingStatus).
type ReviewResponse struct {
	Findings      []Finding            `json:"findings"`
	PriorFindings []PriorFindingStatus `json:"prior_findings"`
	Summary       string               `json:"summary"`
}

// Runner is what the orchestrator depends on for the LLM
// loop. Production wires HarnessRunner (which wraps
// harness's runtime.Runtime.RunSync); tests use FakeRunner
// to assert orchestrator behaviour without a real LLM.
type Runner interface {
	// RunSync sends the prompt and returns the agent's
	// textual response. Errors propagate; the orchestrator
	// maps them to typed exit codes.
	RunSync(ctx context.Context, system, user string) (string, error)
}

// Config is the orchestrator's constructor input.
type Config struct {
	GitLab      gitlabClient
	Runner      Runner
	WorkDir     string // repository root the harness runs against
	Policy      *policy.Policy
	BotUsername string
	DryRun      bool

	// Decision, when set, is called once per prior finding
	// AFTER the LLM verdict is computed. The decision API's
	// verdict is logged at debug level for an agreement
	// study; the LLM verdict is still canonical for the
	// actual resolve/keep behaviour. The spike wiring:
	// see internal/decision/adapter.go for the contract
	// and the follow-up plan (when agreement crosses a
	// threshold, default-enable the override; until then
	// this field is opt-in via the --decision-api CLI
	// flag). nil = no decision API configured.
	Decision decision.Runner

	// Artifacts carries the CI artifacts the central pipeline
	// produced before mreview ran (build log, test results,
	// lint, vulns). The orchestrator threads the set into
	// the user prompt so the agent sees them at startup.
	// Nil = no artifacts (dev / local CLI). The render
	// still produces the "all NOT AVAILABLE" block in that
	// case so the agent knows the artifacts are absent
	// rather than just missing.
	Artifacts *artifact.Set

	// DebugLLM, when true, prints the raw response from the
	// LLM (the text RunSync returns, before
	// ParseReviewResponse) to stderr with a clear separator.
	// Independent of --dry-run (which suppresses GitLab
	// side-effects) and --verbose (which raises the slog
	// level; DebugLLM writes raw bytes straight to stderr so
	// multi-line responses stay readable). False by default.
	DebugLLM bool

	// NoDedup disables the same-commit dedup. When false
	// (the default), the orchestrator looks for a prior
	// mreview summary on the MR; if its commit SHA matches
	// the current MR HEAD, the run short-circuits and the
	// LLM is never invoked. When true, every run goes
	// through the full pipeline and posts fresh — useful
	// after a prompt change or when the prior review was
	// wrong and a re-roll is desired. CI that requires an
	// audit trail of every run should set this to true.
	NoDedup bool

	Logger *slog.Logger
}

// Orchestrator is the new review orchestrator. Replaces
// the old Reviewer type; the migration is "drop the old,
// build the new, swap the call site."
type Orchestrator struct {
	cfg    Config
	logger *slog.Logger
}

// New builds the orchestrator. The Runner is required; nil
// is rejected.
func New(cfg Config) (*Orchestrator, error) {
	if cfg.GitLab == nil {
		return nil, errors.New("reviewer: Config.GitLab is required")
	}
	if cfg.Runner == nil {
		return nil, errors.New("reviewer: Config.Runner is required")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Orchestrator{cfg: cfg, logger: cfg.Logger}, nil
}

// Result is the orchestrator's return value. Same shape the
// old Reviewer.Result had; the GitLab layer that consumes
// this hasn't changed (it's still the postDiscussion +
// postSummary plumbing).
type Result struct {
	MR          *gitlab.MergeRequest
	Findings    []PostedFinding
	Summary     *gitlab.Note
	DedupeSize  int
	PolicyError bool // any error-verdict finding → exit 8
	PolicyWarn  bool

	// SkippedReason is non-empty when the orchestrator
	// short-circuited and didn't run the LLM. Today only one
	// path produces a skip: a prior mreview summary on the MR
	// already covers the current commit (see dedup logic in
	// Run). Future skip paths (e.g. dry-run-only mode) may
	// also set this.
	SkippedReason string
}

// PostedFinding records one inline-discussion post (or a
// skipped one) so the caller can log the outcome.
type PostedFinding struct {
	Finding Finding
	Skipped bool
	Reason  string
}

// Run executes the full review pipeline for one MR. The
// optional action parameter carries the GitLab MR action
// (open / reopen / update / close / merge) — passed only
// when the orchestrator runs from a webhook context. Empty
// means "called from the CLI directly" and behaves like
// `open`.
// Run executes the full review pipeline for one MR. project
// is either a string (GitLab URL slug, e.g. "group/project") or
// an int (numeric project ID); both are accepted by the
// underlying client-go SDK. In CI, the numeric ID is
// preferred because it sidesteps URL-encoding issues that
// some self-hosted NGINX configs have with the project path.
//
// The optional action parameter carries the GitLab MR action
// (open / reopen / update / close / merge) — passed only when
// the orchestrator runs from a webhook context. Empty means
// "called from the CLI directly" and behaves like `open`.
//
// The action is currently not branched on — the orchestrator
// always processes the MR the same way regardless of
// event type. Earlier code skipped the summary post on
// "update" (push) events; that skip was removed when the
// "edit existing summary in place" behaviour landed
// (the PUT-based edit doesn't bump the activity feed the
// way POST did, so the spam concern went away). The
// `action` parameter is kept on the signature for future
// event-aware behaviour and to preserve the public API.
//
// Run is a thin orchestrator: each numbered pipeline phase is
// a private method on *Orchestrator that takes the
// pipelineState and returns the next phase's input. New
// phases slot in between the numbered markers below. See
// fetchMRAndDedupPrefetch (phase 1), preflightWorkdir
// (phase 2), and the rest as they land.
func (o *Orchestrator) Run(ctx context.Context, project any, iid int, action ...string) (*Result, error) {
	_ = action // intentionally ignored today; see comment above

	logger := o.logger.With("run", "review", "project", project, "mr_iid", iid)

	// Phase 1: fetch MR + commit-level dedup. Returns a
	// pre-computed skip Result when the prior summary already
	// covers this commit; otherwise the pre-fetched prior
	// summary, prior findings, and discussion list.
	skip, prep, err := o.fetchMRAndDedupPrefetch(ctx, logger, project, iid)
	if err != nil {
		return nil, err
	}
	if skip != nil {
		return skip, nil
	}
	state := &runState{
		mr:            prep.mr,
		discs:         prep.discs,
		prior:         prep.prior,
		priorFindings: prep.priorFindings,
	}

	// Phase 2: workdir preflight. Branch sanity check +
	// tokensave branch pre-track. Both are side-effect-only
	// operations (log lines + a git CLI invocation) — they
	// never mutate the pipeline's input state, so no error
	// return value. Skipped when WorkDir is empty or the MR
	// has no source branch.
	o.preflightWorkdir(logger, state.mr)

	// Phase 3: fetch the per-file diff from GitLab and chunk
	// it for the prompt.
	if err := o.fetchChangesAndChunk(ctx, state, logger, project, iid); err != nil {
		return nil, err
	}

	// Phase 4: build the prompts, run the harness agent,
	// dump the raw response (when --debug-llm), parse the
	// JSON.
	if err := o.invokeAgent(ctx, state, logger); err != nil {
		return nil, err
	}

	// Phase 5: apply policy + file:line dedup. The phase
	// produces the coupled reviewDecisions struct that
	// every downstream phase reads from. See
	// applyPolicyAndDedup for the rationale.
	state.decisions, err = o.applyPolicyAndDedup(ctx, state, logger, project, iid)
	if err != nil {
		return nil, err
	}
	toPost := state.decisions.toPost
	policyRes := state.decisions.policyRes

	result := &Result{
		MR:          state.mr,
		Findings:    make([]PostedFinding, 0, len(toPost)),
		DedupeSize:  state.decisions.priorLocs.Size(),
		PolicyError: policyRes.HasError,
		PolicyWarn:  policyRes.HasWarning,
	}

	// Phase 6: classify the LLM's prior-findings verdict
	// into the state.priorActions bundle, and (when configured)
	// log the decision-API agreement per prior finding.
	// Side-effect only on the logger (no GitLab writes
	// here); returns state.priorActions so phase 7 (resolve) and
	// phase 9 (summary rows) can use it.
	state.priorActions = o.classifyPriorsAndLogAgreement(ctx, state, logger)

	// Phase 7: best-effort auto-resolve the prior findings
	// the LLM marked resolved or out_of_scope. Side-effect
	// only — no state changes, no error return. Done
	// BEFORE the summary post/edit so the resolve threads
	// collapse in the UI by the time the new summary
	// lands. Phase 6's priorActions.resolve slice is the
	// input; phase 9 (writeSummaryAndAssembleResult) reads
	// the same slice's statuses + rationale for the
	// summary table.
	o.resolvePriorFindings(ctx, state, logger, project, iid)

	// Phase 8: post inline findings (or record the
	// skipped/dry-run entries) and capture the discussion
	// IDs the summary marker needs. Both outcomes land on
	// state: postedFindings drives Result.Findings,
	// postedFindingIDs feeds phase 9's marker computation.
	state.postedFindings, state.postedFindingIDs, err = o.postInlineFindings(
		ctx, state, logger, project, iid,
	)
	if err != nil {
		return nil, err
	}
	result.Findings = state.postedFindings

	// Phase 9: build the summary rows, render the body,
	// post or edit the summary note (depending on
	// whether a prior summary exists), log completion,
	// assemble the final Result.
	return o.writeSummaryAndAssembleResult(ctx, state, logger, project, iid, result)
}

// applyPolicy runs the loaded policy against the agent's
// findings. Nil-safe: nil policy → pass-through with the
// agent's verdict as the final verdict.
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

// reviewPrefetch is the bundle of inputs the first
// pipeline phase produces for every subsequent phase.
// The struct is unexported because every field is
// significant only inside the orchestrator pipeline:
//
//   - mr: the merge request the rest of the pipeline acts on.
//   - discs: the discussions list the file:line dedup gate
//     re-reads (phase 5) plus the prior-finding resolve path
//     (phase 7) re-consults. Pre-fetched here so the pipeline
//     issues at most one ListDiscussions call per Run.
//   - prior: the prior summary marker, if any. The summary
//     write (phase 9) branches on prior != nil to edit in
//     place rather than post fresh.
//   - priorFindings: the prior inline findings the LLM is
//     asked to judge. Consumed by the prompt build (phase 4)
//     and the decision-API agreement log (phase 6).
type reviewPrefetch struct {
	mr            *gitlab.MergeRequest
	discs         []gitlab.Discussion
	prior         *PriorReview
	priorFindings []PriorFinding
}

// runState is the mutable scratch space a single Run
// shares across every pipeline phase. Each phase reads
// the inputs it needs and writes its own outputs; later
// phases consume those outputs.
//
// Field provenance:
//
//   - mr, discs, prior, priorFindings: populated by Run
//     from the phase-1 reviewPrefetch (which itself may be
//     nil-filled when NoDedup is set or ListDiscussions
//     soft-fails; downstream phases tolerate that).
//   - changes, chunks: phase 3 outputs.
//   - raw, resp: phase 4 outputs. raw is kept on state so
//     a future phase can reach the unparsed response; today
//     only resp is read downstream.
//   - decisions: phase 5 outputs.
//   - state.priorActions: phase 6 outputs.
//   - postedFindingIDs, postedFindings: phase 8 outputs.
//   - summaryNote: phase 9 output.
type runState struct {
	mr            *gitlab.MergeRequest
	discs         []gitlab.Discussion
	prior         *PriorReview
	priorFindings []PriorFinding

	changes []gitlab.ChangeFile
	chunks  []diff.Chunk

	raw  string
	resp *ReviewResponse

	decisions *reviewDecisions

	priorActions priorActions

	postedFindingIDs []string
	postedFindings   []PostedFinding
}

// reviewDecisions is the bundle phase 5 (applyPolicyAndDedup)
// produces. Three coupled outputs:
//
//   - policyRes: pass-through to Result.PolicyError / .PolicyWarn.
//   - priorLocs: pass-through to Result.DedupeSize; also used
//     by the file:line dedup itself.
//   - toPost: the post-dedup, post-policy list the orchestrator
//     actually posts to GitLab.
type reviewDecisions struct {
	policyRes policy.Result
	priorLocs *fileLineSet
	toPost    []Finding
}

// fetchMRAndDedupPrefetch is pipeline phase 1: fetch the MR
// and, when applicable, the discussion list, then decide
// whether to short-circuit on commit-level dedup.
//
// Returns:
//
//   - (skip, nil, nil) when the prior mreview summary on this
//     MR already covers the current commit. The pipeline
//     returns skip to the caller without running the LLM.
//   - (nil, prep, nil) for the normal case. prep carries the
//     inputs every downstream phase needs.
//   - (nil, nil, err) on a hard GitLab failure (FetchMR
//     error). A soft ListDiscussions failure is NOT an error:
//     the pre-fetch logs at debug level and the pipeline
//     proceeds with prior == nil (fresh review, same as
//     --no-dedup).
//
// The pre-fetched prior summary is also reused later as the
// "summary to edit in place" target when the prior's commit
// differs from the current MR HEAD; capturing it here means
// the bottom of Run doesn't need a second ListDiscussions
// call. Likewise the discussion list is reused for the
// file:line dedup gate (phase 5) — three consumers, one
// network round-trip.
//
// Skipped by --no-dedup (operator override: force a fresh
// run regardless, e.g. after a prompt change or when the
// prior review was wrong and a re-roll is desired). Also
// skipped when mr.SHA is empty: without an SHA we can't
// match a prior marker, and posting fresh against an MR
// with no head commit is a CI misconfiguration that should
// surface downstream, not here.
func (o *Orchestrator) fetchMRAndDedupPrefetch(
	ctx context.Context,
	logger *slog.Logger,
	project any,
	iid int,
) (skip *Result, prep *reviewPrefetch, err error) {
	mr, err := o.cfg.GitLab.FetchMR(ctx, project, iid)
	if err != nil {
		return nil, nil, fmt.Errorf("orchestrator: fetch MR: %w", err)
	}
	logger.Info("fetched MR", "title", mr.Title, "state", mr.State, "sha", mr.SHA)

	// Commit-level dedup: before any LLM work, look for a
	// prior mreview summary on this MR. If we find one with
	// the same commit SHA, this run is a no-op — the prior
	// review already represents this exact commit, and
	// re-running would burn tokens for no new information.
	//
	// If we find one with a DIFFERENT SHA, the source branch
	// has new commits since the prior run. We extract the
	// prior findings and pass them to the LLM as context;
	// the LLM is asked to mirror them in its `prior_findings`
	// response with a status (still_valid / resolved /
	// out_of_scope), which the orchestrator uses to decide
	// which prior discussions to keep open vs. auto-resolve.
	// The summary is EDITED in place (not posted fresh) so
	// the activity feed shows one mreview note per MR that
	// evolves over time, not a pile of stale summaries.
	var discs []gitlab.Discussion
	var prior *PriorReview
	var priorFindings []PriorFinding
	if !o.cfg.NoDedup && mr.SHA != "" {
		var derr error
		discs, derr = o.cfg.GitLab.ListDiscussions(ctx, project, iid)
		if derr != nil {
			logger.Debug("dedup pre-check failed; proceeding with fresh review",
				"err", derr.Error(),
			)
		} else {
			prior = FindPriorMReviewSummary(discs)
			logger.Debug("dedup: scanned existing discussions",
				"project", project, "iid", iid, "discussions", len(discs),
			)
		}
		if prior != nil {
			if prior.Commit == mr.SHA {
				logger.Info("review skipped: already reviewed this commit",
					"commit", mr.SHA,
					"prior_summary_id", prior.SummaryDiscussionID,
					"prior_findings", len(prior.FindingDiscussionIDs),
				)
				return &Result{
					MR:            mr,
					SkippedReason: "already reviewed this commit",
				}, nil, nil
			}
			// Different commit → run a fresh review AND
			// extract the prior findings so the LLM can
			// judge which are still valid vs. resolved by
			// the new changes. The prior summary will be
			// edited in place (not posted fresh) at the
			// bottom of Run; the prior findings will be
			// auto-resolved per the LLM's verdict.
			//
			// We use the same `discs` list for both the
			// prior-summary lookup and the prior-findings
			// extraction, so the dedup pre-check above
			// serves as a free prior-findings data fetch.
			priorFindings = extractPriorFindings(prior, discs, o.cfg.BotUsername)
			logger.Info("dedup: fresh review will run; prior findings extracted for LLM context",
				"prior_commit", prior.Commit,
				"new_commit", mr.SHA,
				"prior_summary_id", prior.SummaryDiscussionID,
				"prior_findings_total", len(prior.FindingDiscussionIDs),
				"prior_findings_authored", len(priorFindings),
			)
		}
	}

	return nil, &reviewPrefetch{
		mr:            mr,
		discs:         discs,
		prior:         prior,
		priorFindings: priorFindings,
	}, nil
}

// preflightWorkdir is pipeline phase 2: branch sanity check
// + tokensave branch pre-track. Pure side-effect (log lines
// + a best-effort git CLI invocation), so no return value.
//
// Two things happen, in order:
//
//  1. Compare the workdir's checked-out branch against the
//     MR's source branch. When they differ, log a WARN with
//     the remediation — the agent's tokensave_* calls will
//     serve the workdir's tree, not the MR's, and the agent
//     will burn its context budget trying to reconcile.
//
//  2. Run `tokensave branch add <branch>` against the
//     workdir, idempotent, so the agent's first tokensave_*
//     call doesn't append ~150 chars of "branch X is not
//     tracked" to every response. Across a 6-call review
//     that's ~900 tokens of pure headers.
//
// Both steps are wrapped in `WorkDir != "" && mr.SourceBranch
// != ""`. When the operator didn't set WorkDir or the MR has
// no source branch there's nothing to check; skip silently.
//
// Failure modes degrade to debug logs — neither check
// blocks the pipeline (see internal/git for the sentinel
// errors: ErrNoGit / ErrNotARepo / errBranchUnknown for the
// branch lookup, ErrNoTokensave for the pre-track). The
// block-CLI philosophy here is the same as phase 1: a
// review CLI never auto-mutates the operator's working tree,
// even when the operator clearly got it wrong.
func (o *Orchestrator) preflightWorkdir(logger *slog.Logger, mr *gitlab.MergeRequest) {
	if o.cfg.WorkDir == "" || mr.SourceBranch == "" {
		return
	}

	wcur, werr := git.CurrentBranch(o.cfg.WorkDir)
	switch {
	case errors.Is(werr, git.ErrNoGit):
		logger.Debug("skipping branch check: git not on PATH (production :latest image, or a non-debug local dev)")
	case errors.Is(werr, git.ErrNotARepo):
		logger.Debug("skipping branch check: workdir is not a git repository",
			"workdir", o.cfg.WorkDir,
		)
	case werr != nil:
		logger.Debug("branch check failed",
			"workdir", o.cfg.WorkDir,
			"err", werr.Error(),
		)
	case wcur == "":
		// Detached HEAD or uncommitted state — not a
		// "branch mismatch"; leave the operator alone.
		logger.Debug("workdir has no current branch (detached HEAD?)",
			"workdir", o.cfg.WorkDir,
		)
	case wcur != mr.SourceBranch:
		logger.Warn("workdir branch does not match MR source branch — tokensave will index and serve the wrong tree",
			"workdir", o.cfg.WorkDir,
			"workdir_branch", wcur,
			"mr_source_branch", mr.SourceBranch,
			"reason", "tokensave serve defaults to the workdir's checked-out branch; running the review against the wrong tree makes the agent's tokensave_* calls return data from a different revision than the diff",
			"remediation", fmt.Sprintf("git -C %s checkout %s", o.cfg.WorkDir, mr.SourceBranch),
		)
	}

	// Pre-track the MR's source branch in tokensave.
	// tokensave's `branch add` is idempotent, so re-tracking
	// on every run is cheap. Failure modes degrade gracefully
	// to a debug log (see internal/git for the sentinel
	// errors).
	if terr := git.EnsureBranchTracked(o.cfg.WorkDir, mr.SourceBranch); terr != nil {
		switch {
		case errors.Is(terr, git.ErrNoTokensave):
			logger.Debug("tokensave branch pre-track skipped: tokensave not on PATH")
		default:
			logger.Debug("tokensave branch pre-track failed",
				"workdir", o.cfg.WorkDir,
				"branch", mr.SourceBranch,
				"err", terr.Error(),
			)
		}
	}
}

// fetchChangesAndChunk is pipeline phase 3: pull the MR's
// per-file diff from GitLab and chunk it for the LLM
// prompt. Both outputs land on state because the
// downstream phases need them separately:
//
//   - state.changes is keyed by file path; the post-findings
//     phase uses it to look up file metadata (DiffRefs,
//     NewFile / DeletedFile) when building each inline
//     comment.
//   - state.chunks is the bounded list the prompt renderer
//     threads into the user prompt. The 200 KB cap matches
//     the documented default; making it operator-controlled
//     is a follow-up.
//
// The diff.Source adapter (changeFileSource) wraps each
// ChangeFile so it satisfies diff.Source without forcing a
// new field shape. The wrapper lives in this package so
// internal/diff never imports internal/gitlab.
//
// Failure modes wrap GitLab's error with the standard
// "orchestrator: …" prefix the rest of the pipeline uses,
// so callers' log/error formatting stays uniform.
func (o *Orchestrator) fetchChangesAndChunk(
	ctx context.Context,
	state *runState,
	logger *slog.Logger,
	project any,
	iid int,
) error {
	changes, err := o.cfg.GitLab.FetchChanges(ctx, project, iid)
	if err != nil {
		return fmt.Errorf("orchestrator: fetch changes: %w", err)
	}
	logger.Info("fetched changes", "files", len(changes))

	srcs := make([]diff.Source, len(changes))
	for i := range changes {
		srcs[i] = changeFileSource{cf: &changes[i]}
	}
	chunks, err := diff.ChunkByFile(srcs, 200_000) // 200KB default
	if err != nil {
		return fmt.Errorf("orchestrator: chunk diff: %w", err)
	}
	logger.Info("chunked diff", "chunks", len(chunks))

	state.changes = changes
	state.chunks = chunks
	return nil
}

// invokeAgent is pipeline phase 4: build the prompts, run
// the harness agent, optionally dump the raw response to
// stderr, then parse the JSON envelope.
//
// Three outputs land on state:
//
//   - state.raw is kept for downstream debug / future
//     "save full transcript" plumbing; today nothing
//     reads it but a future phase might.
//   - state.resp is the parsed ReviewResponse every
//     downstream phase operates on (policy input, dedup
//     gate, prior-classify, summary body).
//
// The DebugLLM dump fires BEFORE parsing — when the
// parser rejects the response, the operator sees exactly
// what the model emitted (full reasoning + the malformed
// JSON), not just the parser's complaint. Independent of
// slog level (the body can be multi-MB and is meant for
// raw debugging) and of --dry-run (which only suppresses
// GitLab side-effects, not the dump).
//
// Parse error wraps the underlying message without an
// extra "parse: " prefix — see ParseReviewResponse's
// docstring for the rationale.
func (o *Orchestrator) invokeAgent(
	ctx context.Context,
	state *runState,
	logger *slog.Logger,
) error {
	mr := state.mr

	meta := prompts.ReviewMetadata{
		IID:          int64(mr.IID),
		Title:        mr.Title,
		Description:  mr.Description,
		Author:       mr.Author.Username,
		SourceBranch: mr.SourceBranch,
		TargetBranch: mr.TargetBranch,
	}

	artifactSet := o.cfg.Artifacts
	if artifactSet == nil {
		// Empty set — the prompt still renders the artifact
		// block with all "NOT AVAILABLE" markers so the agent
		// can distinguish "no artifacts configured" from
		// "missing artifacts that should have been here".
		artifactSet = &artifact.Set{}
	}

	// Convert the reviewer's PriorFinding (which carries
	// GitLab plumbing) to the prompts-package PriorFinding
	// (which doesn't import internal/gitlab). The
	// conversion drops the GitLab IDs — the LLM doesn't
	// need them, the orchestrator keeps them on the
	// reviewer-side copy for resolve-after-the-fact.
	promptPrior := make([]prompts.PriorFinding, len(state.priorFindings))
	for i, pf := range state.priorFindings {
		promptPrior[i] = prompts.PriorFinding{
			File:       pf.File,
			Line:       pf.Line,
			Severity:   "",
			Category:   "",
			Body:       pf.Body,
			Suggestion: pf.Suggestion,
		}
	}

	userPrompt := prompts.ReviewUserPrompt(meta, state.chunks, *artifactSet, promptPrior)
	logger.Info("running review agent",
		"system_prompt_bytes", len(prompts.ReviewSystemPrompt()),
		"user_prompt_bytes", len(userPrompt),
	)

	raw, err := o.cfg.Runner.RunSync(ctx, prompts.ReviewSystemPrompt(), userPrompt)
	if err != nil {
		return fmt.Errorf("orchestrator: runner: %w", err)
	}

	if o.cfg.DebugLLM {
		body := raw
		if body == "" {
			body = "(empty response)"
		}
		fmt.Fprintf(os.Stderr,
			"\n=== mreview --debug-llm: raw LLM response (mr=%d, %d bytes) ===\n%s\n=== end --debug-llm ===\n",
			mr.IID, len(raw), body,
		)
	}

	resp, err := ParseReviewResponse(raw)
	if err != nil {
		return fmt.Errorf("orchestrator: parse: %w", err)
	}

	state.raw = raw
	state.resp = &resp
	return nil
}

// applyPolicyAndDedup is pipeline phase 5: turn the LLM's
// raw findings into the post-dedup, post-policy list the
// orchestrator actually posts to GitLab.
//
// Two coupled operations happen here:
//
//   - Policy application: rewrite severity / add synthetic
//     rules per the operator's policy.yaml. Pure function
//     (o.cfg.Policy may be nil → pass-through with the
//     LLM's verdict as the verdict).
//   - File:line dedup against UNRESOLVED prior findings.
//     The prior discussion list was prefetched in phase 1
//     (so commit-level dedup could scan it); if phase 1
//     didn't fetch (--no-dedup, or soft-fail), the lazy
//     fetch here reuses state.discs so the rest of the
//     pipeline still gets a single discussions list.
//
// Outputs land on state.decisions (one bundle) because
// every consumer of policyRes / priorLocs / toPost wants
// the same triad:
//
//   - policyRes feeds Result.PolicyError / .PolicyWarn and
//     the policy-error exit-code branch.
//   - priorLocs is the file:line set the dedup built; its
//     size populates Result.DedupeSize.
//   - toPost is the final list the post-findings phase
//     walks.
//
// The dedup post-condition: toPost is a strict subset of
// the LLM's findings (less the dropped file:line
// collisions). The phase never POSTS anything itself —
// it's pure analysis; writes happen in phase 8.
func (o *Orchestrator) applyPolicyAndDedup(
	ctx context.Context,
	state *runState,
	logger *slog.Logger,
	project any,
	iid int,
) (*reviewDecisions, error) {
	policyInput := policy.Input{
		Findings: toPolicyFindings(state.resp.Findings),
	}
	policyRes := o.applyPolicy(policyInput)
	logger.Info("policy applied",
		"findings", len(policyRes.Findings),
		"synthetics", len(policyRes.Synthetics),
		"has_error", policyRes.HasError,
	)

	// Dedupe against existing discussions. The dedup gate is
	// file:line against UNRESOLVED prior findings — see the
	// comment on file_line_dedup.go for the rationale. A
	// prior finding that the operator already resolved (or
	// that an earlier mreview run marked obsolete) is NOT in
	// the set; we want the LLM to be free to surface a new
	// finding at the same location if one really exists.
	//
	// If we already fetched `state.discs` above (for the
	// commit-level dedup), reuse that list. Otherwise
	// (NoDedup set, or the prior-fetch failed) make the
	// call now. Either way, the same `state.discs` list is
	// also used later to resolve the prior findings the LLM
	// marks resolved / out_of_scope.
	if state.discs == nil {
		var derr error
		state.discs, derr = o.cfg.GitLab.ListDiscussions(ctx, project, iid)
		if derr != nil {
			logger.Warn("dedupe fetch failed; proceeding without dedupe", "err", derr.Error())
			state.discs = nil
		}
	}
	priorLocs := findPriorFindingLocations(state.discs, o.cfg.BotUsername)
	logger.Info("dedupe set built (file:line, unresolved prior)",
		"size", priorLocs.Size(),
	)
	toPost := dedupFindingsByFileLine(policyRes.Findings, priorLocs, logger)

	return &reviewDecisions{
		policyRes: policyRes,
		priorLocs: priorLocs,
		toPost:    toPost,
	}, nil
}

// classifyPriorsAndLogAgreement is pipeline phase 6:
//
//  1. Group the LLM's prior_findings verdict into the
//     priorActions bundle (carryOver vs. resolve buckets),
//     joined back to the reviewer.PriorFinding by
//     (file, line) so the GitLab IDs survive.
//  2. When Config.Decision is non-nil, call the decision
//     adapter once per prior finding and log the verdict
//     at debug level. Observability-only for the spike
//     agreement study — the LLM verdict is still canonical
//     for the actual resolve/keep behavior.
//
// Pure local mutation: writes to logger and to the
// returned priorActions. No GitLab writes happen here;
// phase 7 (resolvePriorFindings) reads the resolve slice
// from the returned bundle to drive the actual API calls.
//
// The default (LLM-only) path returns priorActions with
// the LLM verdict and skips the agreement loop entirely.
func (o *Orchestrator) classifyPriorsAndLogAgreement(
	ctx context.Context,
	state *runState,
	logger *slog.Logger,
) priorActions {
	// Process the LLM's `prior_findings` response: classify
	// each prior finding as keep (still_valid), resolve
	// (resolved), or resolve+out-of-scope (out_of_scope).
	// Anything the LLM didn't mention is treated as
	// still_valid (the safe default — the LLM's silence
	// shouldn't trigger an auto-resolve the operator didn't
	// ask for).
	actions := classifyPriorFindings(state.resp.PriorFindings, state.priorFindings, logger)

	// Decision-API agreement log. When Config.Decision is
	// set, call it for each prior finding and log the
	// verdict at debug level. The LLM verdict is still
	// canonical — this is observability for the spike
	// agreement study, not a behaviour change. The follow-up
	// will: (a) collect these logs into agreement stats, (b)
	// when agreement is high, default-enable the override
	// path, (c) add a confidence threshold below which we
	// fall back to the LLM verdict. Today: log only.
	if o.cfg.Decision != nil {
		for _, pf := range state.priorFindings {
			ctxCall, cancel := context.WithTimeout(ctx, 10*time.Second)
			dec, derr := o.cfg.Decision.ClassifyPrior(ctxCall, decision.PriorInput{
				File:      pf.File,
				Line:      pf.Line,
				PriorBody: pf.Body,
			})
			cancel()
			if derr != nil {
				logger.Debug("decision API classify failed; using LLM verdict",
					"file", pf.File,
					"line", pf.Line,
					"err", derr.Error(),
				)
				continue
			}
			logger.Debug("decision API verdict",
				"file", pf.File,
				"line", pf.Line,
				"decision_status", string(dec.Status),
				"decision_confidence", dec.Confidence,
				"decision_probs", fmt.Sprintf("%v", dec.Probs),
			)
		}
	}

	return actions
}

// resolvePriorFindings is pipeline phase 7: best-effort
// auto-resolve of the prior findings the LLM marked
// resolved or out_of_scope. Walks state.priorActions.resolve
// (produced by phase 6) and calls GitLab.ResolveDiscussion
// on each.
//
// Two design choices:
//
//   - Best-effort by design: a 404 (the discussion was
//     already deleted out-of-band) or any other error
//     logs at warn and moves on. The rest of the review
//     still posts. Auto-resolving is an optimisation, not
//     a correctness gate.
//   - Done BEFORE the summary post/edit so the resolve
//     threads collapse in the UI by the time the new
//     summary lands.
//
// Side-effect only — no state changes, no error return.
// ResolveDiscussion takes a string project identifier,
// not the any-typed `project` Run received; the
// string-slug fallback below silently skips when the
// caller passed a numeric project ID. The skip is logged
// at warn so an operator running with --repo-id sees
// the diagnostic.
func (o *Orchestrator) resolvePriorFindings(
	ctx context.Context,
	state *runState,
	logger *slog.Logger,
	project any,
	iid int,
) {
	if o.cfg.DryRun {
		return
	}
	for _, pf := range state.priorActions.resolve {
		projStr, ok := project.(string)
		if !ok {
			logger.Warn("prior-finding resolve skipped: project must be a string slug, got %T", project)
			continue
		}
		if err := o.cfg.GitLab.ResolveDiscussion(ctx, projStr, iid, pf.DiscussionID); err != nil {
			logger.Warn("prior-finding resolve failed",
				"discussion_id", pf.DiscussionID,
				"file", pf.File, "line", pf.Line,
				"err", err.Error(),
			)
		}
	}
}

// postInlineFindings is pipeline phase 8: post the
// post-dedup, post-policy list to GitLab as inline
// discussions. Captures the new discussion IDs into
// state.postedFindingIDs so phase 9 can reference them
// in the summary marker, and the PostedFinding outcome
// list into state.postedFindings so Run can populate
// Result.Findings.
//
// Two adjacent design choices:
//
//   - Skip-vs-fail: a single failed post logs at warn and
//     continues; the result is recorded as a PostedFinding
//     with Skipped=true. The review still posts its
//     summary. The dedup set (built in phase 5) ensures
//     a failed post won't be silently retried by the next
//     run — file:line collisions with a still-prior
//     finding would skip the re-post, so a transient
//     network blip is a real silent loss unless the
//     operator reruns after waiting. That's a known
//     trade-off; a retry-once wrapper would change it.
//   - Dry-run: every entry is recorded with Skipped=true
//     and Reason="dry-run", so the dry-run path still
//     produces a populated Result.Findings for the
//     caller to log or assert on.
//
// Returns postedFindings, postedIDs, and a wrapped
// error on the rare case where the GitLab transport
// itself errors (not the per-finding call — that logs
// and continues). Today no path returns an error, but
// the signature reserves the option for future
// coupling (e.g. an explicit "stop on N failures"
// operator flag).
func (o *Orchestrator) postInlineFindings(
	ctx context.Context,
	state *runState,
	logger *slog.Logger,
	project any,
	iid int,
) ([]PostedFinding, []string, error) {
	toPost := state.decisions.toPost
	index := pathIndex(state.changes)

	posted := make([]PostedFinding, 0, len(toPost))
	var ids []string

	for _, f := range toPost {
		meta := changeMetaFor(index, f.File)
		cmt := buildInlineComment(meta, f)
		if o.cfg.DryRun {
			posted = append(posted, PostedFinding{Finding: f, Skipped: true, Reason: "dry-run"})
			continue
		}
		disc, err := o.cfg.GitLab.PostDiscussion(ctx, project, iid, state.mr.DiffRefs, cmt)
		if err != nil {
			logger.Warn("inline post failed", "file", f.File, "line", f.Line, "err", err.Error())
			posted = append(posted, PostedFinding{Finding: f, Skipped: true, Reason: err.Error()})
			continue
		}
		// Capture the discussion ID so the summary
		// marker (written below) can reference it.
		// Without this, the next mreview run can
		// detect "prior summary at this SHA" but cannot
		// resolve the prior inline findings when the
		// SHA advances.
		if disc != nil {
			ids = append(ids, disc.ID)
		}
		posted = append(posted, PostedFinding{Finding: f})
	}
	return posted, ids, nil
}

// writeSummaryAndAssembleResult is pipeline phase 9:
// the final step that builds the summary table, posts
// or edits the summary note, logs "review complete",
// and returns the assembled Result. The phase is the
// only one that constructs the Note handle in
// Result.Summary; every other field of Result is
// pre-populated by Run (MR / DedupeSize / PolicyError /
// PolicyWarn) or phase 8 (Findings).
//
// Two paths:
//
//   - Prior summary exists → PUT the prior note with the
//     new body (one round-trip; GitLab's activity feed
//     isn't bumped, which is why the "edit-in-place"
//     pattern was chosen over post-fresh in commit
//     history).
//   - No prior → POST a fresh note (one round-trip).
//
// Both paths use renderSummary to build the same body
// shape. The body length grows monotonically with
// finding count, but renderSummary's <details> collapse
// keeps the human-readable summary visible without
// forcing operators to scroll past a long table.
//
// Skipped on --dry-run: no findings were posted, so the
// summary body would be empty, and we don't want a real
// post-of-an-empty-summary trailing the dry-run.
//
// The "review complete" log line is the operator's
// confirmation the whole pipeline succeeded end-to-end.
// It carries three counters that mirror state.postedFindingIDs
// + state.priorActions so the operator can grep the JSON
// log for run-completion events and correlate them with
// later MR activity.
func (o *Orchestrator) writeSummaryAndAssembleResult(
	ctx context.Context,
	state *runState,
	logger *slog.Logger,
	project any,
	iid int,
	result *Result,
) (*Result, error) {
	// Build the unified rows for the summary table:
	//   1. New findings (post this run)
	//   2. Carried-over prior findings (the LLM said still_valid)
	//   3. Resolved prior findings (the LLM said resolved or
	//      out_of_scope; included for the operator's history)
	// Display order: new first, then carried-over, then
	// resolved. Within each group, sort by file:line for
	// stable rendering across runs.
	resolvedEntries := make([]priorResolvedEntry, len(state.priorActions.resolve))
	for i, pf := range state.priorActions.resolve {
		resolvedEntries[i] = priorResolvedEntry{
			Finding:   pf,
			Status:    state.priorActions.resolveStatuses[i],
			Rationale: state.priorActions.resolveRationale[i],
		}
	}
	rows := buildSummaryRows(state.decisions.toPost, state.priorActions.carryOver, resolvedEntries)

	// Marker finding-IDs: the next run's "prior findings"
	// are the inline discussions still open after this
	// run, i.e. the new IDs we just posted + the
	// carried-over IDs (the resolved IDs are
	// auto-collapsed, so the next run's prior-set
	// shouldn't see them as still-open).
	markerFindingIDs := append(state.priorActions.carryOverIDs, state.postedFindingIDs...)

	// Write the summary: edit-in-place when a prior
	// exists, post-fresh otherwise. One round-trip in
	// either case. Skipped on dry-run (no findings
	// were posted, so the body would be empty; the
	// dry-run path is for testing the orchestrator
	// without side effects, not for producing a real
	// summary).
	if !o.cfg.DryRun {
		body := renderSummary(state.mr, state.resp.Summary, rows, markerFindingIDs)
		if state.prior != nil && state.prior.SummaryDiscussionID != "" {
			// Edit in place. We need the note ID (not
			// the discussion ID); look it up from the
			// prior discussion's first note.
			priorNoteID := int64(0)
			for _, d := range state.discs {
				if d.ID == state.prior.SummaryDiscussionID && len(d.Notes) > 0 {
					priorNoteID = d.Notes[0].ID
					break
				}
			}
			if priorNoteID > 0 {
				edited, err := o.cfg.GitLab.EditSummary(ctx, project, iid, priorNoteID, body)
				if err != nil {
					logger.Warn("summary edit failed", "err", err.Error())
				} else {
					result.Summary = edited
				}
			} else {
				logger.Warn("summary edit skipped: prior note ID not found",
					"prior_summary_id", state.prior.SummaryDiscussionID,
				)
			}
		} else {
			note, err := o.cfg.GitLab.PostSummary(ctx, project, iid, body)
			if err != nil {
				logger.Warn("post summary failed", "err", err.Error())
			} else {
				result.Summary = note
			}
		}
	}

	logger.Info("review complete",
		"new_findings_posted", len(state.postedFindingIDs),
		"prior_findings_carried_over", len(state.priorActions.carryOver),
		"prior_findings_resolved", len(state.priorActions.resolve),
	)

	return result, nil
}

// toPolicyFindings converts reviewer.Finding to policy.Finding.
// Lives here (not in the policy package) so the policy package
// doesn't import this package.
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

// ParseReviewResponse and the JSON-extraction helpers
// (stripFences, extractFirstJSON) live in parse.go. The
// parse layer keeps three fallback paths in order:
// (1) whole body is JSON, (2) body wrapped in a single
// ```json ... ``` fence, (3) the first balanced { ... }
// object embedded in reasoning prose. Path 3 is the
// safety net for the 2026-10-07 production log: smaller
// local models (qwen2.5-coder:7b) emit inline reasoning
// before the final JSON, and the canonical "no prose"
// system prompt rule doesn't reliably suppress that.

// changeFileSource wraps gitlab.ChangeFile to satisfy
// diff.Source. The wrapper lives here (not in the gitlab
// package) so ChangeFile stays field-shaped for JSON
// unmarshalling. See internal/diff/chunk.go for the Source
// interface.
type changeFileSource struct{ cf *gitlab.ChangeFile }

func (s changeFileSource) Diff() string    { return s.cf.Diff }
func (s changeFileSource) OldPath() string { return s.cf.OldPath }
func (s changeFileSource) NewPath() string { return s.cf.NewPath }
func (s changeFileSource) IsNew() bool     { return s.cf.NewFile }
func (s changeFileSource) IsDeleted() bool { return s.cf.DeletedFile }
func (s changeFileSource) IsRenamed() bool { return s.cf.RenamedFile }
func (s changeFileSource) Path() string    { return s.cf.Path() }

// changeMetaFor looks up the change metadata for file in
// changes. Returns zero-value when not found (defensive —
// should not happen post-filter).
func changeMetaFor(index map[string]gitlab.ChangeFile, file string) gitlab.ChangeFile {
	if v, ok := index[file]; ok {
		return v
	}
	return gitlab.ChangeFile{}
}

// pathIndex builds a path → ChangeFile map for quick lookups
// during inline-comment construction.
func pathIndex(changes []gitlab.ChangeFile) map[string]gitlab.ChangeFile {
	out := make(map[string]gitlab.ChangeFile, len(changes))
	for _, c := range changes {
		out[c.Path()] = c
	}
	return out
}

// buildInlineComment constructs the InlineComment for one
// finding. Same logic as the old internal/reviewer/post.go.
func buildInlineComment(meta gitlab.ChangeFile, f Finding) gitlab.InlineComment {
	cmt := gitlab.InlineComment{
		File:       f.File,
		Body:       f.Body,
		Suggestion: f.Suggestion,
	}

	switch {
	case meta.NewFile:
		cmt.NewLine = f.Line
	case meta.DeletedFile:
		cmt.OldPath = meta.OldPath
		cmt.OldLine = f.Line
	default:
		cmt.NewLine = f.Line
		if meta.OldPath != "" && meta.OldPath != meta.NewPath {
			cmt.OldPath = meta.OldPath
		}
	}
	return cmt
}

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

// renderSummary is the human-readable verdict the orchestrator
// posts (or edits in place) as a single MR-level note. Kept
// here for now; a future PR may move it into internal/prompts
// for templating parity with the system prompt.
//
// The Findings section is rendered as a Markdown table
// (Status, Severity, File, Line, Category, Description) with
// each row's status driving a leading emoji. The Status
// column is the new piece: it tells the operator at a
// glance which findings are new since the last run, which
// were carried over (still valid in the new diff), and
// which were resolved by the new changes. A table rather
// than a bullet list (the older form) so each finding
// keeps its own line in GitLab's rendering and multi-line
// bodies stay readable via in-cell `<br>` separators.
//
// The whole table is wrapped in GitLab-Flavored Markdown's
// <details> collapsible block, with the row count in the
// <summary>. Default GitLab rendering collapses the body of
// the comment to a single click-to-expand row, which keeps
// the human-readable summary at top without a long table
// pushing it off-screen on MRs with many findings. Reviewers
// who want the table click the summary; the summary itself
// is always visible.
//
// Body escaping: pipe characters in the body would otherwise
// terminate the table row; backslash-escape them. Newlines
// inside bodies become `<br>` so each sentence keeps its
// own visual line inside the table cell.
//
// Dedup marker: when mr.SHA is non-empty, the body is
// preceded by a hidden HTML comment carrying the commit SHA
// and the inline-finding discussion IDs that this run
// considers "live" (new + carried-over — resolved findings
// are auto-collapsed and don't need to be tracked by the
// next run). The next mreview run on this MR reads the
// marker to (1) skip if the SHA matches, or (2) extract the
// prior findings for the LLM to evaluate if the SHA
// differs. The marker is invisible in GitLab's rendered
// view. See marker.go (FormatMarkerLine / ParseMarkerLine)
// for the wire format.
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
	// Wrap the findings in <details> so the table collapses
	// by default. The blank line between <summary> and the
	// table is required — GitLab's markdown parser only
	// recognises a markdown table when it follows an empty
	// line, even inside an HTML block.
	fmt.Fprintf(&b, "<details>\n<summary>Findings (%d)</summary>\n\n", len(rows))
	if len(rows) == 0 {
		b.WriteString("No issues found.\n")
	} else {
		b.WriteString("| Status | Severity | File | Line | Category | Description |\n")
		b.WriteString("|--------|----------|------|-----:|----------|-------------|\n")
		for _, r := range rows {
			// Severity column: LLM-assigned severity with
			// a leading emoji (🛑 error / ⚠️ warning /
			// ℹ️ info) for new findings, "(prior)"
			// placeholder for carried-over and resolved.
			// The carried-over / resolved rows show the
			// original finding body (from the GitLab
			// note), not a re-rendered severity — the
			// original severity is visible by clicking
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
			// For resolved / out_of_scope, append the LLM's
			// rationale so the operator can see WHY the
			// prior finding was marked resolved (without
			// clicking through to the now-collapsed thread).
			if r.Rationale != "" && (r.Status == StatusResolved || r.Status == StatusOutOfScope) {
				body = body + "<br><em>Resolved: " + strings.TrimSpace(r.Rationale) + "</em>"
			}
			// Markdown tables render newlines as a literal space
			// inside a cell; <br> is the documented GitLab-Flavored
			// Markdown escape for an in-cell line break.
			body = strings.ReplaceAll(body, "\r\n", "<br>")
			body = strings.ReplaceAll(body, "\n", "<br>")
			// Pipe would terminate the row; backslash-escape.
			body = strings.ReplaceAll(body, "|", `\|`)
			fmt.Fprintf(&b, "| %s %s | %s%s | `%s` | %d | %s | %s |\n",
				r.Status.Emoji(), r.Status.DisplayLabel(),
				severityPrefix, severity, r.File, r.Line, category, body)
		}
	}
	// Trailing blank line then </details> — same reason as
	// the leading blank: GitLab's HTML/Markdown boundary
	// rules want whitespace there.
	b.WriteString("\n</details>\n")
	return b.String()
}

// harnessRunner is the production Runner — wraps
// harness's runtime.Runtime. Defined in a separate file so
// this file stays focused on the orchestrator pipeline.
var _ Runner = (*harnessRunner)(nil)
