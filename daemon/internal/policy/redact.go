package policy

import (
	"os"
	"sort"
	"strings"
	"sync"
)

const (
	// RedactedPlaceholder replaces matched secret values before persisting or sending to an LLM.
	RedactedPlaceholder = "[REDACTED]"
	// DefaultMinSecretLength avoids false positives on tiny strings and skips short payloads cheaply.
	DefaultMinSecretLength = 8
)

// Redactor scrubs known secret values from tool outputs and transcripts using an O(n+m) strings.Replacer.
// It holds secrets strictly in memory inside locusd and never logs or emits them.
type Redactor struct {
	mu       sync.RWMutex
	minLen   int
	secrets  map[string]struct{}
	replacer *strings.Replacer
}

func NewRedactor(minLen int) *Redactor {
	if minLen <= 0 {
		minLen = DefaultMinSecretLength
	}
	return &Redactor{
		minLen:  minLen,
		secrets: make(map[string]struct{}),
	}
}

// Add registers one or more plaintext secret values to scrub.
// Values shorter than minLen or empty are ignored.
func (r *Redactor) Add(values ...string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	changed := false
	for _, raw := range values {
		v := strings.TrimSpace(raw)
		if len(v) < r.minLen {
			continue
		}
		if _, exists := r.secrets[v]; !exists {
			r.secrets[v] = struct{}{}
			changed = true
		}
	}
	if changed {
		r.rebuildLocked()
	}
}

// AddEnv reads each named environment variable inside locusd and registers non-empty values for redaction.
func (r *Redactor) AddEnv(envNames ...string) {
	if r == nil {
		return
	}
	vals := make([]string, 0, len(envNames))
	for _, name := range envNames {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			vals = append(vals, v)
		}
	}
	r.Add(vals...)
}

func (r *Redactor) rebuildLocked() {
	if len(r.secrets) == 0 {
		r.replacer = nil
		return
	}
	// Sort longest first so a shorter token never partially replaces a longer secret.
	ordered := make([]string, 0, len(r.secrets))
	for s := range r.secrets {
		ordered = append(ordered, s)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if len(ordered[i]) != len(ordered[j]) {
			return len(ordered[i]) > len(ordered[j])
		}
		return ordered[i] < ordered[j]
	})
	pairs := make([]string, 0, len(ordered)*2)
	for _, s := range ordered {
		pairs = append(pairs, s, RedactedPlaceholder)
	}
	r.replacer = strings.NewReplacer(pairs...)
}

// Scrub replaces every registered secret in input with "[REDACTED]".
// Inputs shorter than minLen take a zero-allocation fast path.
func (r *Redactor) Scrub(input string) string {
	if r == nil || len(input) < r.minLen {
		return input
	}
	r.mu.RLock()
	rep := r.replacer
	r.mu.RUnlock()
	if rep == nil {
		return input
	}
	return rep.Replace(input)
}
