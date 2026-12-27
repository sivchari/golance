package server

// This file is the one place golance reports work under way to the client.

import (
	"cmp"
	"context"
	"strconv"
	"sync"
	"time"

	"go.lsp.dev/protocol"
)

// createProgressTimeout bounds how long a progress waits for the client to
// answer window/workDoneProgress/create before it is dropped.
const createProgressTimeout = 5 * time.Second

// workProgress is one piece of work reported to the client. None of its methods
// waits for the client, and a nil one reports nothing.
//
// A client without window.workDoneProgress is told of the start and the end by
// window/logMessage: some clients show window/showMessage as a blocking modal.
type workProgress struct {
	s     *Server
	title string
	token protocol.ProgressToken // nil for a client without window.workDoneProgress

	// mu orders what is sent.
	mu sync.Mutex
	// creating is set until the client has answered for token, and held is
	// what to send if it accepts.
	creating bool
	held     []any
	refused  bool
}

// startProgress begins reporting work under title. token is the one the client
// sent with its request, or nil to have the client create one named after name.
func (s *Server) startProgress(name, title string, token protocol.ProgressToken) *workProgress {
	p := &workProgress{s: s, title: title}
	if !s.primary().workDoneProgress.Load() {
		s.logMessage(title)
		return p
	}
	begin := &protocol.WorkDoneProgressBegin{Kind: "begin", Title: title}
	if p.token = token; token != nil {
		p.send(begin)
		return p
	}
	// A token is good for one piece of work.
	p.token = protocol.String(name + "#" + strconv.FormatInt(s.primary().progressSeq.Add(1), 10))
	p.creating, p.held = true, []any{begin}
	if !s.spawn(p.create) {
		p.creating, p.refused = false, true
	}
	return p
}

// create asks the client for p's token and sends what waited for it.
func (p *workProgress) create(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, createProgressTimeout)
	defer cancel()
	_, err := p.s.rpc.Request(ctx, protocol.MethodWindowWorkDoneProgressCreate, &protocol.WorkDoneProgressCreateParams{Token: p.token})
	p.mu.Lock()
	defer p.mu.Unlock()
	if err != nil {
		p.s.logger.Printf("server: create progress: %v", err)
		p.refused = true
	} else {
		for _, value := range p.held {
			p.send(value)
		}
	}
	p.creating, p.held = false, nil
}

// report tells how far the work has come.
func (p *workProgress) report(percentage uint32, message string) {
	if p == nil || p.token == nil {
		return
	}
	value := &protocol.WorkDoneProgressReport{Kind: "report", Percentage: &percentage, Message: &message}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.refused:
	case p.creating:
		p.held = append(p.held[:1], value) // only the latest is worth sending late
	default:
		p.send(value)
	}
}

// end tells that the work is over, with message as its outcome.
func (p *workProgress) end(message string) {
	if p == nil {
		return
	}
	if p.token == nil {
		p.s.logMessage(p.title + ": " + cmp.Or(message, "done"))
		return
	}
	value := &protocol.WorkDoneProgressEnd{Kind: "end"}
	if message != "" {
		value.Message = &message
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.refused:
	case p.creating:
		p.held = append(p.held, value)
	default:
		p.send(value)
	}
}

func (p *workProgress) send(value any) {
	b, err := protocol.Marshal(value)
	if err != nil {
		p.s.logger.Printf("server: marshal progress value: %v", err)
		return
	}
	if err := p.s.rpc.Notify(protocol.MethodProgress, &protocol.ProgressParams{Token: p.token, Value: protocol.LSPAny(b)}); err != nil {
		p.s.logger.Printf("server: notify progress: %v", err)
	}
}
