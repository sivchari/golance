// Package dep is the dependency package of the completion fixtures.
package dep

// Color is an enumeration.
type Color int

// Colors.
const (
	Red Color = iota
	Green
	Blue
)

// Config is a struct with exported and unexported members.
type Config struct {
	Name    string
	Timeout int
	secret  string
}

// Validate checks c.
func (c *Config) Validate() error { return nil }

func (c *Config) reset() {}

// NewConfig returns a Config.
func NewConfig(name string) *Config { return &Config{Name: name} }

// Old does nothing.
//
// Deprecated: use NewConfig.
func Old() {}

// Handler handles things.
type Handler func(name string) error

// Register registers h.
func Register(h Handler) {}

var hidden = 1
