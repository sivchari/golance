# Changelog

## [v0.7.25](https://github.com/sivchari/golance/compare/v0.7.24...v0.7.25) - 2027-01-02

- feat: add a Nix flake for golance by @sivchari in https://github.com/sivchari/golance/pull/167
- feat: combine the open pull requests by @sivchari in https://github.com/sivchari/golance/pull/190
- fix: keep the server alive when a background recheck panics by @sivchari in https://github.com/sivchari/golance/pull/187
- fix: processes left running after the editor closes by @sivchari in https://github.com/sivchari/golance/pull/195
- perf: answer from the edited file before its whole package is checked by @sivchari in https://github.com/sivchari/golance/pull/197
- fix(index): old content recorded as up to date by @sivchari in https://github.com/sivchari/golance/pull/199
- perf: less memory while a workspace is indexed by @sivchari in https://github.com/sivchari/golance/pull/200
- perf(index): recheck no importer for an edit that only moves declarations by @sivchari in https://github.com/sivchari/golance/pull/202
- fix(windows): leave no process behind and notice a dead editor by @sivchari in https://github.com/sivchari/golance/pull/203
- fix(rpc): start no background work once the drain has begun by @sivchari in https://github.com/sivchari/golance/pull/204
- perf(server): report errors sooner after an edit by @sivchari in https://github.com/sivchari/golance/pull/205
- fix(xref): find implementations and references golance missed by @sivchari in https://github.com/sivchari/golance/pull/206
- perf(server): answer for open files while the first index is built by @sivchari in https://github.com/sivchari/golance/pull/207
- perf(server): keep the answers for open documents by @sivchari in https://github.com/sivchari/golance/pull/208
- fix(index): name members reached through defined types after their declaration by @sivchari in https://github.com/sivchari/golance/pull/209
- perf(check): answer content taken back with the check it replaced by @sivchari in https://github.com/sivchari/golance/pull/210
- fix(server): let go of the closure once the index has taken over by @sivchari in https://github.com/sivchari/golance/pull/211
- perf(check): resolve declaring members when asked by @sivchari in https://github.com/sivchari/golance/pull/212
- fix(langfeat): take turns with decodes when reading a package's scope by @sivchari in https://github.com/sivchari/golance/pull/213
- fix: answer document features as gopls does by @sivchari in https://github.com/sivchari/golance/pull/214
- perf(definition): answer the first definition sooner by @sivchari in https://github.com/sivchari/golance/pull/215
- fix(completion): offer the constants and cases of a package not imported by @sivchari in https://github.com/sivchari/golance/pull/216
- feat(bench): compare golance with gopls over the same LSP scenario by @sivchari in https://github.com/sivchari/golance/pull/169
- feat(server): honor gopls-style settings and build flags by @sivchari in https://github.com/sivchari/golance/pull/170
- perf: reuse dependency export data across sessions by @sivchari in https://github.com/sivchari/golance/pull/171
- feat: type-aware completion with snippets and unimported packages by @sivchari in https://github.com/sivchari/golance/pull/172
- feat: publish analyzer diagnostics with quick fixes by @sivchari in https://github.com/sivchari/golance/pull/173
- fix: complete references, implementations and hover across tests and dependencies by @sivchari in https://github.com/sivchari/golance/pull/174
- feat: refactoring code actions and complete document highlights by @sivchari in https://github.com/sivchari/golance/pull/175
- perf: recheck edits without a fixed delay and follow unsaved API changes by @sivchari in https://github.com/sivchari/golance/pull/176
- feat: support nested modules and keep false errors out of a cold start by @sivchari in https://github.com/sivchari/golance/pull/177
- feat: match gopls hover and bound the wait for a warm index by @sivchari in https://github.com/sivchari/golance/pull/178
- feat: source actions, extract-all and removal of unused declarations by @sivchari in https://github.com/sivchari/golance/pull/179
- feat: staticcheck checks, the remaining gopls analyzers, and newer Go projects by @sivchari in https://github.com/sivchari/golance/pull/180
- feat: support go.mod, go.work and Go templates by @sivchari in https://github.com/sivchari/golance/pull/181
- fix: false errors in external tests and unsaved content in the index by @sivchari in https://github.com/sivchari/golance/pull/182
- fix: no invalid types in answers while the index is being built by @sivchari in https://github.com/sivchari/golance/pull/183
- feat: report type errors as gopls does and enforce the module's Go version by @sivchari in https://github.com/sivchari/golance/pull/184
- fix: stop checking every dependency from source on each save by @sivchari in https://github.com/sivchari/golance/pull/185
- perf: show the first analyzer findings without waiting for every dependency by @sivchari in https://github.com/sivchari/golance/pull/186
- fix: concurrent decodes writing into a shared package by @sivchari in https://github.com/sivchari/golance/pull/188
- fix: a package checked twice when a request meets a finishing check by @sivchari in https://github.com/sivchari/golance/pull/191
- feat: show errors in files that are not open by @sivchari in https://github.com/sivchari/golance/pull/193
- fix: old standard library used after a Go upgrade by @sivchari in https://github.com/sivchari/golance/pull/194
- fix: rename refused in packages that use C values by @sivchari in https://github.com/sivchari/golance/pull/196
- feat: import errors in files that are not open by @sivchari in https://github.com/sivchari/golance/pull/198
- fix(signature): name a function called with explicit type arguments by @sivchari in https://github.com/sivchari/golance/pull/217
- perf(server): hand the closure's packages to the open files' checks by @sivchari in https://github.com/sivchari/golance/pull/218
- fix(check): start no duplicate check from a background recheck by @sivchari in https://github.com/sivchari/golance/pull/224
- build: ship the licenses of what golance links by @sivchari in https://github.com/sivchari/golance/pull/223
- feat(codeaction): inline calls into dependencies and the standard library by @sivchari in https://github.com/sivchari/golance/pull/220
- fix(depcheck): decode every import when export data is at hand by @sivchari in https://github.com/sivchari/golance/pull/225
- fix: rename, hierarchies and imports as gopls does by @sivchari in https://github.com/sivchari/golance/pull/221
- test(server): give up on the index where a definition needs a dependency's source by @sivchari in https://github.com/sivchari/golance/pull/226
- perf(server): answer references to a local during the first index build by @sivchari in https://github.com/sivchari/golance/pull/227
- fix(server): find references in other packages' external tests while indexing by @sivchari in https://github.com/sivchari/golance/pull/228
- fix(server): miss no reference to what changed during the first index build by @sivchari in https://github.com/sivchari/golance/pull/233
- refactor: drop the direct dependencies on x/sync and jsonrpc2 by @sivchari in https://github.com/sivchari/golance/pull/232
- fix(analysis): keep analyzers from panicking on types a broken dependency left invalid by @sivchari in https://github.com/sivchari/golance/pull/230
- test: drop end-to-end tests that repeat lower-level ones by @sivchari in https://github.com/sivchari/golance/pull/235
- fix(depcheck): keep one caller's cancellation from another's check by @sivchari in https://github.com/sivchari/golance/pull/238
- test(langfeat): fold repeated cases into tables by @sivchari in https://github.com/sivchari/golance/pull/237
- refactor(server): search implementations of unsaved code as those of saved code by @sivchari in https://github.com/sivchari/golance/pull/236
- perf(rename): check only the packages a rename can touch by @sivchari in https://github.com/sivchari/golance/pull/229
- refactor: replace check-named helpers with what they report by @sivchari in https://github.com/sivchari/golance/pull/240
- test: drop repeated analysis, depexport and typecheck tests by @sivchari in https://github.com/sivchari/golance/pull/241
- fix(server): find the right line in a file with several unsaved edits by @sivchari in https://github.com/sivchari/golance/pull/239
- fix(completion): offer only what compiles at the cursor by @sivchari in https://github.com/sivchari/golance/pull/234
- refactor: remove what only tests called by @sivchari in https://github.com/sivchari/golance/pull/242
- refactor(rename): share the rules of the two rename paths by @sivchari in https://github.com/sivchari/golance/pull/243
- test: drop repeated tests of the small packages by @sivchari in https://github.com/sivchari/golance/pull/245
- perf(server): read files again only when they changed by @sivchari in https://github.com/sivchari/golance/pull/246
- test: drop repeated depcheck and graph tests by @sivchari in https://github.com/sivchari/golance/pull/247
- test: drop repeated store and index tests by @sivchari in https://github.com/sivchari/golance/pull/248
- test(langfeat): drop repeated completion tests by @sivchari in https://github.com/sivchari/golance/pull/249
- test(xref): drop repeated tests by @sivchari in https://github.com/sivchari/golance/pull/250
- fix(server): create a progress token before reporting on it by @sivchari in https://github.com/sivchari/golance/pull/252
- fix(server): wait for the packages a listed code action needs by @sivchari in https://github.com/sivchari/golance/pull/251
- test(server): build a test server's index in one place by @sivchari in https://github.com/sivchari/golance/pull/255
- test(xref): drop the record of gopls finding no uses of a generic field by @sivchari in https://github.com/sivchari/golance/pull/256
- refactor: keep the package lookup tables in graph.Snapshot by @sivchari in https://github.com/sivchari/golance/pull/254
- fix(server): answer index queries from the content the editor holds by @sivchari in https://github.com/sivchari/golance/pull/244
- test(server): put repeated setups in tables and drop covered tests by @sivchari in https://github.com/sivchari/golance/pull/257
- test(server): stop waiting on the clock for things not to happen by @sivchari in https://github.com/sivchari/golance/pull/258
- fix: browse documentation and assembly as gopls does by @sivchari in https://github.com/sivchari/golance/pull/259
- perf(server): search symbols without waiting for the index by @sivchari in https://github.com/sivchari/golance/pull/260
- fix(rename): refuse for an uncheckable excluded file only if it can matter by @sivchari in https://github.com/sivchari/golance/pull/253
- fix(server): read what was saved during a build without deadlocking by @sivchari in https://github.com/sivchari/golance/pull/261
- perf(index): record a package's facts with less work by @sivchari in https://github.com/sivchari/golance/pull/264
- perf(langfeat): write an add-import action as an edit of the imports by @sivchari in https://github.com/sivchari/golance/pull/265
- feat(langfeat): move a parameter left or right by @sivchari in https://github.com/sivchari/golance/pull/263
- fix(server): resolve packages of new directories and unsaved imports by @sivchari in https://github.com/sivchari/golance/pull/266
- fix(server): offer the import for an undefined package qualifier by @sivchari in https://github.com/sivchari/golance/pull/267
- fix(rename): rename every platform's declaration of a name by @sivchari in https://github.com/sivchari/golance/pull/270
- fix(depexport): read dependencies written for a newer Go by @sivchari in https://github.com/sivchari/golance/pull/272
- feat(server): show analyzer findings in a package's closed files by @sivchari in https://github.com/sivchari/golance/pull/271
- feat(server): follow doc links and the keywords of statements by @sivchari in https://github.com/sivchari/golance/pull/273
- fix(depexport): notice edits of the standard library and vendored packages by @sivchari in https://github.com/sivchari/golance/pull/274
- perf(server): ask about new directories as soon as they appear by @sivchari in https://github.com/sivchari/golance/pull/275
- feat(server): honor the local and completeFunctionCalls settings by @sivchari in https://github.com/sivchari/golance/pull/276
- fix(index): store references in source order by @sivchari in https://github.com/sivchari/golance/pull/277
- fix(rename): keep a program's names apart from its directory's package by @sivchari in https://github.com/sivchari/golance/pull/278
- refactor(server): wait for the workspace and the index in one place by @sivchari in https://github.com/sivchari/golance/pull/279
- perf(server): organize imports without x/tools when nothing is left to find by @sivchari in https://github.com/sivchari/golance/pull/281
- fix(server): stop the go and git commands of a load that nothing will use by @sivchari in https://github.com/sivchari/golance/pull/283
- feat(server): complete the package clause a Go file lacks by @sivchari in https://github.com/sivchari/golance/pull/282
- feat(server): offer packages of required modules nothing imports yet by @sivchari in https://github.com/sivchari/golance/pull/284
- refactor: drop the code in server and xref that only tests call by @sivchari in https://github.com/sivchari/golance/pull/286
- fix(server): list a package with a body the parser cannot read by @sivchari in https://github.com/sivchari/golance/pull/285
- fix(langfeat): write calls after go and defer and colons after field keys by @sivchari in https://github.com/sivchari/golance/pull/287
- feat(langfeat): tag every field of the struct from a cursor on a field by @sivchari in https://github.com/sivchari/golance/pull/288
- perf(server): build a package's unsaved facts when a query reads them by @sivchari in https://github.com/sivchari/golance/pull/289
- perf(server): answer field references during the first build by @sivchari in https://github.com/sivchari/golance/pull/290
- perf(server): load only the local dependencies that export data embeds by @sivchari in https://github.com/sivchari/golance/pull/292
- fix(langfeat): leave tagged structs formatted by @sivchari in https://github.com/sivchari/golance/pull/291
- perf(server): organize imports without scanning the module cache by @sivchari in https://github.com/sivchari/golance/pull/293
- fix(check): publish again for an invalidation arriving while a check publishes by @sivchari in https://github.com/sivchari/golance/pull/295
- fix(server): reach importers from an unsaved edit of a vendored dependency by @sivchari in https://github.com/sivchari/golance/pull/296
- fix(server): let a waiting query go on only once the save is all read by @sivchari in https://github.com/sivchari/golance/pull/297
- perf(rename): hold one type-checked program at a time by @sivchari in https://github.com/sivchari/golance/pull/294
- fix(store): replace a package's method entries when it is read again by @sivchari in https://github.com/sivchari/golance/pull/298
- fix(server): apply a configuration however late the client answers by @sivchari in https://github.com/sivchari/golance/pull/299
- fix(graph): turn cgo on or off to satisfy a file's build constraints by @sivchari in https://github.com/sivchari/golance/pull/300
- fix(langfeat): move a parameter past a constant argument by @sivchari in https://github.com/sivchari/golance/pull/301
- perf(server): answer references during the first build despite unsaved changes by @sivchari in https://github.com/sivchari/golance/pull/302
- fix(server): keep a slow client's progress by @sivchari in https://github.com/sivchari/golance/pull/303
- fix: answer completion the same however busy the machine is by @sivchari in https://github.com/sivchari/golance/pull/305
- fix(server): organize imports picks a package as completion ranks it by @sivchari in https://github.com/sivchari/golance/pull/306
- fix(server): lay a slow request's wait for the index on the wait by @sivchari in https://github.com/sivchari/golance/pull/307
- perf(server): answer from an importer's record when nothing it read changed by @sivchari in https://github.com/sivchari/golance/pull/304
- perf(server): list sources when a reloaded graph is installed by @sivchari in https://github.com/sivchari/golance/pull/308
- fix(langfeat): offer unimported packages before the dot of a selector by @sivchari in https://github.com/sivchari/golance/pull/310
- perf(server): sweep the dependency export cache after the index is ready by @sivchari in https://github.com/sivchari/golance/pull/309
- perf(server): refuse implementation of what cannot have one without the index by @sivchari in https://github.com/sivchari/golance/pull/311
- refactor(langfeat): drop the deep search after a package's name by @sivchari in https://github.com/sivchari/golance/pull/312
- fix(server): read saved packages into the index one run at a time by @sivchari in https://github.com/sivchari/golance/pull/313
- fix(server): include unopened importers affected by unsaved declarations by @sivchari in https://github.com/sivchari/golance/pull/315
- fix(bench): compare only successful answers from both servers by @sivchari in https://github.com/sivchari/golance/pull/316
- refactor: scope indexing state to each run and dependency providers to the workspace by @sivchari in https://github.com/sivchari/golance/pull/317
- refactor(server): share client state across modules and traverse affected packages once by @sivchari in https://github.com/sivchari/golance/pull/318
- refactor(rename): reuse workspace imports across type checks by @sivchari in https://github.com/sivchari/golance/pull/319
- fix(store): protect blobs when index membership is incomplete by @sivchari in https://github.com/sivchari/golance/pull/320
- test: share fixture indexes across related assertions by @sivchari in https://github.com/sivchari/golance/pull/321
- test(bench): avoid repeated waits in fake server cases by @sivchari in https://github.com/sivchari/golance/pull/322
- fix(store): coordinate CAS sweeps with index writes by @sivchari in https://github.com/sivchari/golance/pull/323
- test(analysis): share gopls sessions across parity fixtures by @sivchari in https://github.com/sivchari/golance/pull/324
- fix(xref): find function-local types in dependency implementations by @sivchari in https://github.com/sivchari/golance/pull/325
- refactor(depexport): wait directly for scheduled dependency checks by @sivchari in https://github.com/sivchari/golance/pull/326
- perf(server): skip parsing files without code lenses by @sivchari in https://github.com/sivchari/golance/pull/327
- ci: run gopls parity checks in unit tests by @sivchari in https://github.com/sivchari/golance/pull/328
- perf(rename): reuse the parsed seed file by @sivchari in https://github.com/sivchari/golance/pull/329
- refactor(server): resolve rename targets once by @sivchari in https://github.com/sivchari/golance/pull/330
- test(depcheck): shrink dependency cache regression fixtures by @sivchari in https://github.com/sivchari/golance/pull/331
- fix(server): honor unsaved build tags in cold references by @sivchari in https://github.com/sivchari/golance/pull/332
- perf(store): avoid rewriting unchanged reference postings by @sivchari in https://github.com/sivchari/golance/pull/333
- perf(rename): restrict seed resolution to its source files by @sivchari in https://github.com/sivchari/golance/pull/334
- test(server): share external package parity sessions by @sivchari in https://github.com/sivchari/golance/pull/335
- perf(store): keep unchanged method index entries by @sivchari in https://github.com/sivchari/golance/pull/336
- fix(server): find interface calls for unformatted methods by @sivchari in https://github.com/sivchari/golance/pull/337
- perf(server): share line offsets for reference locations by @sivchari in https://github.com/sivchari/golance/pull/338
- perf(graph): avoid redundant graph cache decoding and copies by @sivchari in https://github.com/sivchari/golance/pull/339
- perf(typecheck): reduce allocations when encoding and decoding exports by @sivchari in https://github.com/sivchari/golance/pull/340
- fix(typecheck): isolate export verification from live package caches by @sivchari in https://github.com/sivchari/golance/pull/341
- refactor(server): reuse call folding for excluded files by @sivchari in https://github.com/sivchari/golance/pull/342
- perf(store): remember created CAS shards by @sivchari in https://github.com/sivchari/golance/pull/343
- perf(index): reduce allocations for cached exports and symbol strings by @sivchari in https://github.com/sivchari/golance/pull/344
- perf(typecheck): walk imports without a work queue by @sivchari in https://github.com/sivchari/golance/pull/345
- perf(server): find LSP lines without decoding preceding text by @sivchari in https://github.com/sivchari/golance/pull/346
- perf(server): scan required modules after opening the index by @sivchari in https://github.com/sivchari/golance/pull/347
- perf(server): answer package qualifier references during indexing by @sivchari in https://github.com/sivchari/golance/pull/348
- fix(xref): resolve implementations of type parameter constraints by @sivchari in https://github.com/sivchari/golance/pull/349
- perf(xref): sort locations only once before deduplication by @sivchari in https://github.com/sivchari/golance/pull/350
- perf(server): reuse line starts for cross-reference positions by @sivchari in https://github.com/sivchari/golance/pull/352
- test: remove the shared E2E build cache after tests by @sivchari in https://github.com/sivchari/golance/pull/351
- perf(rename): skip unused type info for declarations by @sivchari in https://github.com/sivchari/golance/pull/353
- perf(server): answer dependency references during indexing by @sivchari in https://github.com/sivchari/golance/pull/354
- perf(check): retain more open packages by default by @sivchari in https://github.com/sivchari/golance/pull/355
- perf(server): return typed completion before module listings finish by @sivchari in https://github.com/sivchari/golance/pull/356
- fix(server): include startup edits in cold references by @sivchari in https://github.com/sivchari/golance/pull/357
- perf(server): defer unread modules for resolved qualifier completion by @sivchari in https://github.com/sivchari/golance/pull/358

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
