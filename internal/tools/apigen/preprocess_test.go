package main

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"
)

func TestPruneUnusedComponents(t *testing.T) {
	var doc map[string]any
	err := json.Unmarshal([]byte(`{
		"paths": {"/a": {"get": {"responses": {"200": {"$ref": "#/components/responses/Ok"}}}}},
		"components": {
			"securitySchemes": {"Unused": {"type": "http"}},
			"responses": {
				"Ok": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Used"}}}},
				"Unused": {"description": "x"}
			},
			"schemas": {
				"Used": {"properties": {"child": {"$ref": "#/components/schemas/UsedChild"}}},
				"UsedChild": {"type": "string"},
				"Orphan": {"properties": {"child": {"$ref": "#/components/schemas/OrphanChild"}}},
				"OrphanChild": {"type": "string"},
				"Webhook": {"x-intentional-orphan": true, "oneOf": [{"$ref": "#/components/schemas/WebhookMember"}]},
				"WebhookMember": {"type": "object"}
			}
		}
	}`), &doc)
	if err != nil {
		t.Fatal(err)
	}
	pruneUnusedComponents(doc)
	components := doc["components"].(map[string]any)
	for section, want := range map[string][]string{
		"securitySchemes": {"Unused"},
		"responses":       {"Ok"},
		// Orphan goes first, then OrphanChild on the next pass. The marked
		// schema stays, and keeps its member.
		"schemas": {"Used", "UsedChild", "Webhook", "WebhookMember"},
	} {
		got := slices.Sorted(maps.Keys(components[section].(map[string]any)))
		if !slices.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", section, got, want)
		}
	}
}
