package analysis

import (
	"errors"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"maps"

	goanalysis "golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/ssa"
)

var yieldAnalyzer = &goanalysis.Analyzer{
	Name:     nameYield,
	Doc:      "report calls to yield where the result is ignored",
	URL:      goplsAnalysisDocs + nameYield,
	Requires: []*goanalysis.Analyzer{inspect.Analyzer, buildssa.Analyzer},
	Run:      runYield,
}

func runYield(pass *goanalysis.Pass) (any, error) {
	in, ok := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	if !ok {
		return nil, errNoInspector
	}
	ssainput, ok := pass.ResultOf[buildssa.Analyzer].(*buildssa.SSA)
	if !ok {
		return nil, errors.New("analysis: no SSA form")
	}
	calls := yieldCalls(pass.TypesInfo, in)
	if len(calls) == 0 {
		return nil, nil
	}
	for _, fn := range ssainput.SrcFuncs {
		for _, block := range fn.Blocks {
			for i, instr := range block.Instrs {
				call, ok := instr.(*ssa.Call)
				if !ok {
					continue
				}
				if first, ok := calls[call.Pos()]; ok {
					if next, ok := callAfterFalse(call, block, i+1, calls); ok {
						reportYield(pass, first, next)
					}
				}
			}
		}
	}
	return nil, nil
}

// yieldCall is one call of a variable named yield.
type yieldCall struct {
	expr *ast.CallExpr
	fn   types.Object
}

// yieldCalls returns, by the position SSA gives them, the calls of variables
// named yield whose only result is a bool.
func yieldCalls(info *types.Info, in *inspector.Inspector) map[token.Pos]yieldCall {
	out := make(map[token.Pos]yieldCall)
	for c := range in.Root().Preorder((*ast.CallExpr)(nil)) {
		call, ok := c.Node().(*ast.CallExpr)
		if !ok {
			continue
		}
		id, ok := call.Fun.(*ast.Ident)
		// The analyzer is named after the variable.
		if !ok || id.Name != nameYield {
			continue
		}
		v, ok := info.Uses[id].(*types.Var)
		if !ok || v.IsField() {
			continue
		}
		sig, ok := v.Type().Underlying().(*types.Signature)
		if !ok || sig.Results().Len() != 1 || !types.Identical(sig.Results().At(0).Type().Underlying(), types.Typ[types.Bool]) {
			continue
		}
		out[call.Lparen] = yieldCall{expr: call, fn: v}
	}
	return out
}

func reportYield(pass *goanalysis.Pass, first, next yieldCall) {
	diag := goanalysis.Diagnostic{
		Pos:     first.expr.Pos(),
		End:     first.expr.End(),
		Message: "yield may be called again after returning false",
	}
	if next.expr != first.expr {
		diag.Message = fmt.Sprintf("yield may be called again (on L%d) after returning false", pass.Fset.Position(next.expr.Pos()).Line)
		diag.Related = []goanalysis.RelatedInformation{{Pos: next.expr.Pos(), End: next.expr.End(), Message: "other call here"}}
	}
	pass.Report(diag)
}

// knowledge is what a path through a function knows: the value of the
// booleans, and of the booleans stored at addresses, that follow from the
// first call having returned false.
type knowledge map[ssa.Value]bool

// state is a point of the walk: a block, entered from another.
type state struct {
	block, from *ssa.BasicBlock
}

// callAfterFalse returns a call of the same yield that can be reached from
// block.Instrs[from:] when call has returned false.
func callAfterFalse(call *ssa.Call, block *ssa.BasicBlock, from int, calls map[token.Pos]yieldCall) (yieldCall, bool) {
	type visit struct {
		state
		start int
		known knowledge
	}
	want := calls[call.Pos()].fn
	seen := make(map[state]bool)
	queue := []visit{{state: state{block: block}, start: from, known: knowledge{call: false}}}
	for len(queue) > 0 {
		v := queue[0]
		queue = queue[1:]
		known := v.known
		for _, instr := range v.block.Instrs[v.start:] {
			if next, ok := instr.(*ssa.Call); ok {
				if found, ok := calls[next.Pos()]; ok && found.fn == want {
					return found, true
				}
			}
			known.learn(instr, v.from)
		}
		for _, succ := range successors(v.block, known) {
			s := state{block: succ, from: v.block}
			if seen[s] {
				continue
			}
			seen[s] = true
			queue = append(queue, visit{state: s, known: maps.Clone(known)})
		}
	}
	return yieldCall{}, false
}

// successors returns the blocks control may reach from b.
func successors(b *ssa.BasicBlock, known knowledge) []*ssa.BasicBlock {
	if len(b.Instrs) == 0 || len(b.Succs) != 2 {
		return b.Succs
	}
	branch, ok := b.Instrs[len(b.Instrs)-1].(*ssa.If)
	if !ok {
		return b.Succs
	}
	value, ok := known.value(branch.Cond)
	if !ok {
		return b.Succs
	}
	if value {
		return b.Succs[:1]
	}
	return b.Succs[1:]
}

// value returns v's boolean value, if known.
func (k knowledge) value(v ssa.Value) (value, ok bool) {
	if c, isConst := v.(*ssa.Const); isConst {
		if c.Value == nil || c.Value.Kind() != constant.Bool {
			return false, false
		}
		return constant.BoolVal(c.Value), true
	}
	value, ok = k[v]
	return value, ok
}

// learn records what instr, in a block entered from "from", makes known.
func (k knowledge) learn(instr ssa.Instruction, from *ssa.BasicBlock) {
	switch x := instr.(type) {
	case *ssa.UnOp:
		switch x.Op {
		case token.NOT:
			k.set(x, x.X, func(b bool) bool { return !b })
		case token.MUL: // a load: what is known of the address's content
			k.set(x, x.X, func(b bool) bool { return b })
		}
	case *ssa.Store:
		// The address stands for what it holds.
		k.set(x.Addr, x.Val, func(b bool) bool { return b })
	case *ssa.Phi:
		for i, pred := range x.Block().Preds {
			if pred == from {
				k.set(x, x.Edges[i], func(b bool) bool { return b })
				break
			}
		}
	case *ssa.BinOp:
		if x.Op == token.EQL || x.Op == token.NEQ {
			a, okA := k.value(x.X)
			b, okB := k.value(x.Y)
			if okA && okB {
				k[x] = (a == b) == (x.Op == token.EQL)
			} else {
				delete(k, x)
			}
		}
	}
}

// set records dst's value as derived from src's, forgetting it if src's is
// unknown.
func (k knowledge) set(dst, src ssa.Value, derive func(bool) bool) {
	if value, ok := k.value(src); ok {
		k[dst] = derive(value)
		return
	}
	delete(k, dst)
}
