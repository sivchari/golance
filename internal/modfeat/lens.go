package modfeat

import "golang.org/x/mod/modfile"

// Lens is a command offered above a line.
type Lens struct {
	Range   Range
	Command Command
}

// Lenses returns gopls's go.mod code lenses: the module-wide commands on the
// module line and the upgrade commands on the first require.
func Lenses(f *modfile.File) []Lens {
	var lenses []Lens
	if f.Module == nil || f.Module.Syntax == nil {
		return nil
	}
	module := lineRange(f.Module.Syntax)
	add := func(r Range, action Action, title string, args Args) {
		lenses = append(lenses, Lens{Range: r, Command: Command{Action: action, Title: title, Args: args}})
	}
	add(module, ActionReset, "Reset go.mod diagnostics", Args{})
	add(module, ActionVulncheck, "Run govulncheck", Args{Pattern: "./..."})
	add(module, ActionTidy, "Run go mod tidy", Args{})
	if len(f.Require) == 0 {
		return lenses
	}
	add(module, ActionVendor, "Create vendor directory", Args{})

	var all, direct []string
	for _, req := range f.Require {
		all = append(all, req.Mod.Path)
		if !req.Indirect {
			direct = append(direct, req.Mod.Path)
		}
	}
	first := firstRequire(f)
	add(first, ActionCheckUpgrades, "Check for upgrades", Args{Modules: all})
	add(first, ActionUpgrade, "Upgrade transitive dependencies", Args{GoCmdArgs: []string{"-d", "-u", "-t", "./..."}})
	add(first, ActionUpgrade, "Upgrade direct dependencies", Args{GoCmdArgs: append([]string{"-d", "--"}, direct...)})
	return lenses
}

// firstRequire returns the range of the first require block or line.
func firstRequire(f *modfile.File) Range {
	line := f.Require[0].Syntax
	for _, stmt := range f.Syntax.Stmt {
		block, ok := stmt.(*modfile.LineBlock)
		if !ok || len(block.Token) != 1 || block.Token[0] != "require" {
			continue
		}
		start, end := block.Span()
		if start.Byte < line.Start.Byte {
			return Range{Start: start.Byte, End: end.Byte}
		}
		break
	}
	return lineRange(line)
}

// lineRange returns the range of line without its comments.
func lineRange(line *modfile.Line) Range { return Range{Start: line.Start.Byte, End: line.End.Byte} }
