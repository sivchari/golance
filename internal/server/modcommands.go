package server

// This file runs the module commands of go.mod lenses and quick fixes. They
// run on copies of go.mod and go.sum; the result reaches an open file through
// workspace/applyEdit and a closed one by writing it.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/modcmd"
	"github.com/sivchari/golance/internal/modfeat"
	"github.com/sivchari/golance/internal/rpc"
)

const (
	commandPrefix = "golance."
	// moduleCommandTimeout bounds one module command, downloads included.
	moduleCommandTimeout = 10 * time.Minute
	// privateTimeout bounds reading GOPRIVATE from the go command.
	privateTimeout = 10 * time.Second

	titleGoGet = "Running go get"
	// goModSub and goGetSub are go subcommands.
	goModSub = "mod"
	goGetSub = "get"
	tidyVerb = "tidy"
)

// moduleCommands maps each module command to its progress title.
var moduleCommands = map[modfeat.Action]string{
	modfeat.ActionTidy:          "Running go mod tidy",
	modfeat.ActionVendor:        "Running go mod vendor",
	modfeat.ActionAdd:           titleGoGet,
	modfeat.ActionRemove:        "Removing dependency",
	modfeat.ActionUpgrade:       titleGoGet,
	modfeat.ActionCheckUpgrades: "Checking for upgrades",
	modfeat.ActionReset:         "",
	modfeat.ActionVulncheck:     "Running govulncheck",
	modfeat.ActionGoGetPackage:  titleGoGet,
}

// moduleCommandNames are the module commands' LSP names.
func moduleCommandNames() []string {
	names := make([]string, 0, len(moduleCommands))
	for action := range moduleCommands {
		names = append(names, commandPrefix+string(action))
	}
	return names
}

// execModuleCommand runs a module command from its LSP arguments.
func (s *Server) execModuleCommand(ctx context.Context, action modfeat.Action, p *protocol.ExecuteCommandParams) error {
	var args modfeat.Args
	if err := decodeCommandArg(p.Arguments, &args); err != nil {
		return err
	}
	files := args.URIs
	if args.URI != "" {
		files = []string{args.URI}
	}
	if len(files) == 0 {
		return errors.New("server: module command without a file")
	}

	ctx, cancel := context.WithTimeout(ctx, moduleCommandTimeout)
	defer cancel()
	if title := moduleCommands[action]; title != "" {
		token := s.commandToken(p)
		s.notifyProgress(token, &protocol.WorkDoneProgressBegin{Kind: "begin", Title: title})
		defer s.notifyProgress(token, &protocol.WorkDoneProgressEnd{Kind: "end"})
	}

	for _, file := range files {
		path := pathOfURI(uri.URI(file))
		dir, err := s.commandModule(ctx, path)
		if err != nil {
			return err
		}
		if err := s.runModuleCommand(ctx, action, dir, path, &args); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.showMessage(protocol.MessageTypeError, fmt.Sprintf("golance: %s failed: %v", action, err))
			return rpc.NewError(int32(protocol.LSPErrorCodesRequestFailed), err.Error())
		}
	}
	return nil
}

func (s *Server) commandToken(p *protocol.ExecuteCommandParams) string {
	if t, ok := p.WorkDoneToken.(protocol.String); ok {
		return string(t)
	}
	return "golance/command:" + strconv.FormatInt(s.modules.commandSeq.Add(1), 10)
}

// commandModule returns the directory of the module of the workspace that the
// file at path belongs to. A command never runs elsewhere.
func (s *Server) commandModule(ctx context.Context, path string) (string, error) {
	dir, err := s.resolveWorkspaceDir(ctx, uri.File(path), false)
	if err != nil {
		return "", err
	}
	mod := nearestDirWith(dir, goModFile)
	if mod == "" || isToolchainOrModCache(mod, s.goEnv()) {
		return "", fmt.Errorf("server: %s is in no module of the workspace", path)
	}
	return mod, nil
}

func (s *Server) runModuleCommand(ctx context.Context, action modfeat.Action, dir, path string, args *modfeat.Args) error {
	modPath := filepath.Join(dir, goModFile)
	switch action {
	case modfeat.ActionReset:
		s.modules.mu.Lock()
		delete(s.modules.upgrades, modPath)
		delete(s.modules.vulns, modPath)
		s.modules.mu.Unlock()
		s.republishDiagnostics(modPath)
		return nil
	case modfeat.ActionTidy:
		return s.modifyModule(ctx, dir, modcmd.Command{Sub: []string{goModSub, tidyVerb}})
	case modfeat.ActionVendor:
		return s.vendor(ctx, dir)
	case modfeat.ActionAdd, modfeat.ActionUpgrade:
		commands, err := getCommands(args.GoCmdArgs, args.AddRequire)
		if err != nil {
			return err
		}
		return s.modifyModule(ctx, dir, commands...)
	case modfeat.ActionRemove:
		return s.removeDependency(ctx, dir, args)
	case modfeat.ActionGoGetPackage:
		return s.goGetPackage(ctx, dir, args)
	case modfeat.ActionCheckUpgrades:
		return s.checkUpgrades(ctx, modPath, args.Modules)
	case modfeat.ActionVulncheck:
		return s.vulncheck(ctx, modPath, args.Pattern)
	}
	return fmt.Errorf("server: unsupported command %s for %s", action, path)
}

