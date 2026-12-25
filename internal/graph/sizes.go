package graph

import "go/types"

// sizesMarker names goarch's type sizes where they differ from amd64's, ""
// where they do not.
func sizesMarker(goarch string) string {
	sizes := types.SizesFor("gc", goarch)
	if sizes == nil || sizes.Sizeof(types.Typ[types.Uintptr]) == 8 {
		return ""
	}
	return "sizes=32"
}
