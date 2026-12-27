package langfeat

import (
	"testing"
	"time"

	"github.com/sivchari/golance/internal/depexport"
)

// TestBuiltinDetail_RunsNoGoCommandOfItsOwn asserts that once GOROOT is
// known, which it is from the start of the server, describing a builtin needs
// no go command: the request would wait for it.
//
// It can tell only if nothing before it in the process has described a
// builtin, as when it runs alone.
func TestBuiltinDetail_RunsNoGoCommandOfItsOwn(t *testing.T) {
	depexport.GOROOT()
	withBuiltinFileCache(t, builtinFileResult{}, false, time.Time{})
	t.Setenv("PATH", t.TempDir())
	t.Setenv("GOROOT", "")
	if got := builtinDetail("len"); got == "" {
		t.Error(`builtinDetail("len") = "", want its signature`)
	}
}
