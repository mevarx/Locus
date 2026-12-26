package ipc

import (
	"encoding/json"
	"time"
)

// Envelope matches protocol/schemas/envelope.schema.json.
type Envelope struct {
	Seq     int64           `json:"seq"`
	Kind    string          `json:"kind"`
	TS      string          `json:"ts"`
	Payload json.RawMessage `json:"payload"`
}

// ClientFrame represents a client-to-server NDJSON frame.
type ClientFrame struct {
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
}

func NewEnvelope(seq int64, kind string, payload any) (Envelope, error) {
	var raw json.RawMessage
	switch v := payload.(type) {
	case json.RawMessage:
		raw = v
	case []byte:
		raw = v
	case string:
		raw = json.RawMessage(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return Envelope{}, err
		}
		raw = b
	}
	return Envelope{
		Seq:     seq,
		Kind:    kind,
		TS:      time.Now().UTC().Format(time.RFC3339Nano),
		Payload: raw,
	}, nil
}
