package typecheck

import (
	"go/token"
	"go/types"
	"testing"
)

// An identity split leaves two packages of one path behind, each with its own
// declaration of the same type.
func TestDuplicateImportPath_DetectsSplitDependency(t *testing.T) {
	const sharedPath = "example.com/shared"
	consumer := types.NewPackage("example.com/consumer", "consumer")
	var imports []*types.Package
	for _, name := range []string{"A", "B"} {
		shared := types.NewPackage(sharedPath, "shared")
		obj := types.NewTypeName(token.NoPos, shared, "T", nil)
		named := types.NewNamed(obj, types.NewStruct(nil, nil), nil)
		shared.Scope().Insert(obj)
		shared.MarkComplete()
		consumer.Scope().Insert(types.NewVar(token.NoPos, consumer, name, named))
		imports = append(imports, shared)
	}
	consumer.SetImports(imports)
	consumer.MarkComplete()

	if got := DuplicateImportPath(consumer); got != sharedPath {
		t.Errorf("DuplicateImportPath(consumer) = %q, want %q", got, sharedPath)
	}
}
