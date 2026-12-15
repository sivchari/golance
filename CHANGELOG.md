# Changelog

## [v0.7.25](https://github.com/sivchari/golance/compare/v0.7.24...v0.7.25) - 2026-12-15

- feat: add a Nix flake for golance by @sivchari in https://github.com/sivchari/golance/pull/167

## [v0.7.24](https://github.com/sivchari/golance/compare/v0.7.23...v0.7.24) - 2026-12-10

- ci: switch read-only checks from pull_request_target to pull_request by @sivchari in https://github.com/sivchari/golance/pull/164
- fix: load untidy go.mod via a temporary modfile and surface load failures by @sivchari in https://github.com/sivchari/golance/pull/166

## [v0.7.23](https://github.com/sivchari/golance/compare/v0.7.22...v0.7.23) - 2026-10-08

- fix(depcheck): share one placeholder per unresolvable import per closure by @sivchari in https://github.com/sivchari/golance/pull/161

## [v0.7.22](https://github.com/sivchari/golance/compare/v0.7.21...v0.7.22) - 2026-09-29

- fix: resolve implementation and type hierarchy from the facts index by @sivchari in https://github.com/sivchari/golance/pull/159

## [v0.7.21](https://github.com/sivchari/golance/compare/v0.7.20...v0.7.21) - 2026-09-29

- fix: resolve method references from the facts index instead of export data by @sivchari in https://github.com/sivchari/golance/pull/157

## [v0.7.20](https://github.com/sivchari/golance/compare/v0.7.19...v0.7.20) - 2026-09-25

- ci: pin golangci-lint to v2.13.2 instead of latest by @sivchari in https://github.com/sivchari/golance/pull/155

## [v0.7.19](https://github.com/sivchari/golance/compare/v0.7.18...v0.7.19) - 2026-09-24

- ci: bump every pinned action to its latest release by @sivchari in https://github.com/sivchari/golance/pull/151
- perf: make foldIncomingCalls per-location work O(line), not O(file) by @sivchari in https://github.com/sivchari/golance/pull/153

## [v0.7.18](https://github.com/sivchari/golance/compare/v0.7.17...v0.7.18) - 2026-09-23
- fix: never report a file clean when its diagnostics were cold-gate-suppressed by @sivchari in https://github.com/sivchari/golance/pull/146
- fix: make a request wait for same-document notifications dispatched before it by @sivchari in https://github.com/sivchari/golance/pull/148
- fix: push workspace/codeLens/refresh and poll cold-gate races in e2e by @sivchari in https://github.com/sivchari/golance/pull/149
- ci: run the e2e suite on every build and revive make test-e2e by @sivchari in https://github.com/sivchari/golance/pull/150

## [v0.7.17](https://github.com/sivchari/golance/compare/v0.7.16...v0.7.17) - 2026-09-19
- fix: drop the wall-clock bound from the transitive-thrash test by @sivchari in https://github.com/sivchari/golance/pull/139
- fix: stop folding golance's release version into the index fingerprint by @sivchari in https://github.com/sivchari/golance/pull/141
- fix: repair make lint-local and add client-death exit e2e coverage by @sivchari in https://github.com/sivchari/golance/pull/142
- fix: clone the shared index instead of a full private rebuild by @sivchari in https://github.com/sivchari/golance/pull/143
- fix: bound and parallelize the display-path query pipeline by @sivchari in https://github.com/sivchari/golance/pull/144
- fix: seed a cold checkout's index from a sibling checkout's database by @sivchari in https://github.com/sivchari/golance/pull/145

## [v0.7.16](https://github.com/sivchari/golance/compare/v0.7.15...v0.7.16) - 2026-09-19
- perf: convert references results per file instead of per location by @sivchari in https://github.com/sivchari/golance/pull/137

