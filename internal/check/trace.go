package check

import "io/fs"

// How a request about one file was answered, as Options.Trace is told. Those
// starting with "whole check" did not take a check of the file alone.
const (
	answeredAtHand       = "whole check at hand"
	answeredByFileCheck  = "file check"
	answeredCanceled     = "canceled before an answer"
	wholeSmallUnit       = "whole check, unit too small"
	wholeNoEarlier       = "whole check, no earlier check to rank by"
	wholeEarlierLacking  = "whole check, earlier check incomplete"
	wholeDependency      = "whole check, a dependency changed"
	wholeOtherFiles      = "whole check, other files changed"
	wholeDeclarations    = "whole check, declarations changed"
	wholeObjectIdentity  = "whole check, dependency object identity"
	wholeFinishedFirst   = "whole check, finished first"
	wholeFileCheckFailed = "whole check, file check failed or incomplete"
)

// AnsweredByEarlierCheck is told to CountAnswer by a caller that answered
// from an Earlier.
const AnsweredByEarlierCheck = "the last check"

// NeedsWholePackage is told to CountAnswer by a caller that found the answer
// of a file check not to do.
const NeedsWholePackage = "whole check, a generic instance is ranked"

// SetTrace makes log the debug log: it is told how each request about one file
// was answered. It must be called before e is used.
func (e *Engine) SetTrace(log func(format string, args ...any)) { e.trace = log }

// SetStat makes stat stand in for os.Stat for the files and directories of
// packages, to answer from what is known to be unchanged. It must be called
// before e is used.
func (e *Engine) SetStat(stat func(path string) (fs.FileInfo, error)) { e.stat = stat }

// ReadFile returns path's content as a check would read it: the open
// document's, or what is on disk, read again only if Stat shows it changed.
// The caller must not modify it.
func (e *Engine) ReadFile(path string) ([]byte, error) { return e.readFile(path) }

// CountAnswer tells the debug log that a request about path, of the kind
// "file" or "ranked" (see GetFile, GetRanked) or "definition", was answered
// as outcome says, and how many requests of that kind have been so far.
func (e *Engine) CountAnswer(kind, path, outcome string) {
	if e.trace == nil {
		return
	}
	what := kind + " request: " + outcome
	e.mu.Lock()
	if e.answers == nil {
		e.answers = make(map[string]int)
	}
	e.answers[what]++
	n := e.answers[what]
	e.mu.Unlock()
	e.trace("check: %s (%d so far): %s", what, n, path)
}
