package policy

import (
	"strings"
	"testing"
)

func TestRedactorScrubsSecretsAndRespectsMinLen(t *testing.T) {
	r := NewRedactor(8)
	r.Add("short", "sk-secret-12345678", "sk-secret-12345678-extended")

	// Short input takes fast path unchanged.
	if got := r.Scrub("short"); got != "short" {
		t.Fatalf("expected short string unchanged, got %q", got)
	}

	// Longest secret wins before prefix.
	in := `{"stdout":"key=sk-secret-12345678-extended and secondary=sk-secret-12345678"}`
	got := r.Scrub(in)
	if strings.Contains(got, "sk-secret-12345678") {
		t.Fatalf("secret leaked in scrubbed output: %q", got)
	}
	want := `{"stdout":"key=[REDACTED] and secondary=[REDACTED]"}`
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestRedactorAddEnv(t *testing.T) {
	t.Setenv("LOCUS_TEST_SECRET_TOKEN", "ghp_superSecretTokenValue99")
	r := NewRedactor(DefaultMinSecretLength)
	r.AddEnv("LOCUS_TEST_SECRET_TOKEN")

	got := r.Scrub("Authorization: Bearer ghp_superSecretTokenValue99")
	if got != "Authorization: Bearer [REDACTED]" {
		t.Fatalf("unexpected env scrub output: %q", got)
	}
}