## [v0.7.15](https://github.com/sivchari/golance/compare/v0.7.14...v0.7.15) - 2026-09-18
- fix: build-tag pollableStdin so the Windows release binaries compile again by @sivchari in https://github.com/sivchari/golance/pull/135

## [v0.7.14](https://github.com/sivchari/golance/compare/v0.7.13...v0.7.14) - 2026-09-18
- fix: exit the server when the editor client dies by @sivchari in https://github.com/sivchari/golance/pull/133

## [v0.7.13](https://github.com/sivchari/golance/compare/v0.7.12...v0.7.13) - 2026-09-18
- fix: log whether the index was reused, discarded, or rebuilt on startup by @sivchari in https://github.com/sivchari/golance/pull/131

## [v0.7.12](https://github.com/sivchari/golance/compare/v0.7.11...v0.7.12) - 2026-09-17
- perf: store symbol index entries as one key each instead of rewritten lists by @sivchari in https://github.com/sivchari/golance/pull/129

## [v0.7.11](https://github.com/sivchari/golance/compare/v0.7.10...v0.7.11) - 2026-09-17
- fix: invalidate decoded dependency caches by generation instead of per-path Delete by @sivchari in https://github.com/sivchari/golance/pull/126
- perf: derive the default memory caps from physical memory by @sivchari in https://github.com/sivchari/golance/pull/127

## [v0.7.10](https://github.com/sivchari/golance/compare/v0.7.9...v0.7.10) - 2026-09-17
- fix: source fallback for withheld root exports and cgo-file handling in the indexer by @sivchari in https://github.com/sivchari/golance/pull/122
- fix: memoize per-run dep exports and guard duplicate import paths before write by @sivchari in https://github.com/sivchari/golance/pull/124
- fix: bound the index decode cache by generation instead of per-entry eviction by @sivchari in https://github.com/sivchari/golance/pull/125

## [v0.7.9](https://github.com/sivchari/golance/compare/v0.7.8...v0.7.9) - 2026-09-17
- fix: enforce single-generation type identity across the indexing pipeline by @sivchari in https://github.com/sivchari/golance/pull/119
- perf: memoize implementer confirmation and pin decode generations per query by @sivchari in https://github.com/sivchari/golance/pull/121

## [v0.7.8](https://github.com/sivchari/golance/compare/v0.7.7...v0.7.8) - 2026-09-16
- fix: fold golance's own version into the index build fingerprint by @sivchari in https://github.com/sivchari/golance/pull/117

## [v0.7.7](https://github.com/sivchari/golance/compare/v0.7.6...v0.7.7) - 2026-09-16
- fix: implementation fallback and cold-start diagnostics UX by @sivchari in https://github.com/sivchari/golance/pull/113
- fix: fast facts-index declaration path and visible per-package check failures by @sivchari in https://github.com/sivchari/golance/pull/115
- fix: pin a resolution closure's packages against mid-closure LRU eviction by @sivchari in https://github.com/sivchari/golance/pull/116

## [v0.7.6](https://github.com/sivchari/golance/compare/v0.7.5...v0.7.6) - 2026-09-15
- fix: resolve find-references on dependency and stdlib symbols by @sivchari in https://github.com/sivchari/golance/pull/111

## [v0.7.5](https://github.com/sivchari/golance/compare/v0.7.4...v0.7.5) - 2026-09-15
- fix: index legal test-only import cycles + post-release review findings by @sivchari in https://github.com/sivchari/golance/pull/108
- feat: go-to-definition and references on package-name identifiers by @sivchari in https://github.com/sivchari/golance/pull/110

## [v0.7.4](https://github.com/sivchari/golance/compare/v0.7.3...v0.7.4) - 2026-09-15
- fix: bound server memory and make external-symbol navigation fast via persisted export data by @sivchari in https://github.com/sivchari/golance/pull/106

## [v0.7.3](https://github.com/sivchari/golance/compare/v0.7.2...v0.7.3) - 2026-09-12
- fix: audit against gopls and repair silent, permanent failures by @sivchari in https://github.com/sivchari/golance/pull/104

