package server

// This file holds the session's configuration state and the protocol
// exchanges that feed it (see settings.go for the parsing and precedence
// rules).

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
)

// pullConfigurationTimeout bounds a workspace/configuration request.
const pullConfigurationTimeout = 10 * time.Second

// configHoldTimeout bounds how long the first workspace load waits for the
// client's configuration, so that build settings arriving right after
// "initialize" do not cost a second load. A client that supports
// workspace/configuration answers within milliseconds; one that does not
// answer at all only delays startup by this much.
const configHoldTimeout = time.Second

// configState is the session's client configuration.
type configState struct {
	mu   sync.Mutex
	init userSettings // initializationOptions
	// client is the latest configuration the client sent after "initialize".
	client userSettings
	// issued and applied order the client layer's writers: a pull is stale
	// once something newer than its request has been applied.
	issued, applied uint64
	// load is the graph configuration currently asked for.
	load atomic.Pointer[graph.Options]

	pull atomic.Bool // the client supports workspace/configuration
	// ready is closed once the client's configuration has first arrived, or
	// the pull for it has failed. nil for a Server not built by New.
	ready     chan struct{}
	readyOnce sync.Once

	rootURI atomic.Pointer[uri.URI] // scope of the pulled configuration

	ignoredMu   sync.Mutex
	ignoredSeen string // the unsupported keys last logged

	// analyses and staticcheck are the analyzer settings last applied.
	analyses    map[string]bool
	staticcheck *bool
}

func (c *configState) markReady() {
	if c.ready != nil {
		c.readyOnce.Do(func() { close(c.ready) })
	}
}

// reportSettings logs what parsing p dropped. The unsupported-key line is
// logged only when the set changes, since clients resend their whole
// configuration often.
func (s *Server) reportSettings(p *parsedSettings) {
	for _, problem := range p.problems {
		s.logger.Printf("golance: ignoring setting: %s", problem)
	}
	if len(p.ignored) == 0 {
		return
	}
	keys := strings.Join(p.ignored, ", ")
	s.config.ignoredMu.Lock()
	defer s.config.ignoredMu.Unlock()
	if keys != s.config.ignoredSeen {
		s.config.ignoredSeen = keys
		s.logger.Printf("golance: unsupported settings: %s", keys)
	}
}

// applyInitializationOptions installs initialize's options as the base
// configuration layer.
func (s *Server) applyInitializationOptions(raw protocol.LSPAny) {
	p := parseSettings(raw)
	s.reportSettings(&p)
	s.config.mu.Lock()
	defer s.config.mu.Unlock()
	s.config.init = p.settings
	s.applySettingsLocked()
}

// applyClientSettings replaces the client configuration layer, unless
// something newer than ticket is already in place. It reloads the workspace
// if the load configuration changed, and tells the client to re-request what
// the other settings affect.
func (s *Server) applyClientSettings(ticket uint64, settings userSettings) {
	s.config.mu.Lock()
	if ticket < s.config.applied {
		s.config.mu.Unlock()
		return
	}
	s.config.applied = ticket
	s.config.client = settings
	loadChanged := s.applySettingsLocked()
	s.config.mu.Unlock()

	if loadChanged {
		if s.set != nil {
			// GOWORK decides which session a file belongs to.
			s.set.rebalance()
		}
		for _, sess := range s.sessions() {
			// reloadForConfig waits for a first load still under way, which
			// begins again under the new configuration instead of ending under
			// the old one, if it ends at all.
			sess.loads.stop()
			sess.spawn(sess.reloadForConfig)
		}
	}
}

// applySettingsLocked publishes the effective settings and reports whether
// the load configuration changed. s.config.mu must be held.
func (s *Server) applySettingsLocked() (loadChanged bool) {
	effective := s.config.init.overlay(s.config.client)
	s.setHintsEnabled(effective.hintSet())
	s.setCodeLensesEnabled(effective.codeLensSet())
	s.templateExts.Store(effective.templateExtensions)
	features := effective.editorFeatures()
	s.setHoverOptions(hoverOptions{kind: features.hoverKind, linkTarget: features.linkTarget, linksInHover: features.linksInHover})
	s.setEditorPreferences(features)
	s.applyAnalyzerSettingsLocked(features)
	next := effective.loadOptions()
	previous := s.config.load.Swap(&next)
	var previousKey string
	if previous != nil {
		previousKey = previous.ConfigKey()
	}
	return previousKey != next.ConfigKey()
}

