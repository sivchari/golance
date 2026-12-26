package rpc

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestMessageEncode_MatchesJSONMarshal(t *testing.T) {
	tests := []struct {
		name string
		msg  message
	}{
		{name: "result", msg: message{ID: json.RawMessage("7"), Result: json.RawMessage(`[{"a":"<b> & c"}]`)}},
		{name: "null result", msg: message{ID: json.RawMessage(`"seven"`), Result: json.RawMessage("null")}},
		{name: "notification", msg: message{Method: "window/logMessage", Params: json.RawMessage(`{"message":"x\ny"}`)}},
		{name: "request", msg: message{ID: json.RawMessage("1"), Method: "workspace/configuration", Params: json.RawMessage(`{}`)}},
		{name: "error", msg: message{ID: json.RawMessage("1"), Error: &wireError{Code: -32603, Message: `"quoted" <failure>`, Data: json.RawMessage(`{"a":1}`)}}},
		{name: "nothing but the version", msg: message{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.msg.JSONRPC = jsonrpcVersion
			marshaled, err := json.Marshal(&tt.msg)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			encoded, err := tt.msg.encode()
			if err != nil {
				t.Fatalf("encode: %v", err)
			}

			var got, want any
			if err := json.Unmarshal(encoded, &got); err != nil {
				t.Fatalf("encode wrote no JSON: %v: %s", err, encoded)
			}
			if err := json.Unmarshal(marshaled, &want); err != nil {
				t.Fatalf("Unmarshal: %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("encode = %s, want the same value as %s", encoded, marshaled)
			}
		})
	}
}
