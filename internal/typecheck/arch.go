package typecheck

import "go/types"

// WithArch sizes types as on goarch. An empty or unknown goarch leaves the
// sizes go/types assumes, those of amd64.
func WithArch(goarch string) Option {
	return func(conf *types.Config) {
		if sizes := types.SizesFor("gc", goarch); sizes != nil {
			conf.Sizes = sizes
		}
	}
}
