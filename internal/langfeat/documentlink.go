package langfeat

import (
	"go/ast"
	"go/token"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"mvdan.cc/xurls/v2"

	"github.com/sivchari/golance/internal/check"
)

// ImportLink is the path within one import spec's quotes and the import path
// it spells.
type ImportLink struct {
	Range   Range
	PkgPath string
}

// ImportLinks returns the source range and import path of every import spec
// in file. Resolving PkgPath to an actual link target (a local file, or a
// pkg.go.dev URL) needs the workspace's import graph, which this package
// does not have access to — that is the server layer's job.
func ImportLinks(cp *check.CheckedPackage, file string) ([]ImportLink, error) {
	astFile, tf, err := astFileByName(cp, file)
	if err != nil {
		return nil, err
	}
	out := make([]ImportLink, 0, len(astFile.Imports))
	for _, imp := range astFile.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		out = append(out, ImportLink{Range: rangeOf(tf, imp.Path.Pos()+1, imp.Path.End()-1), PkgPath: path})
	}
	return out, nil
}

// URLLink is a link written in a string literal or a comment.
type URLLink struct {
	Range  Range
	Target string
}

// URLLinks returns the links gopls finds in file's strings, import paths
// aside, and then in its comments: web URLs, with or without their scheme,
// and GitHub issues written as org/repo#1.
func URLLinks(cp *check.CheckedPackage, file string) ([]URLLink, error) {
	astFile, tf, err := astFileByName(cp, file)
	if err != nil {
		return nil, err
	}
	var out []URLLink
	add := func(pos token.Pos, src string) {
		if start := int(pos) - tf.Base(); start >= 0 && start+len(src) <= tf.Size() {
			out = appendLinks(out, start, src)
		}
	}
	ast.Inspect(astFile, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ImportSpec, *ast.CommentGroup:
			return false
		case *ast.BasicLit:
			if n.Kind == token.STRING {
				add(n.Pos(), n.Value)
			}
		}
		return true
	})
	for _, group := range astFile.Comments {
		for _, c := range group.List {
			add(c.Pos(), c.Text)
		}
	}
	return out, nil
}

// schemeHTTPS is the scheme of a URL written without one.
const schemeHTTPS = "https"

// issueRef matches a GitHub issue written as org/repo#1.
var issueRef = regexp.MustCompile(`(\w+)/([\w-]+)#(\d+)`)

// appendLinks appends the links in src, which starts at the offset start.
func appendLinks(out []URLLink, start int, src string) []URLLink {
	if mayHoldURL(src) {
		for _, m := range xurls.Relaxed().FindAllStringIndex(src, -1) {
			if target, ok := webURL(src[m[0]:m[1]]); ok {
				out = append(out, URLLink{Range: Range{StartOffset: start + m[0], EndOffset: start + m[1]}, Target: target})
			}
		}
	}
	if strings.IndexByte(src, '#') >= 0 {
		for _, m := range issueRef.FindAllStringSubmatchIndex(src, -1) {
			target := "https://github.com/" + src[m[2]:m[3]] + "/" + src[m[4]:m[5]] + "/issues/" + src[m[6]:m[7]]
			out = append(out, URLLink{Range: Range{StartOffset: start + m[0], EndOffset: start + m[1]}, Target: target})
		}
	}
	return out
}

// mayHoldURL reports whether src can hold a web URL at all, which is cheap
// next to looking for one: it takes a scheme, a dot before a letter or digit
// as in a host's name, or an IPv6 address.
func mayHoldURL(src string) bool {
	if strings.Contains(src, "://") || strings.Contains(src, "::") || strings.Count(src, ":") >= 7 {
		return true
	}
	for {
		i := strings.IndexByte(src, '.')
		if i < 0 || i+1 == len(src) {
			return false
		}
		src = src[i+1:]
		if c := src[0]; c >= 0x80 || '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' {
			return true
		}
	}
}

// webURL returns where s, found as a URL, leads, and whether a browser can
// open it.
func webURL(s string) (string, bool) {
	u, err := url.Parse(s)
	if err != nil {
		// An address such as 10.0.0.1:80 parses only as a host.
		if u, err = url.Parse("//" + s); err != nil {
			return "", false
		}
	}
	if u.Scheme == "" {
		u.Scheme = schemeHTTPS
	}
	return u.String(), u.Scheme == "http" || u.Scheme == schemeHTTPS
}