## [v0.7.2](https://github.com/sivchari/golance/compare/v0.7.1...v0.7.2) - 2026-09-08
- fix: self-heal missing facts index entries across worktree reloads by @sivchari in https://github.com/sivchari/golance/pull/102

## [v0.7.1](https://github.com/sivchari/golance/compare/v0.7.0...v0.7.1) - 2026-09-07
- fix: extend flaky didSave reindex waits in server tests by @sivchari in https://github.com/sivchari/golance/pull/97
- fix: reuse check engine and dep caches across workspace reloads by @sivchari in https://github.com/sivchari/golance/pull/99
- test: drive time-dependent unit tests with testing/synctest by @sivchari in https://github.com/sivchari/golance/pull/101

## [v0.7.0](https://github.com/sivchari/golance/compare/v0.6.0...v0.7.0) - 2026-09-03
- feat: produce dependency export data by source-checking instead of go list -export by @sivchari in https://github.com/sivchari/golance/pull/94
- fix: dedupe request-driven checks and detach them from requester cancellation by @sivchari in https://github.com/sivchari/golance/pull/96

## [v0.6.0](https://github.com/sivchari/golance/compare/v0.5.2...v0.6.0) - 2026-09-03
- feat: implement LSP call hierarchy by @sivchari in https://github.com/sivchari/golance/pull/89
- feat: implement LSP type hierarchy by @sivchari in https://github.com/sivchari/golance/pull/91
- feat: implement code lens and executeCommand by @sivchari in https://github.com/sivchari/golance/pull/92
- fix: route builtin-typed typeDefinition to builtin.go and return minimal formatting edits by @sivchari in https://github.com/sivchari/golance/pull/93

## [v0.5.2](https://github.com/sivchari/golance/compare/v0.5.1...v0.5.2) - 2026-09-03
- feat: garbage-collect orphaned CAS blobs and compact the index on schema rebuild by @sivchari in https://github.com/sivchari/golance/pull/87

## [v0.5.1](https://github.com/sivchari/golance/compare/v0.5.0...v0.5.1) - 2026-09-03
- fix: make workspace initialization non-blocking and worktree-friendly by @sivchari in https://github.com/sivchari/golance/pull/85

## [v0.5.0](https://github.com/sivchari/golance/compare/v0.4.8...v0.5.0) - 2026-09-03
- feat: add persisted reverse reference index for O(result) references by @sivchari in https://github.com/sivchari/golance/pull/83

## [v0.4.8](https://github.com/sivchari/golance/compare/v0.4.7...v0.4.8) - 2026-09-02
- docs: add PR #79 to the v0.4.7 changelog entry by @sivchari in https://github.com/sivchari/golance/pull/81
- fix: drop repeated no-op watched-file notifications cheaply by @sivchari in https://github.com/sivchari/golance/pull/82

## [v0.4.7](https://github.com/sivchari/golance/compare/v0.4.6...v0.4.7) - 2026-09-02
- fix: include unexported symbols in workspace/symbol and make index readiness explicit by @sivchari in https://github.com/sivchari/golance/pull/79
- docs: add PR #75 to the v0.4.6 changelog entry by @sivchari in https://github.com/sivchari/golance/pull/77

## [v0.4.6](https://github.com/sivchari/golance/compare/v0.4.5...v0.4.6) - 2026-09-02
- perf: batch reference scans and read only the facts section by @sivchari in https://github.com/sivchari/golance/pull/75
- docs: add PR #71 to the v0.4.5 changelog entry by @sivchari in https://github.com/sivchari/golance/pull/73

## [v0.4.5](https://github.com/sivchari/golance/compare/v0.4.4...v0.4.5) - 2026-09-02
- docs: add PR #67 to the v0.4.4 changelog entry by @sivchari in https://github.com/sivchari/golance/pull/69
- fix: bound the unit cache by bytes and stop re-decoding export data by @sivchari in https://github.com/sivchari/golance/pull/71

