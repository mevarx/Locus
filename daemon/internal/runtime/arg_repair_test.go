package runtime

import (
	"reflect"
	"strings"
	"testing"
)

func TestRepairToolArgsDecodesExpectedContainers(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"tags": map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "string"},
			},
			"meta": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"count": map[string]any{"type": "integer"},
				},
			},
			"items": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"nested": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"ok": map[string]any{"type": "boolean"},
							},
						},
					},
				},
			},
		},
	}

	args := map[string]any{
		"tags":  `["a", "b"]`,
		"meta":  `{"count": 2}`,
		"items": `[{"nested": "{\"ok\": true}"}]`,
	}

	got, paths := RepairToolArgs(args, schema)
	if len(paths) != 4 {
		t.Fatalf("expected 4 repaired paths, got %v", paths)
	}
	for _, p := range paths {
		if strings.Contains(p, "true") || strings.Contains(p, "count") {
			t.Fatalf("repair log must contain paths only, got %q", p)
		}
	}
	if !reflect.DeepEqual(got["tags"], []any{"a", "b"}) {
		t.Fatalf("unexpected tags: %#v", got["tags"])
	}
	meta, ok := got["meta"].(map[string]any)
	if !ok || meta["count"] != float64(2) {
		t.Fatalf("unexpected meta: %#v", got["meta"])
	}
	items, ok := got["items"].([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("unexpected items: %#v", got["items"])
	}
	nested := items[0].(map[string]any)["nested"].(map[string]any)
	if nested["ok"] != true {
		t.Fatalf("expected nested.ok == true, got %#v", nested)
	}
	// Original args must remain unmodified.
	if _, stillStr := args["tags"].(string); !stillStr {
		t.Fatalf("original args map was mutated")
	}
}

func TestRepairToolArgsPreservesStringAndOpenBranches(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"plain": map[string]any{"type": "string"},
			"union": map[string]any{
				"anyOf": []any{
					map[string]any{"type": "string"},
					map[string]any{"type": "object", "properties": map[string]any{}},
				},
			},
			"open_map": map[string]any{
				"type":                 "object",
				"additionalProperties": true,
				"properties":           map[string]any{},
			},
		},
	}
	args := map[string]any{
		"plain":    `{"keep": "string"}`,
		"union":    `{"keep": "string"}`,
		"open_map": map[string]any{"dynamic": `["keep"]`},
	}
	got, paths := RepairToolArgs(args, schema)
	if len(paths) != 0 {
		t.Fatalf("expected no repairs, got %v", paths)
	}
	if got["plain"] != `{"keep": "string"}` || got["union"] != `{"keep": "string"}` {
		t.Fatalf("expected string branches preserved, got %#v", got)
	}
	if got["open_map"].(map[string]any)["dynamic"] != `["keep"]` {
		t.Fatalf("expected open map value preserved, got %#v", got["open_map"])
	}
}

func TestRepairToolArgsRejectsDuplicateKeysMalformedAndCycles(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"obj": map[string]any{"type": "object"},
			"cyc": map[string]any{"$ref": "#/$defs/loop"},
		},
		"$defs": map[string]any{
			"loop": map[string]any{"$ref": "#/$defs/loop"},
		},
	}
	args := map[string]any{
		"obj": `{"a": 1, "a": 2}`,
		"cyc": `{"x": 1}`,
	}
	got, paths := RepairToolArgs(args, schema)
	if len(paths) != 0 {
		t.Fatalf("expected duplicate keys & cyclic ref to skip repair, got %v", paths)
	}
	if _, ok := got["obj"].(string); !ok {
		t.Fatalf("expected duplicate-key JSON left as string, got %#v", got["obj"])
	}

	malformedArgs := map[string]any{
		"obj": `{bad json`,
	}
	got, paths = RepairToolArgs(malformedArgs, schema)
	if len(paths) != 0 {
		t.Fatalf("expected malformed JSON skipped, got %v", paths)
	}
	if got["obj"] != `{bad json` {
		t.Fatalf("unexpected malformed result: %#v", got["obj"])
	}

	trailingArgs := map[string]any{
		"obj": `{"a":1} trailing`,
	}
	got, paths = RepairToolArgs(trailingArgs, schema)
	if len(paths) != 0 || got["obj"] != `{"a":1} trailing` {
		t.Fatalf("expected trailing tokens rejected, got paths=%v obj=%#v", paths, got["obj"])
	}
}

func TestRepairToolArgsResolvesLocalDefs(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"$defs": map[string]any{
			"filter": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"ids": map[string]any{
						"type":  "array",
						"items": map[string]any{"type": "string"},
					},
				},
			},
		},
		"properties": map[string]any{
			"where": map[string]any{"$ref": "#/$defs/filter"},
		},
	}
	got, paths := RepairToolArgs(map[string]any{
		"where": `{"ids": "[\"1\", \"2\"]"}`,
	}, schema)
	if len(paths) != 2 {
		t.Fatalf("expected 2 repairs via $defs, got %v", paths)
	}
	ids := got["where"].(map[string]any)["ids"].([]any)
	if !reflect.DeepEqual(ids, []any{"1", "2"}) {
		t.Fatalf("unexpected ids: %#v", ids)
	}
}
