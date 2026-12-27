// Package rpc implements JSON-RPC 2.0 over stdio for the LSP server: framing,
// method dispatch, $/cancelRequest, and the initialize/shutdown/exit
// lifecycle. It is transport plumbing only — handlers own all LSP semantics.
package rpc

import "encoding/json"

const jsonrpcVersion = "2.0"

// message is the wire-level JSON-RPC 2.0 envelope. Method set means a
// request (ID present) or notification (ID absent); Method unset with ID
// present means a response to one of our own outgoing requests (see
// Server.Request).
type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *wireError      `json:"error,omitempty"`
}

// encode returns m as JSON, with ID, Params and Result copied as they are.
//
// They are already JSON, from the client or from protocol.Marshal, and
// json.Marshal would scan and rewrite them once more, which for the thousands
// of locations of a common symbol takes longer than finding them.
func (m *message) encode() ([]byte, error) {
	// Only strings and m.Error still need encoding.
	version, err := json.Marshal(m.JSONRPC)
	if err != nil {
		return nil, err
	}
	b := make([]byte, 0, len(m.ID)+len(m.Method)+len(m.Params)+len(m.Result)+128)
	b = append(append(b, `{"jsonrpc":`...), version...)
	raw := func(name string, value []byte) {
		if len(value) > 0 {
			b = append(append(append(append(b, `,"`...), name...), `":`...), value...)
		}
	}
	raw("id", m.ID)
	if m.Method != "" {
		method, err := json.Marshal(m.Method)
		if err != nil {
			return nil, err
		}
		raw("method", method)
	}
	raw("params", m.Params)
	raw("result", m.Result)
	if m.Error != nil {
		wire, err := json.Marshal(m.Error)
		if err != nil {
			return nil, err
		}
		raw("error", wire)
	}
	return append(b, '}'), nil
}

type wireError struct {
	Code    int32           `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (m *message) isRequest() bool      { return m.Method != "" && m.ID != nil }
func (m *message) isNotification() bool { return m.Method != "" && m.ID == nil }

// isResponse reports whether m is a response to one of our own
// server-initiated requests (see Server.Request): Method unset, ID present.
func (m *message) isResponse() bool { return m.Method == "" && m.ID != nil }
