package server

import (
	"go/doc"
	"go/doc/comment"
	"strings"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/langfeat"
)

// The values of gopls's hoverKind setting.
const (
	hoverFull            = "FullDocumentation"
	hoverNoDocumentation = "NoDocumentation"
	hoverSynopsis        = "SynopsisDocumentation"
	hoverSingleLine      = "SingleLine"
)

// hoverOptions are the client's hover settings, named as gopls names them; a
// nil field keeps the default.
type hoverOptions struct {
	kind         *string // hoverKind
	linkTarget   *string // linkTarget
	linksInHover *bool   // linksInHover, "gopls" counting as true
}

// setHoverOptions replaces the hover settings.
func (s *Server) setHoverOptions(o hoverOptions) { s.hoverSettings.Store(&o) }

// hoverStyle is how a hover is written for this client.
type hoverStyle struct {
	plaintext  bool
	markdown   bool // the client asked for markdown, rather than nothing
	kind       string
	linkTarget string // "" leaves out the link under a hover
	links      bool
}

func (s *Server) hoverStyle() hoverStyle {
	style := hoverStyle{kind: hoverFull, linkTarget: "pkg.go.dev", links: true}
	// The primary session holds what the client said of itself.
	if format := s.primary().contentFormat.Load(); format != nil {
		style.plaintext = *format == protocol.MarkupKindPlainText
		style.markdown = *format == protocol.MarkupKindMarkdown
	}
	o := s.primary().hoverSettings.Load()
	if o == nil {
		return style
	}
	if o.kind != nil {
		style.kind = *o.kind
	}
	if o.linkTarget != nil {
		style.linkTarget = *o.linkTarget
	}
	if o.linksInHover != nil {
		style.links = *o.linksInHover
	}
	return style
}

// docLinkBase is where a doc link points when the name it spells has no
// declaration to point at.
func (st hoverStyle) docLinkBase() string {
	if st.linkTarget == "" {
		return pkgGoDev
	}
	return "https://" + st.linkTarget
}

// hoverText is what one hover says, before it is written in a style.
type hoverText struct {
	info   *langfeat.HoverInfo
	scope  *docScope // what info.Doc's links resolve against
	since  string    // "Added in go1.N"
	link   string    // the URL of info.Link, "" for none
	module string    // the lines under a package clause
}

// signature returns the declaration with its note on the first line.
func (h *hoverText) signature(text string) string {
	if h.info.Note == "" {
		return text
	}
	first, rest, more := strings.Cut(text, "\n")
	first += " // " + h.info.Note
	if more {
		first += "\n" + rest
	}
	return first
}

// write returns the hover in the given style, "" if the style has none.
func (h *hoverText) write(style hoverStyle) string {
	info := h.info
	sig := h.signature(info.Signature)
	switch style.kind {
	case hoverSingleLine:
		if info.IsPackage() {
			return ""
		}
		// One line leaves no room for the layout note.
		if info.Brief != "" {
			return info.Brief
		}
		return info.Signature
	case hoverNoDocumentation:
		if info.Methods != "" {
			sig += "\n" + info.Methods
		}
		if style.plaintext {
			return sig
		}
		return fenced(sig)
	}
	if style.plaintext {
		return h.plaintext(style, sig)
	}
	return h.markdown(style, sig)
}

// fenced returns code as a Go code block. A declaration printed with the
// comment trailing it ends in a newline, which only plain text keeps.
func fenced(code string) string { return "```go\n" + strings.Trim(code, "\n") + "\n```" }

func (h *hoverText) markdown(style hoverStyle, sig string) string {
	info := h.info
	var embedded, methods string
	if info.Embedded != "" {
		embedded = "```go\n" + info.Embedded + "```"
	}
	if info.Methods != "" {
		methods = fenced(info.Methods)
	}
	var documentation string
	switch {
	case info.Doc == "":
	case style.kind == hoverSynopsis:
		documentation = commentMarkdown(new(doc.Package).Synopsis(info.Doc), style)
	default:
		documentation = h.scope.markdown(info.Doc)
	}
	var link string
	if h.link != "" {
		link = "[`" + info.Link.Text + "` on " + style.linkTarget + "](" + h.link + ")"
	}
	return joinNonEmpty("\n\n---\n\n",
		fenced(sig),
		joinNonEmpty("\n\n", documentation, embedded, methods),
		joinNonEmpty("\n\n", h.module, h.since, link),
	)
}

func (h *hoverText) plaintext(style hoverStyle, sig string) string {
	info := h.info
	var documentation string
	switch {
	case info.Doc == "":
	case style.kind == hoverSynopsis:
		documentation = new(doc.Package).Synopsis(info.Doc)
	default:
		documentation = h.scope.plaintext(info.Doc)
	}
	return joinNonEmpty("\n",
		sig,
		documentation,
		joinNonEmpty("\n\n", info.Embedded, info.Methods),
		h.since,
		h.module,
	)
}

func joinNonEmpty(sep string, parts ...string) string {
	var b strings.Builder
	for _, p := range parts {
		if p == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString(sep)
		}
		b.WriteString(p)
	}
	return b.String()
}

// commentMarkdown renders a doc comment as markdown with no package to look
// its names up in: a doc link is one only if it spells a package.
func commentMarkdown(text string, style hoverStyle) string {
	pr := comment.Printer{
		DocLinkBaseURL: style.docLinkBase(),
		// The anchors the printer adds by default show as text.
		HeadingID: func(*comment.Heading) string { return "" },
	}
	return string(pr.Markdown(new(comment.Parser).Parse(text)))
}
