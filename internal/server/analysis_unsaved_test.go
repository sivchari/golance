package server

import "testing"

// TestAnalysis_UnsavedDeclarationChangeRunsImportersAgain covers an open
// file whose own content stays the same while an unsaved declaration in a
// package it imports changes what the analyzers find in it.
func TestAnalysis_UnsavedDeclarationChangeRunsImportersAgain(t *testing.T) {
	const before = "package a\n\ntype T struct{ N int }\n"
	const importer = "package b\n\nimport \"example.com/m/a\"\n\nfunc F(a.T) {}\n"
	// A type with Lock and Unlock methods counts as a lock: no import is
	// needed, which the graph would have to know already.
	const after = "package a\n\ntype lock struct{}\n\nfunc (*lock) Lock() {}\n\nfunc (*lock) Unlock() {}\n\ntype T struct{ L lock }\n"
	s, log, root := newAnalysisServer(t, map[string]string{
		"a/a.go": before,
		"b/b.go": importer,
	})
	aPath, bPath := root+"/a/a.go", root+"/b/b.go"

	didOpenFile(t, s, aPath, before)
	didOpenFile(t, s, bPath, importer)
	log.await(t, bPath, "with no diagnostics", hasSources())
	waitAnalyzed(t, s)

	didChangeFile(t, s, aPath, 2, after)
	log.await(t, bPath, "with the lock passed by value", hasSources("copylocks"))
	waitAnalyzed(t, s)

	didChangeFile(t, s, aPath, 3, before)
	log.await(t, bPath, "without the finding again", hasSources())
}
