package policy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// CanonicalJSON renders v as deterministic JSON (sorted object keys, no extraneous whitespace).
// If v is a string or []byte, it is parsed with UseNumber() first to preserve exact numeric text.
func CanonicalJSON(v any) (string, error) {
	if v == nil {
		return "{}", nil
	}
	var raw []byte
	switch val := v.(type) {
	case string:
		if len(bytes.TrimSpace([]byte(val))) == 0 {
			return "{}", nil
		}
		raw = []byte(val)
	case []byte:
		if len(bytes.TrimSpace(val)) == 0 {
			return "{}", nil
		}
		raw = val
	case json.RawMessage:
		if len(bytes.TrimSpace(val)) == 0 {
			return "{}", nil
		}
		raw = val
	default:
		b, err := json.Marshal(val)
		if err != nil {
			return "", fmt.Errorf("marshal canonical source: %w", err)
		}
		raw = b
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var generic any
	if err := dec.Decode(&generic); err != nil {
		return "", fmt.Errorf("decode canonical json: %w", err)
	}
	out, err := json.Marshal(generic)
	if err != nil {
		return "", fmt.Errorf("marshal canonical json: %w", err)
	}
	return string(out), nil
}

// ComputeIdempotencyKey implements Invariant 5:
// key = sha256(task_id + ":" + step_index + ":" + tool_name + ":" + canonical_args_json)
func ComputeIdempotencyKey(taskID string, stepIndex int, toolName, canonicalArgsJSON string) string {
	material := fmt.Sprintf("%s:%d:%s:%s", taskID, stepIndex, toolName, canonicalArgsJSON)
	sum := sha256.Sum256([]byte(material))
	return hex.EncodeToString(sum[:])
}
