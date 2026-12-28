# golance

A memory-bounded LSP server for Go, built for large monorepos.

golance keeps its resident memory independent of workspace size. It indexes
the whole workspace once, persists the analysis to disk (content-hash keyed,
so editor restarts never re-index), and answers cross-reference queries by
reading the on-disk index on demand. While you edit, the package you are
editing is type-checked, with dependencies resolved from export data, and the
workspace packages importing it follow at low priority.

Inspired by [rust-glancer](https://rust-glancer.github.io/blog/hello-world/)'s
frozen-analysis design, reusing Go's own `go/parser` + `go/types` for
correctness. Successor to [gopls-lazy](https://github.com/sivchari/gopls-lazy).

Status: under active development, not yet usable. See `plan-feat-v0.1.md`.

## Nix

Add golance as an input to your dotfiles flake.

```nix
inputs.golance.url = "github:sivchari/golance";
```

Add this module to your Home Manager modules list where `inputs` is in scope.

```nix
({ pkgs, ... }: {
  home.packages = [ inputs.golance.packages.${pkgs.stdenv.hostPlatform.system}.golance ];
})
```

Apply your Home Manager configuration as usual. Your dotfiles' `flake.lock`
pins the golance revision. Run `nix flake update golance` from your dotfiles to
update it. To try golance directly, run `nix run github:sivchari/golance -- -version`.

The package targets x86_64 and arm64 on Linux and macOS. Intel Macs use the
Nixpkgs 26.05 Darwin branch. Keep the Go toolchain for your projects on your
editor's `PATH` so golance can use it for workspace analysis.

## Configuration

A configuration written for gopls works as is: point the editor at `golance`
and keep the settings, flat or nested under `gopls`.

```lua
vim.lsp.config("golance", {
  cmd = { "golance" },
  filetypes = { "go", "gomod", "gowork", "gotmpl" },
  root_markers = { "go.work", "go.mod", ".git" },
  settings = {
    gopls = {
      buildFlags = { "-tags=e2e" },
      hints = { assignVariableTypes = true },
    },
  },
})
vim.lsp.enable("golance")
```

| Setting                          | Effect                                                                                                                        |
| -------------------------------- | ----------------------------------------------------------------------------------------------------------------------------- |
| `buildFlags`                     | Passed to the go command for loading, indexing, and the test and generate lenses.                                             |
| `env`                            | Added to the environment of the same go commands.                                                                             |
| `directoryFilters`               | `+dir` / `-dir` entries (default `-**/node_modules`); imported packages are kept.                                             |
| `templateExtensions`             | Extensions of workspace files that are Go templates, such as `["tmpl"]`.                                                      |
| `hints`                          | Inlay hint kinds. Every kind is on unless set to `false`.                                                                     |
| `codelenses`                     | `generate`, `regenerate_cgo`, `tidy`, `upgrade_dependency`, `vendor` and `run_govulncheck` (on by default), and `test` (off). |
| `analyses`                       | Turns analyzers on or off by name.                                                                                            |
| `staticcheck`                    | `true` runs every staticcheck check, `false` none; unset runs the default ones.                                               |
| `hoverKind`                      | `FullDocumentation` (default), `NoDocumentation`, `SynopsisDocumentation` or `SingleLine`.                                    |
| `linkTarget`                     | Where the link under a hover points (default `pkg.go.dev`); `""` leaves it out.                                               |
| `linksInHover`                   | `false` leaves links out of hovers.                                                                                           |
| `usePlaceholders`                | Completion fills in parameter names (off by default).                                                                         |
| `experimentalPostfixCompletions` | Postfix snippets in completion (on by default).                                                                               |

Settings are read from `initializationOptions` and, on top of those, from the
client's configuration (`workspace/configuration` or
`workspace/didChangeConfiguration`). Changing `buildFlags`, `env`, or
`directoryFilters` reloads the workspace; each configuration keeps its own
index, so switching back does not rebuild it. Other gopls settings are ignored
and listed in the log.

With `GOLANCE_DEBUG` set in the environment, the log also says how each request
about one file was answered: from a check of that file alone, from the check of
its whole package and why, or, for a definition, from the last check of the
package, with a running count of each.

## Completion

After an imported package's name, golance offers its members only. Unlike
gopls, it does not also offer what is one level deeper, such as `Var.Field`
after `pkg.`.

## Organizing imports

Organizing imports adds packages of the standard library, of the import graph
and of the modules go.mod requires. Unlike gopls, it does not search the module
cache for a module go.mod does not require. Of several packages of one name, it
takes the one completion offers first, the one most of the workspace imports,
where gopls takes the one in the nearest directory.

## Code actions

Unlike gopls, which lists "Inline call" for every call and reports an error if
it cannot be done, golance lists it only where it can. To tell, it reads the
callee's package: a list over a call into a dependency is slower the first time.

## go.mod, go.work and templates

These work as in gopls: diagnostics while typing, hover, formatting, document
links, code lenses and quick fixes for go.mod; diagnostics, hover, path
completion and formatting for go.work; and diagnostics, navigation, completion
and semantic tokens for Go templates.

- The go commands behind diagnostics and hover work on a copy of go.mod and
  never use the network. Only a command you run yourself does.
- The commands are named `golance.*`, not `gopls.*`.
- `run_govulncheck` needs `govulncheck` on the `PATH`.
- Diagnostics of go.mod, go.work and templates are reported for open files
  only.

## Diagnostics of files that are not open

Once the index is built, the errors of the workspace's Go files are shown
whether or not they are open.

- Where golance cannot vouch for a type error, it leaves the error of a closed
  file out: in a package that imports "C", or that depends on an import that
  does not resolve.
- An unsaved edit that changes what a package declares has the importers with
  no open file checked once you pause, 500 of them at most; the others follow
  when you save.
- Analyzers report on the packages with an open file: on every file of such a
  package, hints on the open ones only, as gopls does.

A dependency changed outside the editor where the editor does not watch, such
as by `git checkout` in a GOROOT built from source, may keep its old
declarations until golance is restarted.

## Development

### Comparing with gopls

```sh
make bench-gopls CORPUS=/path/to/module
```

[`internal/bench/goplsbench`](internal/bench/goplsbench) drives gopls and a
golance built from this tree through the same scenario, one server at a time,
first with an empty home directory (cold) and then with the one that run left
behind (warm). It prints latencies, memory and the differences between the two
servers' answers, and writes everything to `bin/bench-gopls.json`. Variables:
`GOPLS`, `GOLANCE` (server binaries), `POSITIONS`, `SEED`, `BENCH_OUT` and
`BENCH_FLAGS`.

```sh
# Exit non-zero if golance is worse than gopls on any metric.
make bench-gopls CORPUS=/path/to/module BENCH_FLAGS=-check
# Report on saved results again, without measuring.
go run ./internal/bench/goplsbench -compare bin/bench-gopls.json
```

- Run it on an otherwise idle machine. Cold means empty gopls and golance
  caches; `GOCACHE`, `GOPATH` and `GOMODCACHE` are your own.
- The corpus is never written: edits are only sent to the server.
- Startup times are measured from opening a file that holds a type error until
  the first hover, that error's diagnostic and the first references arrive;
  `first_edit_clear` is how long the diagnostic then takes to go away.
  Requests that time out or fail are counted apart from the latencies.
- After an edit, `edit_diagnostics` is the time until the edited file shows the
  error, and `edit_package_diagnostics` until another file of the same package
  shows the one the edit makes there, which takes a check of the whole package.
  golance publishes the edited file ahead of its package, so quote both.
- `completion_after_edit` completes a declaration the preceding edit added, and
  `completion_after_keystroke` completes right after a keystroke inside a
  function body. Neither waits for diagnostics.
- The first request in each package is reported on its own row, and the
  method that goes first rotates.
- `-check` compares p50, p95, timeouts, errors, memory and answers, not the
  maximum latency. `goplsbench -h` lists the tolerances. Answers that differ
  from gopls count against golance even where gopls is the one that is wrong.
- `BENCH_FLAGS='-repeat 10'` additionally sends each kind of request by itself,
  that many times over every position, once the server has settled, and reports
  CPU time and heap allocation per request. `-only` limits the kinds, and
  `-dump` writes their results to a directory, to compare two builds.

### Linting

CI runs `golangci-lint run ./...` via [`.github/workflows/lint.yaml`](.github/workflows/lint.yaml)
(golangci-lint `latest`, config in [`.golangci.yaml`](.golangci.yaml)). To reproduce
that locally:

```sh
make lint-local
```

If your `go` in `PATH` is a non-release build (e.g. a `go1.27-devel` custom
toolchain), plain `golangci-lint run ./...` can fail with
`context loading failed: no go files to analyze`, because golangci-lint shells
out to `go list -json` to load packages and that call breaks on devel builds.
`make lint-local` points `GOROOT`/`PATH` at a stock SDK for the lint run while
leaving your default `go` untouched. It prefers the toolchain the go command
already downloaded for `go.mod`'s `go` directive (present in the module cache
after any build, no network needed) and falls back to installing one through
`golang.org/dl`. See the `lint-local` target in the [`Makefile`](Makefile) for
details.