// getCommands turns gopls's arguments of `go get` into the commands to run.
// Only the flags gopls itself sends are accepted.
func getCommands(goCmdArgs []string, addRequire bool) ([]modcmd.Command, error) {
	var get, modules []string
	literal := false
	for _, arg := range goCmdArgs {
		switch {
		case literal || !strings.HasPrefix(arg, "-"):
			literal = true
			modules = append(modules, arg)
		case arg == "--":
			literal = true
		case arg == "-u" || arg == "-t":
			get = append(get, arg)
		case arg == "-d": // the default since go1.18, and gone since go1.22
		default:
			return nil, fmt.Errorf("server: go get flag %s not allowed", arg)
		}
	}
	if len(modules) == 0 {
		return nil, errors.New("server: go get of nothing")
	}
	var commands []modcmd.Command
	if addRequire {
		var edit []string
		for _, m := range modules {
			edit = append(edit, "-require="+m)
		}
		commands = append(commands, modcmd.Command{Sub: []string{goModSub, "edit"}, Args: edit})
	}
	return append(commands, modcmd.Command{Sub: []string{goGetSub}, Args: append(append(get, "--"), modules...)}), nil
}

// modifyModule runs commands with the network and applies what they make of
// dir's go.mod and go.sum.
func (s *Server) modifyModule(ctx context.Context, dir string, commands ...modcmd.Command) error {
	runner, err := s.moduleRunner(dir, true)
	if err != nil {
		return err
	}
	files, err := runner.Modify(ctx, commands...)
	if err != nil {
		return err
	}
	return s.applyModuleFiles(ctx, dir, files)
}

func (s *Server) goGetPackage(ctx context.Context, dir string, args *modfeat.Args) error {
	if args.Pkg == "" || strings.HasPrefix(args.Pkg, "-") {
		return fmt.Errorf("server: bad package %q", args.Pkg)
	}
	runner, err := s.moduleRunner(dir, true)
	if err != nil {
		return err
	}
	var commands []modcmd.Command
	if args.AddRequire {
		// Requiring the module first records it as a direct dependency.
		mod, err := runner.ModuleOf(ctx, args.Pkg)
		if err != nil {
			return err
		}
		if !strings.HasSuffix(mod, "@") {
			commands = append(commands, modcmd.Command{Sub: []string{goModSub, "edit"}, Args: []string{"-require=" + mod}})
		}
	}
	commands = append(commands, modcmd.Command{Sub: []string{goGetSub}, Args: []string{"--", args.Pkg}})
	return s.modifyModule(ctx, dir, commands...)
}

// removeDependency drops one requirement. With other diagnostics around, only
// the go.mod is edited, as `go get` would also act on those.
func (s *Server) removeDependency(ctx context.Context, dir string, args *modfeat.Args) error {
	if args.ModulePath == "" || strings.HasPrefix(args.ModulePath, "-") {
		return fmt.Errorf("server: bad module %q", args.ModulePath)
	}
	if args.OnlyDiagnostic {
		return s.modifyModule(ctx, dir,
			modcmd.Command{Sub: []string{goGetSub}, Args: []string{"--", args.ModulePath + "@none"}},
			modcmd.Command{Sub: []string{goModSub, tidyVerb}})
	}
	text, err := s.overlay.ReadFile(filepath.Join(dir, goModFile))
	if err != nil {
		return fmt.Errorf("server: %w", err)
	}
	edits, ok := modfeat.DropRequire(text, args.ModulePath)
	if !ok {
		return fmt.Errorf("server: cannot drop %s", args.ModulePath)
	}
	mod := text
	for i := len(edits) - 1; i >= 0; i-- {
		mod = append(mod[:edits[i].Range.Start:edits[i].Range.Start], append([]byte(edits[i].New), mod[edits[i].Range.End:]...)...)
	}
	return s.applyModuleFiles(ctx, dir, modcmd.Files{Mod: mod})
}

// vendor writes dir's vendor directory, which needs the go.mod saved.
func (s *Server) vendor(ctx context.Context, dir string) error {
	modPath := filepath.Join(dir, goModFile)
	if text, _, hash, open := s.overlay.Get(uri.File(modPath)); open && differsFromDisk(modPath, hash) && text != nil {
		return errors.New("server: save go.mod before vendoring")
	}
	runner, err := s.moduleRunner(dir, true)
	if err != nil {
		return err
	}
	if err := runner.Vendor(ctx); err != nil {
		return err
	}
	s.reloadModules()
	s.republishDiagnostics(modPath)
	return nil
}

