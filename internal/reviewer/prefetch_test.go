package reviewer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/inful/mreview/internal/gitlab"
)

// TestFetchMRAndDedupPrefetch pins the behaviour of
// pipeline phase 1 of Orchestrator.Run. Five table cases
// cover every shape the phase handles:
//
//   - same-SHA prior summary → returns a skip Result with
//     SkippedReason set and nil prep (short-circuit);
//   - different-SHA prior summary → returns a populated
//     reviewPrefetch so downstream phases can edit the
//     summary in place;
//   - --no-dedup → the phase never calls ListDiscussions
//     and prep's disc/prior/priorFindings stay nil;
//   - ListDiscussions soft-fails → no error returned, the
//     prep's prior is nil and the pipeline continues as a
//     fresh review;
//   - FetchMR hard-fails → the error is wrapped and
//     returned; nothing else is populated.
//
// End-to-end coverage of the skip and update paths (post
// / edit summary) remains in
// TestOrchestrator_EndToEnd_SkipSameCommit and
// TestOrchestrator_EndToEnd_EditPriorSummary. This test
// exists to pin the phase boundary introduced by the
// Run → fetchMRAndDedupPrefetch split so the contract
// can't drift without a failing test.
func TestFetchMRAndDedupPrefetch(t *testing.T) {
	const priorSummaryID = "d-prior-summary"
	const priorFindingID = "d-prior-finding"

	priorSummary := func(commit, findingsCSV string) gitlab.Discussion {
		body := fmt.Sprintf("<!-- mreview:commit=%s", commit)
		if findingsCSV != "" {
			body += fmt.Sprintf(" findings=%s", findingsCSV)
		}
		body += " -->"
		return gitlab.Discussion{
			ID: priorSummaryID,
			Notes: []gitlab.Note{{
				ID:     7000,
				Body:   body,
				Author: gitlab.User{Username: "mreview-bot"},
			}},
		}
	}

	priorFinding := func(file string, line int) gitlab.Discussion {
		return gitlab.Discussion{
			ID: priorFindingID,
			Notes: []gitlab.Note{{
				ID:     7001,
				Body:   "old inline finding",
				Author: gitlab.User{Username: "mreview-bot"},
				Position: &gitlab.NotePosition{
					NewPath: file,
					NewLine: int64(line),
				},
			}},
		}
	}

	mr := func(sha string) *gitlab.MergeRequest {
		return &gitlab.MergeRequest{
			IID:    42,
			SHA:    sha,
			Title:  "Test MR",
			Author: gitlab.User{Username: "alice"},
		}
	}

	type want struct {
		skipReason    string // empty = no skip; matching value required
		nilPrep       bool   // expect nil prep (error or skip path)
		priorFound    bool   // expect prep.prior != nil
		findingsCount int    // expected len(prep.priorFindings)
		wantListCalls int    // expected fakeGitLabClient.listCalls
	}

	type tc struct {
		name    string
		fake    *fakeGitLabClient
		noDedup bool
		botUser string
		want    want
		wantErr string // substring match; "" = no error expected
	}

	cases := []tc{
		{
			name: "same_sha_prior_returns_skip",
			fake: &fakeGitLabClient{
				mergeRequest: mr("abc123"),
				discussions:  []gitlab.Discussion{priorSummary("abc123", "")},
			},
			want: want{
				skipReason:    "already reviewed this commit",
				nilPrep:       true,
				wantListCalls: 1,
			},
		},
		{
			name: "different_sha_prior_populates_prep",
			fake: &fakeGitLabClient{
				mergeRequest: mr("new"),
				discussions: []gitlab.Discussion{
					priorSummary("old", priorFindingID),
					priorFinding("foo.go", 10),
				},
			},
			botUser: "mreview-bot",
			want: want{
				priorFound:    true,
				findingsCount: 1,
				wantListCalls: 1,
			},
		},
		{
			name: "no_dedup_skips_list_discussions",
			fake: &fakeGitLabClient{
				mergeRequest: mr("new"),
				discussions:  []gitlab.Discussion{priorSummary("old", "")},
			},
			noDedup: true,
			want: want{
				wantListCalls: 0,
			},
		},
		{
			name: "list_discussions_error_proceeds_with_fresh_review",
			fake: &fakeGitLabClient{
				mergeRequest: mr("new"),
				listError:    errors.New("network unreachable"),
			},
			want: want{
				wantListCalls: 1,
			},
		},
		{
			name: "fetch_mr_error_wraps_and_returns",
			fake: &fakeGitLabClient{
				fetchError: errors.New("401 unauthorized"),
			},
			want: want{
				nilPrep: true,
			},
			wantErr: "fetch MR",
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			o, err := New(Config{
				GitLab:      tt.fake,
				Runner:      &dummyRunner{},
				WorkDir:     "/tmp",
				BotUsername: tt.botUser,
				NoDedup:     tt.noDedup,
				Logger:      silentLogger(),
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			skip, prep, err := o.fetchMRAndDedupPrefetch(
				context.Background(), silentLogger(), "g/p", 42,
			)

			// Error path.
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q; got nil", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("expected error containing %q; got %v", tt.wantErr, err)
				}
				if !tt.want.nilPrep && prep != nil {
					t.Errorf("error path: expected nil prep; got %+v", prep)
				}
				if skip != nil {
					t.Errorf("error path: expected nil skip; got %+v", skip)
				}
				if got := tt.fake.listCalls; got != tt.want.wantListCalls {
					t.Errorf("ListDiscussions calls = %d; want %d", got, tt.want.wantListCalls)
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			// Skip path.
			if tt.want.skipReason != "" {
				if skip == nil {
					t.Fatalf("expected skip Result; got nil")
				}
				if skip.SkippedReason != tt.want.skipReason {
					t.Errorf("SkippedReason = %q; want %q", skip.SkippedReason, tt.want.skipReason)
				}
				if skip.MR == nil {
					t.Errorf("skip.MR should be populated")
				}
				if !tt.want.nilPrep {
					t.Errorf("skip path: expected nil prep; got %+v", prep)
				}
				if got := tt.fake.listCalls; got != tt.want.wantListCalls {
					t.Errorf("ListDiscussions calls = %d; want %d", got, tt.want.wantListCalls)
				}
				return
			}
			if skip != nil {
				t.Errorf("expected no skip; got %+v", skip)
			}

			// Normal path.
			if tt.want.nilPrep {
				t.Fatalf("expected non-nil prep; got nil")
			}
			if prep == nil {
				t.Fatalf("expected prep; got nil")
			}
			if prep.mr == nil {
				t.Errorf("prep.mr is nil")
			}
			if tt.want.priorFound != (prep.prior != nil) {
				t.Errorf("prior found = %v; want %v", prep.prior != nil, tt.want.priorFound)
			}
			if got := len(prep.priorFindings); got != tt.want.findingsCount {
				t.Errorf("priorFindings size = %d; want %d", got, tt.want.findingsCount)
			}
			if got := tt.fake.listCalls; got != tt.want.wantListCalls {
				t.Errorf("ListDiscussions calls = %d; want %d", got, tt.want.wantListCalls)
			}
		})
	}
}