// applyAnalyzerSettingsLocked hands the analyzer settings on when they have
// changed, which runs the analyzers again. s.config.mu must be held.
func (s *Server) applyAnalyzerSettingsLocked(effective featureSettings) {
	if !maps.Equal(effective.analyses, s.config.analyses) {
		s.config.analyses = effective.analyses
		s.SetAnalyses(effective.analyses)
	}
	was, is := s.config.staticcheck, effective.staticcheck
	if (was == nil) != (is == nil) || (was != nil && *was != *is) {
		s.config.staticcheck = is
		s.SetStaticcheck(is)
	}
}

// nextTicket orders one write to the client configuration layer.
func (s *Server) nextTicket() uint64 {
	s.config.mu.Lock()
	defer s.config.mu.Unlock()
	s.config.issued++
	return s.config.issued
}

// configured returns opts with the configuration the client currently asks
// for. Before any has been set, opts is returned unchanged.
func (s *Server) configured(opts graph.Options) graph.Options {
	if load := s.primary().config.load.Load(); load != nil {
		opts.BuildFlags, opts.Env, opts.DirectoryFilters = load.BuildFlags, load.Env, load.DirectoryFilters
	}
	if s.key.ignoreWork {
		env := maps.Clone(opts.Env)
		if env == nil {
			env = make(map[string]string)
		}
		env[envGOWORK] = goWorkOff
		opts.Env = env
	}
	return opts
}

// desiredConfigKey is the Options.ConfigKey of the configuration currently
// asked for.
func (s *Server) desiredConfigKey() string {
	opts := s.configured(graph.Options{})
	return opts.ConfigKey()
}

// handleDidChangeConfiguration answers workspace/didChangeConfiguration.
// Settings carried in the notification are applied directly. One without any
// (null, empty, or only other servers' settings) makes golance pull them from
// a client that supports workspace/configuration.
func (s *Server) handleDidChangeConfiguration(_ context.Context, params json.RawMessage) error {
	var p protocol.DidChangeConfigurationParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return err
	}
	parsed := parseSettings(p.Settings)
	s.reportSettings(&parsed)
	switch {
	case parsed.present:
		s.applyClientSettings(s.nextTicket(), parsed.settings)
		s.config.markReady()
	case s.config.pull.Load():
		ticket := s.nextTicket()
		s.rpc.Go(func(ctx context.Context) { s.pullConfiguration(ctx, ticket) })
		return nil
	case len(parsed.problems) > 0:
		// Settings golance cannot read at all degrade to the defaults.
		s.applyClientSettings(s.nextTicket(), userSettings{})
	}
	s.refreshOnConfigurationChange()
	return nil
}

// refreshOnConfigurationChange asks the client to re-request what settings
// affect, so open files pick the change up without waiting for an edit.
func (s *Server) refreshOnConfigurationChange() {
	if s.inlayHintRefreshSupport.Load() {
		s.rpc.Go(s.refreshInlayHints)
	}
	if s.codeLensRefreshSupport.Load() {
		s.rpc.Go(s.refreshCodeLens)
	}
}

// pullConfiguration requests the "gopls" configuration section and applies it
// as the client layer.
func (s *Server) pullConfiguration(ctx context.Context, ticket uint64) {
	defer s.config.markReady()
	ctx, cancel := context.WithTimeout(ctx, pullConfigurationTimeout)
	defer cancel()

	section := goplsSection
	raw, err := s.rpc.Request(ctx, protocol.MethodWorkspaceConfiguration, &protocol.ConfigurationParams{
		Items: []protocol.ConfigurationItem{{ScopeURI: s.config.rootURI.Load(), Section: &section}},
	})
	if err != nil {
		s.logger.Printf("golance: workspace/configuration: %v", err)
		return
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || len(items) == 0 {
		s.logger.Printf("golance: workspace/configuration: unexpected result %s", raw)
		return
	}
	parsed := parseSettings(protocol.LSPAny(items[0]))
	s.reportSettings(&parsed)
	s.applyClientSettings(ticket, parsed.settings)
	s.refreshOnConfigurationChange()
}

// awaitConfiguration holds the first workspace load until the client's
// configuration has arrived, for a client that can be asked for it (see
// configHoldTimeout).
func (s *Server) awaitConfiguration(ctx context.Context) {
	config := &s.primary().config
	if !config.pull.Load() || config.ready == nil {
		return
	}
	select {
	case <-config.ready:
	case <-time.After(configHoldTimeout):
	case <-ctx.Done():
	}
}
