# golance

A language server for Go that takes the place of gopls, made for large
repositories.

golance indexes the workspace once and keeps the result on disk, keyed by
content, so restarting the editor does not analyze unchanged packages again.
References, implementations and call hierarchies are read from that index on
demand. While you edit, the package you are editing is type-checked, with its
dependencies read from export data, and the workspace packages importing it are
checked after it. Parsing and type checking are Go's own `go/parser` and
`go/types`.

Inspired by [rust-glancer](https://rust-glancer.github.io/blog/hello-world/)'s
frozen-analysis design. Successor to
[gopls-lazy](https://github.com/sivchari/gopls-lazy).

## Moving from gopls

### 1. Install

```sh
go install github.com/sivchari/golance/cmd/golance@latest
```

Binaries for Linux, macOS and Windows (amd64 and arm64) are attached to each
[release](https://github.com/sivchari/golance/releases). For Nix, see
[below](#nix).

golance type-checks with the Go it was built with, so use one built with a Go at
least as new as the newest your projects use.

### 2. Set up the editor

golance speaks LSP over standard input and output and needs no arguments. Turn
gopls off, so that the two do not answer side by side. Remove gopls flags and
subcommands such as `-remote`, `-rpc.trace` or `serve`: golance exits on an
argument it does not know.

**VS Code**, with the Go extension, in your user settings:

```json
{
  "go.alternateTools": { "gopls": "/absolute/path/to/golance" },
  "go.languageServerFlags": []
}
```

- The path must be absolute and executable. Otherwise the extension uses a gopls
  it finds instead.
- Your `gopls` settings are passed to golance.
- The extension's own inlay hint settings (`go.inlayHints.*`) are not, since
  golance does not answer `gopls version`. Set them under `gopls`, for example
  `"gopls": { "ui.inlayhint.hints": { "parameterNames": false } }`.

**Neovim** 0.11 or newer:

```lua
vim.lsp.enable("gopls", false) -- if your configuration enables it
vim.lsp.config("golance", {
  cmd = { "golance" },
  filetypes = { "go", "gomod", "gowork", "gotmpl" },
  root_markers = { "go.work", "go.mod", ".git" },
  settings = {
    gopls = {
      buildFlags = { "-tags=e2e" },
      hints = { parameterNames = false },
    },
  },
})
vim.lsp.enable("golance")
```

**Any other LSP client:**

| What         | Value                                                                     |
| ------------ | ------------------------------------------------------------------------- |
| Command      | `golance`, no arguments, over standard input and output                   |
| Language ids | `go`, `gomod`, `gowork`, `gosum`, `gotmpl`                                |
| Root markers | `go.work`, `go.mod`, `.git`                                               |
| Settings     | `initializationOptions`, or the `gopls` section of the client's settings  |

### 3. Start it

The first start in a repository builds the index. Until the dependencies of an
open file are indexed, the file shows its syntax errors only, and a request that
needs the index waits for it.

golance keeps its data in the `golance` directory of your user cache directory:
`~/Library/Caches` on macOS, `$XDG_CACHE_HOME` or `~/.cache` on Linux,
`%LocalAppData%` on Windows. Worktrees of one repository share most of it.

Loading a workspace may download modules it is missing, as `go list` does.

| Flag                 | Environment variable        | Effect                                                  |
| -------------------- | --------------------------- | ------------------------------------------------------- |
| `-offline`           | `GOLANCE_OFFLINE`           | Forbid module downloads while loading and indexing.     |
| `-log`               | `GOLANCE_LOG`               | Write the log to this file instead of standard error.   |
| `-index-jobs`        | `GOLANCE_INDEX_JOBS`        | Parallelism of the index build.                         |
| `-mem-limit`         | `GOLANCE_MEM_LIMIT`         | `GOMEMLIMIT` of the indexer process, such as `4GiB`.    |
| `-watch-debounce-ms` | `GOLANCE_WATCH_DEBOUNCE_MS` | How long changes on disk must settle before being read. |
| `-version`           |                             | Print the version and exit.                             |

## Configuration

golance reads the settings below under the names gopls uses, flat or nested
under `gopls`, and also as hierarchical names such as `build.buildFlags`.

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

Every other gopls setting, such as `gofumpt`, `local` or `semanticTokens`, is
ignored and listed in the log.

Settings are read from `initializationOptions` and, on top of those, from the
client's configuration (`workspace/configuration` or
`workspace/didChangeConfiguration`). Changing `buildFlags`, `env`, or
`directoryFilters` reloads the workspace; each configuration keeps its own
index, so switching back does not rebuild it.

With `GOLANCE_DEBUG` set in the environment, the log also says how each request
about one file was answered: from a check of that file alone, from the check of
its whole package and why, or, for a definition, from the last check of the
package, with a running count of each.

## What is reported

### Open files

- Syntax errors. A file with one shows its first, and none of its type errors.
- Type errors.
- Imports that cannot be used: a package that does not resolve, an import cycle,
  an internal package you may not import, a program (`package main`).
- Files of one directory that name different packages.
- Analyzers. Those on by default are gopls's, but for `fillreturns` and
  `unusedvariable`, which only add quick fixes to type errors; `staticcheck`'s
  default checks are among them.
- A file that the build constraints exclude shows syntax errors only.

### Files that are not open

Once the index is built, errors of the workspace's Go files are shown whether or
not they are open.

- Syntax errors, internal packages and programs imported where they may not be,
  and directories naming different packages are always shown.
- Other type errors are left out where golance cannot vouch for them: in a
  package that imports `"C"`, and in a package that has, or depends on, an import
  that does not resolve. The error about that import is left out with them.
- An unsaved edit that changes what a package declares has the importers with no
  open file checked once you pause, 500 of them at most; the others follow when
  you save.
- Analyzers report on open files only.

### cgo

golance does not run cgo, so what comes from C has no type.

- Diagnostics: the errors that follow from that are left out. A real mistake
  involving a C value may therefore be reported by the build only.
- Hover and navigation: hover cannot show the type of a value that comes from
  C, and definition and references do not lead into C.
- Rename is refused where golance cannot tell whether the result would be right,
  such as where a renamed field or method meets a value from C, and for a
  function exported to C with `//export`.
- The `regenerate cgo definitions` code lens is shown and does nothing.

## go.mod, go.work and templates

golance provides, as gopls does: diagnostics while typing, hover, formatting,
document links, code lenses and quick fixes for go.mod; diagnostics, hover, path
completion and formatting for go.work; and diagnostics, navigation, completion
and semantic tokens for Go templates.

- The go commands behind diagnostics and hover work on a copy of go.mod and
  never use the network. Only a command you run yourself does.
- `run_govulncheck` needs `govulncheck` on the `PATH`.
- Diagnostics of go.mod, go.work and templates are reported for open files
  only.

## When Go is updated

golance reads the standard library of your Go, and checks it with the Go golance
was built with.

- When a workspace uses a newer Go language version than that, golance warns
  once: errors it reports for the newer code may not be real. Install a golance
  built with that Go or a newer one.
- When the Go a project uses changes, by an upgrade in place or by another
  toolchain chosen through go.mod, go.work or `GOTOOLCHAIN`, golance notices it
  when it next loads the workspace and builds the index again. It loads the
  workspace at start, when go.mod, go.sum or go.work changes, when a Go file is
  added to or removed from a package, and when `buildFlags`, `env` or
  `directoryFilters` change.

## At exit

golance exits when the editor sends `exit` or closes the connection, and when it
is signaled. It removes the documentation pages it wrote. On Linux and macOS it
also exits when the editor's process is gone, and it stops the processes it
started together with the processes those started.

## Differences from gopls

Diagnostics and editing:

- After an unfinished selector (a `.` with no name), a syntax error is placed
  where the compiler places it. gopls puts it a column earlier, at times on the
  line above.
- A file for another `GOOS` or `GOARCH` shows syntax errors only; gopls
  type-checks it for a platform that matches.
- golance does not run cgo (see [cgo](#cgo)).
- Formatting also adds missing imports and removes unused ones, as `goimports`
  does. gopls leaves imports to its organize imports action.
- Semantic highlighting is always on; gopls has it off unless `semanticTokens`
  is set.
- Every inlay hint kind is on by default; gopls has them off.
- A package directory created while golance runs joins the workspace when a file
  imports it, or when golance next loads the workspace.

Refactoring and commands:

- Not offered: free symbols, split package, compiler optimization details, moving
  a parameter left or right, implementing an interface, and the code action that
  runs a test (use the `test` code lens, off by default).
- Documentation and assembly are written to a file the editor is asked to open,
  where gopls serves a web page. They are offered to editors that can be asked.
- Calls into the standard library are not inlined.
- Extracting every occurrence of an expression is offered only where the value
  cannot differ between them.
- gopls lists adding struct tags to a struct that has them all, and extracting a
  function from a selection that cuts through a statement; neither does anything
  useful there, and golance does not list them.
- golance refuses an action or a rename where it cannot tell that the result
  still compiles and does the same. A refused rename says why.
- Commands are named `golance.*` instead of `gopls.*`. Editors run them through
  code lenses and code actions; only a key binding that calls a command by its
  name needs a change.

## Speed and memory

Both servers measured on the same machine with `make bench-gopls` (see
[Comparing with gopls](#comparing-with-gopls)), on
[cluster-api](https://github.com/kubernetes-sigs/cluster-api) and
[argo-cd](https://github.com/argoproj/argo-cd). Cold means empty caches of both
servers, warm those the cold run left. Memory is the resident memory of the
server and its child processes.

| Metric                             | cluster-api, gopls | cluster-api, golance | argo-cd, gopls | argo-cd, golance |
| ---------------------------------- | ------------------ | -------------------- | -------------- | ---------------- |
| First hover, cold                  | to be measured     | to be measured       | to be measured | to be measured   |
| First hover, warm                  | to be measured     | to be measured       | to be measured | to be measured   |
| First diagnostics, cold            | to be measured     | to be measured       | to be measured | to be measured   |
| First diagnostics, warm            | to be measured     | to be measured       | to be measured | to be measured   |
| First references, cold             | to be measured     | to be measured       | to be measured | to be measured   |
| First references, warm             | to be measured     | to be measured       | to be measured | to be measured   |
| Hover, p50                         | to be measured     | to be measured       | to be measured | to be measured   |
| Definition, p50                    | to be measured     | to be measured       | to be measured | to be measured   |
| References, p50                    | to be measured     | to be measured       | to be measured | to be measured   |
| Completion after a keystroke, p50  | to be measured     | to be measured       | to be measured | to be measured   |
| Diagnostics after an edit, p50     | to be measured     | to be measured       | to be measured | to be measured   |
| Memory when ready                  | to be measured     | to be measured       | to be measured | to be measured   |
| Memory at peak                     | to be measured     | to be measured       | to be measured | to be measured   |

## Windows

- Release binaries are built for amd64 and arm64.
- Windows is not tested: CI runs the tests on Linux only, so macOS is not tested
  there either.
- golance stops the processes it started, but not the processes those started.
- golance does not notice that the editor's process is gone; it exits when the
  editor closes the connection.
- The Nix package does not cover Windows.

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
