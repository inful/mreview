package reviewer

import (
	"github.com/inful/mreview/internal/gitlab"
)

// changeFileSource wraps gitlab.ChangeFile to satisfy
// diff.Source. The wrapper lives in this package (not in
// the gitlab package) so ChangeFile stays field-shaped for
// JSON unmarshalling. See internal/diff/chunk.go for the
// Source interface.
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

// pathIndex builds a path → ChangeFile map for quick
// lookups during inline-comment construction.
func pathIndex(changes []gitlab.ChangeFile) map[string]gitlab.ChangeFile {
	out := make(map[string]gitlab.ChangeFile, len(changes))
	for _, c := range changes {
		out[c.Path()] = c
	}
	return out
}

// buildInlineComment constructs the InlineComment for one
// finding. Same logic as the old internal/reviewer/post.go.
//
// Three cases:
//
//   - NewFile: target the NewLine on the new file path.
//   - DeletedFile: target OldLine on OldPath (no new
//     line to anchor against).
//   - default (modified or renamed): target NewLine; if
//     the file was renamed, also set OldPath so GitLab
//     shows the file history.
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
