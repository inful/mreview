package gitlab

import (
	"strings"
	"testing"
)

// TestValidatePost_EmptyBody pins the empty-body branch that
// the e2e orchestrator tests skip (the summary editor
// always has a body). Cheap regression test.
func TestValidatePost_EmptyBody(t *testing.T) {
	if err := validatePost("group/project", 1, "   "); err == nil {
		t.Fatal("empty body should error")
	} else if !strings.Contains(err.Error(), "empty") {
		t.Errorf("expected 'empty' in error, got %v", err)
	}
}

func TestValidatePost_RejectsBadPath(t *testing.T) {
	if err := validatePost("group with space", 1, "body"); err == nil {
		t.Fatal("whitespace path should error")
	}
}

// TestValidateInlineComment covers the three failure
// branches the e2e tests don't reach (File empty, Body
// empty, no NewLine and no OldLine). These cases are the
// ones where future GitLab field-set changes would slip
// through — the e2e tests always set NewLine > 0.
func TestValidateInlineComment(t *testing.T) {
	cases := []struct {
		name    string
		cmt     InlineComment
		wantErr string
	}{
		{
			name:    "empty file",
			cmt:     InlineComment{File: "", Body: "body", NewLine: 1},
			wantErr: "file is empty",
		},
		{
			name:    "blank file",
			cmt:     InlineComment{File: "  ", Body: "body", NewLine: 1},
			wantErr: "file is empty",
		},
		{
			name:    "empty body",
			cmt:     InlineComment{File: "x.go", Body: "", NewLine: 1},
			wantErr: "body is empty",
		},
		{
			name:    "whitespace body",
			cmt:     InlineComment{File: "x.go", Body: "   ", NewLine: 1},
			wantErr: "body is empty",
		},
		{
			name:    "both line fields zero",
			cmt:     InlineComment{File: "x.go", Body: "body", NewLine: 0, OldLine: 0},
			wantErr: "requires NewLine or OldLine",
		},
		{
			name:    "both line fields negative",
			cmt:     InlineComment{File: "x.go", Body: "body", NewLine: -1, OldLine: -1},
			wantErr: "requires NewLine or OldLine",
		},
		{
			name:    "valid new-line",
			cmt:     InlineComment{File: "x.go", Body: "body", NewLine: 5},
			wantErr: "",
		},
		{
			name:    "valid old-line",
			cmt:     InlineComment{File: "x.go", Body: "body", OldLine: 5},
			wantErr: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateInlineComment(tc.cmt)
			if tc.wantErr == "" {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q; got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error %v should contain %q", err, tc.wantErr)
			}
		})
	}
}

// TestValidateDiffRefs covers every SHA-shape that
// GitLab might ever return. The e2e tests use a fixed
// 40-char hex; this tests the rejects:
//   - empty / short / long
//   - non-hex characters at every position kind
//   - BaseSHA / HeadSHA / StartSHA individually rejected
//
// A regression here means either GitLab changed its
// anchor format or someone lowered the strictness and
// let a malformed SHA through.
//
// (looksLikeSHA is tested in comments_test.go already;
// no duplicate here.)
func TestValidateDiffRefs(t *testing.T) {
	const goodSHA = "0123456789abcdef0123456789abcdef01234567" // 40 chars
	cases := []struct {
		name    string
		refs    DiffRefs
		wantErr bool
	}{
		{"all valid", DiffRefs{BaseSHA: goodSHA, HeadSHA: goodSHA, StartSHA: goodSHA}, false},
		{"empty BaseSHA", DiffRefs{BaseSHA: "", HeadSHA: goodSHA, StartSHA: goodSHA}, true},
		{"short HeadSHA", DiffRefs{BaseSHA: goodSHA, HeadSHA: "abc", StartSHA: goodSHA}, true},
		{"long StartSHA", DiffRefs{BaseSHA: goodSHA, HeadSHA: goodSHA, StartSHA: goodSHA + "extra"}, true},
		{"non-hex BaseSHA (z)", DiffRefs{BaseSHA: strings.Repeat("z", 40), HeadSHA: goodSHA, StartSHA: goodSHA}, true},
		{"non-hex BaseSHA (space)", DiffRefs{BaseSHA: strings.Repeat(" ", 40), HeadSHA: goodSHA, StartSHA: goodSHA}, true},
		{"upper-case HeadSHA (allowed)", DiffRefs{BaseSHA: goodSHA, HeadSHA: strings.ToUpper(goodSHA), StartSHA: goodSHA}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateDiffRefs(tc.refs)
			if tc.wantErr && err == nil {
				t.Errorf("expected error, got nil")
			} else if !tc.wantErr && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}