## [v0.4.4](https://github.com/sivchari/golance/compare/v0.4.3...v0.4.4) - 2026-09-02
- perf: cache decoded unit blobs in the resolver by @sivchari in https://github.com/sivchari/golance/pull/64
- fix: resolve lint findings in the unit cache by @sivchari in https://github.com/sivchari/golance/pull/66
- feat: include interface-typed call sites in concrete-method references by @sivchari in https://github.com/sivchari/golance/pull/67

## [v0.4.3](https://github.com/sivchari/golance/compare/v0.4.2...v0.4.3) - 2026-09-02
- fix: keep the dependency type-check cache across workspace reloads by @sivchari in https://github.com/sivchari/golance/pull/62

## [v0.4.2](https://github.com/sivchari/golance/compare/v0.4.1...v0.4.2) - 2026-09-02
- feat: navigate builtins to their builtin.go declarations by @sivchari in https://github.com/sivchari/golance/pull/60

## [v0.4.1](https://github.com/sivchari/golance/compare/v0.4.0...v0.4.1) - 2026-09-02
- fix: survive universe-scope methods in the facts index by @sivchari in https://github.com/sivchari/golance/pull/58

## [v0.4.0](https://github.com/sivchari/golance/compare/v0.3.1...v0.4.0) - 2026-09-01
- docs: add PR #51 to the v0.3.1 changelog entry by @sivchari in https://github.com/sivchari/golance/pull/53
- feat: load complete package metadata including test variants by @sivchari in https://github.com/sivchari/golance/pull/55
- feat: source-checked dependency packages with exact positions by @sivchari in https://github.com/sivchari/golance/pull/56
- feat: serve opened dependency files from source-checked packages by @sivchari in https://github.com/sivchari/golance/pull/57

## [v0.3.1](https://github.com/sivchari/golance/compare/v0.3.0...v0.3.1) - 2026-09-01
- fix: report truncated streams and add context to framing errors by @sivchari in https://github.com/sivchari/golance/pull/49
- fix: confirm implementers by signature fingerprints by @sivchari in https://github.com/sivchari/golance/pull/51

## [v0.3.0](https://github.com/sivchari/golance/compare/v0.2.2...v0.3.0) - 2026-09-01
- docs: add PR #43 to the v0.2.2 changelog entry by @sivchari in https://github.com/sivchari/golance/pull/45
- fix: return minimal edits from organize imports by @sivchari in https://github.com/sivchari/golance/pull/47
- feat: complete unimported packages and their members by @sivchari in https://github.com/sivchari/golance/pull/48
- feat: complete unimported packages and their members by @sivchari in https://github.com/sivchari/golance/pull/48

## [v0.2.2](https://github.com/sivchari/golance/compare/v0.2.1...v0.2.2) - 2026-09-01
- fix: resolve test-file query positions through the facts index by @sivchari in https://github.com/sivchari/golance/pull/41
- fix: embedded-field and import-path definitions, implementation diagnostics by @sivchari in https://github.com/sivchari/golance/pull/43

## [v0.2.1](https://github.com/sivchari/golance/compare/v0.2.0...v0.2.1) - 2026-09-01
- fix: resolve promoted methods and unify interface references by @sivchari in https://github.com/sivchari/golance/pull/39

## [v0.2.0](https://github.com/sivchari/golance/compare/v0.1.9...v0.2.0) - 2026-09-01
- docs: add PR #32 to the v0.1.9 changelog entry by @sivchari in https://github.com/sivchari/golance/pull/34
- feat: index in-package test files for cross-reference queries by @sivchari in https://github.com/sivchari/golance/pull/36
- feat: type-check ad-hoc packages for files outside the workspace graph by @sivchari in https://github.com/sivchari/golance/pull/37
- feat: type-check external _test packages by @sivchari in https://github.com/sivchari/golance/pull/38

