# golance

A fast, memory-bounded language server for Go that takes the place of gopls,
built for large repositories.

golance indexes the workspace once and keeps the result on disk, keyed by
content, so restarting the editor does not analyze anything again. References,
implementations and call hierarchies are read from that index on demand. While
you edit, only the affected packages are type-checked, with dependencies read
from export data. Parsing and type checking are Go's own `go/parser` and
`go/types`, so answers follow the compiler.

Inspired by [rust-glancer](https://rust-glancer.github.io/blog/hello-world/)'s
frozen-analysis design. Successor to
[gopls-lazy](https://github.com/sivchari/gopls-lazy).

## Moving from gopls

1. Install golance:

   ```sh
   go install github.com/sivchari/golance/cmd/golance@latest
   ```

   Binaries for Linux, macOS and Windows are attached to each
   [release](https://github.com/sivchari/golance/releases). For Nix, see
   [below](#nix).

2. Start `golance` where your editor starts `gopls`, and turn gopls off so that
   the two do not answer side by side. It speaks LSP over standard input and
   output and needs no arguments.

3. Keep your settings. golance reads the ones listed under
   [Configuration](#configuration) under the names gopls uses.

golance type-checks with the Go version it was built with. If a project uses a
newer Go than that, golance says so once: install a newer release, or build
golance with the newer toolchain.

The first start in a repository builds the index. Diagnostics, completion and
hover for the files you open work meanwhile; an answer that needs a dependency
not indexed yet waits for it.

### What is different

- Commands are named `golance.*` instead of `gopls.*`. Editors run them through
  code lenses and code actions; only key bindings that call a command by its
  name need a change.
- Loading a workspace may download modules it is missing, as `go list` does.
  Start golance with `-offline` to forbid that.
- A rename that would leave code that does not compile is refused, with the
  reason.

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

| Setting              | Effect                                                                                                                        |
| -------------------- | ----------------------------------------------------------------------------------------------------------------------------- |
| `buildFlags`         | Passed to the go command for loading, indexing, and the test and generate lenses.                                             |
| `env`                | Added to the environment of the same go commands.                                                                             |
| `directoryFilters`   | `+dir` / `-dir` entries (default `-**/node_modules`); imported packages are kept.                                             |
| `templateExtensions` | Extensions of workspace files that are Go templates, such as `["tmpl"]`.                                                      |
| `hints`              | Inlay hint kinds. Every kind is on unless set to `false`.                                                                     |
| `codelenses`         | `generate`, `regenerate_cgo`, `tidy`, `upgrade_dependency`, `vendor` and `run_govulncheck` (on by default), and `test` (off). |

Settings are read from `initializationOptions` and, on top of those, from the
client's configuration (`workspace/configuration` or
`workspace/didChangeConfiguration`). Changing `buildFlags`, `env`, or
`directoryFilters` reloads the workspace; each configuration keeps its own
index, so switching back does not rebuild it. Other gopls settings are ignored
and listed in the log.

## go.mod, go.work and templates

These work as in gopls: diagnostics while typing, hover, formatting, document
links, code lenses and quick fixes for go.mod; diagnostics, hover, path
completion and formatting for go.work; and diagnostics, navigation, completion
and semantic tokens for Go templates.

- The go commands behind diagnostics and hover work on a copy of go.mod and
  never use the network. Only a command you run yourself does.
- The commands are named `golance.*`, not `gopls.*`.
- `run_govulncheck` needs `govulncheck` on the `PATH`.
- Diagnostics are reported for open files only.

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
- The first request in each package is reported on its own row, and the
  method that goes first rotates.
- `-check` compares p50, p95, timeouts, errors, memory and answers, not the
  maximum latency. `goplsbench -h` lists the tolerances. Answers that differ
  from gopls count against golance even where gopls is the one that is wrong.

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
