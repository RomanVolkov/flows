package workflow

import (
	"encoding/json"
	"testing"
)

func TestResolveStepPortAcrossExpansionsAndNestedWorkflows(t *testing.T) {
	childSnap := &LaunchSnapshot{
		Compiled: &CompiledWorkflow{
			Definition: &Definition{
				ID:        "child-wf",
				NodeOrder: []string{"classify", "done"},
				Nodes: map[string]NodeSpec{
					"classify": {ID: "classify", Uses: "core.harness"},
					"done":     {ID: "done", Uses: "core.command"},
				},
			},
			Ports: map[string]PortSpec{
				"classify": {Fields: map[string]OutputFieldSpec{
					"findings": {Type: "array", Required: true},
				}},
				"done": {CompletionOnly: true},
			},
		},
	}

	rootSnap := &LaunchSnapshot{
		Compiled: &CompiledWorkflow{
			Definition: &Definition{
				ID:        "parent-wf",
				NodeOrder: []string{"solo", "branches", "loop"},
				Nodes: map[string]NodeSpec{
					"solo":     {ID: "solo", Uses: "core.harness"},
					"branches": {ID: "branches", Workflow: "child-wf"},
					"loop":     {ID: "loop", Workflow: "child-wf"},
				},
			},
			Ports: map[string]PortSpec{
				"solo":     {Fields: map[string]OutputFieldSpec{"approved": {Type: "boolean", Required: true}}},
				"branches": {IsArray: true},
				"loop":     {CompletionOnly: true},
			},
		},
		ChildSnapshots: map[string]*LaunchSnapshot{
			"child-wf": childSnap,
		},
	}

	if _, ok := ResolveStepPort(nil, "solo", "solo"); ok {
		t.Fatal("expected nil snapshot to return false")
	}

	cases := []struct {
		name       string
		stepKey    string
		stepID     string
		wantFound  bool
		wantShaped bool
	}{
		{"top level shaped", "solo", "solo", true, true},
		{"for_each nested shaped", "branches/item/alpha/classify", "classify", true, true},
		{"for_each nested completion only", "branches/item/alpha/done", "done", true, false},
		{"repeat nested shaped", "loop/repeat/2/classify", "classify", true, true},
		{"for_each item step itself", "solo/item/1", "solo", true, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			port, ok := ResolveStepPort(rootSnap, tc.stepKey, tc.stepID)
			if ok != tc.wantFound {
				t.Fatalf("found = %v, want %v", ok, tc.wantFound)
			}
			if ok && IsShapedPort(port) != tc.wantShaped {
				t.Fatalf("IsShapedPort = %v, want %v", IsShapedPort(port), tc.wantShaped)
			}
		})
	}
}

func TestPortResultSchemaAndValidateResultPayload(t *testing.T) {
	port := PortSpec{
		Fields: map[string]OutputFieldSpec{
			"approved": {Type: "boolean", Required: true},
			"count":    {Type: "integer", Required: true},
			"tags": {Type: "array", Required: true, Items: &struct {
				Type string `yaml:"type" json:"type"`
			}{Type: "string"}},
		},
	}
	schema, err := PortResultSchema(port)
	if err != nil {
		t.Fatal(err)
	}

	valid := []string{
		`{"approved":true,"count":3,"tags":["a","b"]}`,
		`{"approved":false,"count":0,"tags":[]}`,
	}
	for _, raw := range valid {
		if err := ValidateResultPayload(schema, json.RawMessage(raw)); err != nil {
			t.Fatalf("expected valid payload %s, got %v", raw, err)
		}
	}

	invalid := []string{
		`null`,
		`[]`,
		`{"approved":true,"count":3}`,
		`{"approved":true,"count":null,"tags":["a"]}`,
		`{"approved":"true","count":3,"tags":["a"]}`,
		`{"approved":true,"count":1.5,"tags":["a"]}`,
		`{"approved":true,"count":3,"tags":[1]}`,
	}
	for _, raw := range invalid {
		if err := ValidateResultPayload(schema, json.RawMessage(raw)); err == nil {
			t.Fatalf("expected invalid payload %s to fail", raw)
		}
	}
}