## [v0.1.9](https://github.com/sivchari/golance/compare/v0.1.8...v0.1.9) - 2026-09-01
- fix: fall back to type-info definitions when the facts index cannot answer by @sivchari in https://github.com/sivchari/golance/pull/30
- feat: fall back to a session-private index when the shared one is locked by @sivchari in https://github.com/sivchari/golance/pull/32

## [v0.1.8](https://github.com/sivchari/golance/compare/v0.1.7...v0.1.8) - 2026-09-01
- fix: refresh inlay hints and semantic tokens when the workspace becomes ready by @sivchari in https://github.com/sivchari/golance/pull/28

## [v0.1.7](https://github.com/sivchari/golance/compare/v0.1.6...v0.1.7) - 2026-09-01
- feat: resolve unsaved and test files to their directory's package by @sivchari in https://github.com/sivchari/golance/pull/26

## [v0.1.6](https://github.com/sivchari/golance/compare/v0.1.5...v0.1.6) - 2026-09-01
- fix: invalidate the xref resolver cache on reindex and stop retrying failed export recovery by @sivchari in https://github.com/sivchari/golance/pull/23
- fix: convert inlay hint positions incrementally by @sivchari in https://github.com/sivchari/golance/pull/25

## [v0.1.5](https://github.com/sivchari/golance/compare/v0.1.4...v0.1.5) - 2026-08-31
- fix: render short package names in type strings and push inlay hint refreshes by @sivchari in https://github.com/sivchari/golance/pull/19
- fix: resolve go to implementation from method names by @sivchari in https://github.com/sivchari/golance/pull/21
- feat: go to definition into the standard library and module dependencies by @sivchari in https://github.com/sivchari/golance/pull/22

## [v0.1.4](https://github.com/sivchari/golance/compare/v0.1.3...v0.1.4) - 2026-08-31
- docs: add PR #10 to the v0.1.3 changelog entry by @sivchari in https://github.com/sivchari/golance/pull/13
- fix: use the type-checked content itself for position math by @sivchari in https://github.com/sivchari/golance/pull/15
- fix: resolve lint findings from the overlay atomicity change by @sivchari in https://github.com/sivchari/golance/pull/16
- fix: make cross-reference queries cancelable and cache recovered export paths by @sivchari in https://github.com/sivchari/golance/pull/17
- fix: detect deleted module files, fatal reindex persist failures, and pin empty-interface implementations by @sivchari in https://github.com/sivchari/golance/pull/18

## [v0.1.3](https://github.com/sivchari/golance/compare/v0.1.2...v0.1.3) - 2026-08-31
- fix: return empty results instead of internal errors for unresolvable files by @sivchari in https://github.com/sivchari/golance/pull/8
- fix: survive handler panics and fail fast on a locked store by @sivchari in https://github.com/sivchari/golance/pull/9
- fix: serialize index revalidation and bind background work to the session by @sivchari in https://github.com/sivchari/golance/pull/10

## [v0.1.2](https://github.com/sivchari/golance/compare/v0.1.1...v0.1.2) - 2026-08-31
- fix: stop canceling request-driven type checks when edits arrive by @sivchari in https://github.com/sivchari/golance/pull/6

## [v0.1.1](https://github.com/sivchari/golance/compare/v0.1.0...v0.1.1) - 2026-08-31
- feat: add missing LSP features and fix silently stale cross-references by @sivchari in https://github.com/sivchari/golance/pull/4

## [v0.1.0](https://github.com/sivchari/golance/commits/v0.1.0) - 2026-08-28
- feat: initial implementation by @sivchari in https://github.com/sivchari/golance/pull/1
- fix: resolve all lint findings and add tagpr release plumbing by @sivchari in https://github.com/sivchari/golance/pull/2