// applyModuleFiles replaces dir's go.mod and go.sum with files. Nil content
// leaves a file alone.
func (s *Server) applyModuleFiles(ctx context.Context, dir string, files modcmd.Files) error {
	changes := make(map[uri.URI][]protocol.TextEdit)
	wrote := false
	for _, f := range []struct {
		name    string
		content []byte
	}{{goModFile, files.Mod}, {goSumFile, files.Sum}} {
		if f.content == nil {
			continue
		}
		path := filepath.Join(dir, f.name)
		current, err := s.overlay.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("server: %w", err)
		}
		if bytes.Equal(current, f.content) {
			continue
		}
		if !s.overlay.IsOpen(path) {
			// An edit of a closed file would leave it unsaved in the editor.
			if err := os.WriteFile(path, f.content, 0o644); err != nil { //nolint:gosec // module files are world-readable
				return fmt.Errorf("server: %w", err)
			}
			wrote = true
			continue
		}
		edits, ok := textEdits(current, modfeat.Diff(current, f.content))
		if !ok {
			return fmt.Errorf("server: cannot edit %s", path)
		}
		changes[uri.File(path)] = edits
	}
	if wrote {
		s.reloadModules()
	}
	if len(changes) == 0 {
		return nil
	}
	return s.applyEdit(ctx, "go.mod", protocol.WorkspaceEdit{Changes: changes})
}

// applyEdit asks the client to apply edit.
func (s *Server) applyEdit(ctx context.Context, label string, edit protocol.WorkspaceEdit) error {
	raw, err := s.rpc.Request(ctx, protocol.MethodWorkspaceApplyEdit, &protocol.ApplyWorkspaceEditParams{Label: &label, Edit: edit})
	if err != nil {
		return fmt.Errorf("server: apply edit: %w", err)
	}
	var result protocol.ApplyWorkspaceEditResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return fmt.Errorf("server: apply edit result: %w", err)
	}
	if !result.Applied {
		return errors.New("server: the client did not apply the edit")
	}
	return nil
}

func (s *Server) checkUpgrades(ctx context.Context, modPath string, modules []string) error {
	for _, m := range modules {
		if strings.HasPrefix(m, "-") {
			return fmt.Errorf("server: bad module %q", m)
		}
	}
	runner, err := s.moduleRunner(filepath.Dir(modPath), true)
	if err != nil {
		return err
	}
	latest, err := runner.Latest(ctx, modules)
	if err != nil {
		return err
	}
	s.modules.mu.Lock()
	if s.modules.upgrades == nil {
		s.modules.upgrades = make(map[string]map[string]string)
	}
	s.modules.upgrades[modPath] = latest
	s.modules.mu.Unlock()
	s.republishDiagnostics(modPath)
	return nil
}

// vulncheckCommand is the govulncheck found at bin.
func vulncheckCommand(ctx context.Context, bin string) *exec.Cmd {
	return exec.CommandContext(ctx, bin)
}

// vulncheck runs the govulncheck command, which golance does not embed, and
// reports what it finds on the go.mod.
func (s *Server) vulncheck(ctx context.Context, modPath, pattern string) error {
	bin, err := exec.LookPath("govulncheck")
	if err != nil {
		return errors.New("govulncheck is not installed: go install golang.org/x/vuln/cmd/govulncheck@latest")
	}
	if pattern == "" {
		pattern = "./..."
	}
	if strings.HasPrefix(pattern, "-") {
		return fmt.Errorf("server: bad pattern %q", pattern)
	}
	cmd := vulncheckCommand(ctx, bin)
	cmd.Args = append(cmd.Args, "-format", "json", pattern)
	cmd.Dir = filepath.Dir(modPath)
	cmd.Env = os.Environ()
	for k, v := range s.goEnv() {
		cmd.Env = graph.MergeEnv(cmd.Env, []string{k + "=" + v})
	}
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("govulncheck: %w: %s", err, truncateOutput(stderr.Bytes()))
	}
	found, err := modfeat.ParseVulncheck(&stdout)
	if err != nil {
		return err
	}
	s.modules.mu.Lock()
	if s.modules.vulns == nil {
		s.modules.vulns = make(map[string][]modfeat.Vulnerability)
	}
	s.modules.vulns[modPath] = found
	s.modules.mu.Unlock()
	s.republishDiagnostics(modPath)
	s.logMessage(fmt.Sprintf("golance: govulncheck found %d vulnerabilities in %s", len(found), filepath.Dir(modPath)))
	return nil
}

// reloadModules reloads the import graph after a command changed module files.
func (s *Server) reloadModules() {
	s.spawn(func(context.Context) {
		if ws := s.workspace(); ws != nil {
			s.revalidateWorkspace(ws.root, true)
		}
	})
}

// goPrivateDefault is the go command's own GOPRIVATE, read once.
func (s *Server) goPrivateDefault() string {
	s.modules.goPrivateOnce.Do(func() {
		ctx, cancel := context.WithTimeout(s.context(), privateTimeout)
		defer cancel()
		out, err := exec.CommandContext(ctx, "go", "env", "GOPRIVATE").Output()
		if err != nil {
			s.logger.Printf("golance: go env GOPRIVATE: %v", err)
			return
		}
		s.modules.goPrivateValue = strings.TrimSpace(string(out))
	})
	return s.modules.goPrivateValue
}
