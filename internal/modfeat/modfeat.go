// Package modfeat implements the editor features of go.mod and go.work files
// that need no go command and no server state. Positions are byte offsets into
// the text given.
package modfeat

// Range is the half-open byte range [Start, End) of a document.
type Range struct{ Start, End int }

// contains reports whether offset lies in r or at its end, where the cursor
// still touches it.
func (r Range) contains(offset int) bool { return r.Start <= offset && offset <= r.End }

// Edit replaces Range with New.
type Edit struct {
	Range Range
	New   string
}

// Severity is a diagnostic's, numbered as in the LSP specification.
type Severity uint8

// The severities reported.
const (
	SeverityError       Severity = 1
	SeverityWarning     Severity = 2
	SeverityInformation Severity = 3
)

// The diagnostic sources, gopls's names.
const (
	SourceSyntax  = "syntax"
	SourceTidy    = "go mod tidy"
	SourceWork    = "go.work file"
	SourceUpgrade = "go mod upgrade"
)

// Diagnostic is a problem in a document.
type Diagnostic struct {
	Range    Range
	Severity Severity
	Source   string
	Message  string
	Fixes    []Fix
}

// Fix is a quick fix: edits of the diagnosed document, or a command.
type Fix struct {
	Title   string
	Edits   []Edit
	Command *Command
}

// Action names what a Command does, gopls's command names.
type Action string

// The actions on a module.
const (
	ActionTidy          Action = "tidy"
	ActionVendor        Action = "vendor"
	ActionAdd           Action = "add_dependency"
	ActionRemove        Action = "remove_dependency"
	ActionUpgrade       Action = "upgrade_dependency"
	ActionCheckUpgrades Action = "check_upgrades"
	ActionReset         Action = "reset_go_mod_diagnostics"
	ActionVulncheck     Action = "run_govulncheck"
	ActionGoGetPackage  Action = "go_get_package"
)

// Command is something to run on a module, offered by a quick fix or a code
// lens.
type Command struct {
	Action Action
	Title  string
	Args   Args
}

// Args are a module command's arguments, under gopls's field names.
type Args struct {
	// URI is the go.mod file, or for go_get_package the Go file.
	URI            string   `json:"URI,omitempty"`
	URIs           []string `json:"URIs,omitempty"`
	ModulePath     string   `json:"ModulePath,omitempty"`
	OnlyDiagnostic bool     `json:"OnlyDiagnostic,omitempty"`
	GoCmdArgs      []string `json:"GoCmdArgs,omitempty"`
	AddRequire     bool     `json:"AddRequire,omitempty"`
	Modules        []string `json:"Modules,omitempty"`
	Pattern        string   `json:"Pattern,omitempty"`
	Pkg            string   `json:"Pkg,omitempty"`
}
