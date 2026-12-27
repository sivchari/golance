package langfeat

import (
	"go/ast"
	"go/constant"
	"go/types"
	"strconv"
	"strings"
	"unicode/utf8"
)

// printfKinds returns the shapes the format of a printf-like call asks of its
// j'th argument, or 0 if it asks nothing: the callee's name ends in "f", and a
// constant string precedes its variadic parameter.
func (c *completer) printfKinds(fun ast.Expr, sig *types.Signature, call *ast.CallExpr, j int) typeKind {
	var name *ast.Ident
	switch f := fun.(type) {
	case *ast.Ident:
		name = f
	case *ast.SelectorExpr:
		name = f.Sel
	}
	n := sig.Params().Len()
	if name == nil || !strings.HasSuffix(name.Name, "f") || !sig.Variadic() || n < 2 || j < n-1 {
		return 0
	}
	if !types.Identical(sig.Params().At(n-2).Type(), types.Typ[types.String]) {
		return 0
	}
	format, ok := c.stringConstant(call.Args[n-2])
	if !ok {
		return 0
	}
	return verbKinds(format, j-(n-1))
}

// stringConstant returns the value of a string literal or constant.
func (c *completer) stringConstant(e ast.Expr) (string, bool) {
	switch e := e.(type) {
	case *ast.BasicLit:
		s, err := strconv.Unquote(e.Value)
		return s, err == nil
	case *ast.Ident, *ast.SelectorExpr:
		if obj, ok := c.objectOf(e).(*types.Const); ok && obj.Val().Kind() == constant.String {
			return constant.StringVal(obj.Val()), true
		}
	}
	return "", false
}

// verbKinds returns what the verbs of format take as the operand'th value,
// counting from 0.
func verbKinds(format string, operand int) typeKind {
	var kinds typeKind
	next := 0 // the operand the next verb or "*" takes
	for {
		_, rest, found := strings.Cut(format, "%")
		if !found {
			return kinds
		}
		format = rest
		for format != "" {
			verb, size := utf8.DecodeRuneInString(format)
			format = format[size:]
			if verb == '%' {
				break
			}
			if strings.ContainsRune("+-# .0123456789", verb) {
				continue
			}
			if verb == '[' {
				i, after, ok := argumentIndex(format)
				if !ok {
					break
				}
				next, format = i, after
				continue
			}
			// An operand named twice has to satisfy both.
			if k := verbKind(verb); next == operand && k != 0 {
				if kinds == 0 {
					kinds = k
				} else {
					kinds &= k
				}
			}
			next++
			if verb != '*' {
				break
			}
		}
	}
}

// argumentIndex reads the "n]" of an explicit operand index, counting from 0.
func argumentIndex(format string) (index int, rest string, ok bool) {
	digits, rest, found := strings.Cut(format, "]")
	n, err := strconv.Atoi(digits)
	return n - 1, rest, found && err == nil
}

// verbKind returns the shapes a verb formats, or 0 for one taking anything.
func verbKind(verb rune) typeKind {
	switch verb {
	case '*', 'c', 'd', 'o', 'O', 'U':
		return kindInteger
	case 't':
		return kindBool
	case 'e', 'E', 'f', 'F', 'g', 'G':
		return kindFloat | kindComplex
	case 'b':
		return kindInteger | kindFloat | kindComplex | kindBytes
	case 'q', 's':
		return kindString | kindBytes | kindStringer | kindError
	case 'x', 'X':
		return kindString | kindBytes | kindInteger | kindFloat | kindComplex
	case 'p':
		return kindPointer | kindSlice | kindMap | kindFunc | kindInterface
	case 'w':
		return kindError
	}
	return 0
}
