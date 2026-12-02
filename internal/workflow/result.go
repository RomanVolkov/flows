package workflow

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
)

// IsShapedPort reports whether a compiled step port requires a structured output
// object rather than completion-only exit semantics.
func IsShapedPort(port PortSpec) bool {
	return !port.CompletionOnly && (len(port.Fields) > 0 || len(port.ResolvedSchema) > 0)
}

// PortResultSchema returns the pinned JSON schema for a shaped step port.
func PortResultSchema(port PortSpec) (json.RawMessage, error) {
	if len(port.ResolvedSchema) > 0 {
		return port.ResolvedSchema, nil
	}
	if len(port.Fields) == 0 {
		return nil, nil
	}
	var required []string
	for key, field := range port.Fields {
		if field.Required {
			required = append(required, key)
		}
	}
	slices.Sort(required)
	return json.Marshal(map[string]any{"type": "object", "properties": port.Fields, "required": required})
}

// ResolveStepPort walks snapshot using stepKey (and stepID fallback) to locate
// the pinned PortSpec for a step, including steps inside for_each, repeat, and
// nested child workflows.
func ResolveStepPort(snapshot *LaunchSnapshot, stepKey, stepID string) (PortSpec, bool) {
	if snapshot == nil || snapshot.Compiled == nil || snapshot.Compiled.Definition == nil {
		return PortSpec{}, false
	}
	parts := strings.Split(stepKey, "/")
	cur := snapshot
	for i := 0; i < len(parts); {
		seg := parts[i]
		if (seg == "item" || seg == "repeat") && i+1 < len(parts) {
			i += 2
			continue
		}
		if i+1 < len(parts) {
			node, ok := cur.Compiled.Definition.Nodes[seg]
			if !ok {
				break
			}
			j := i + 1
			for j+1 < len(parts) && (parts[j] == "item" || parts[j] == "repeat") {
				j += 2
			}
			if j >= len(parts) {
				port, found := cur.Compiled.Ports[seg]
				return port, found
			}
			if node.Workflow != "" {
				child := cur.ChildSnapshots[node.Workflow]
				if child == nil {
					return PortSpec{}, false
				}
				cur = child
				i = j
				continue
			}
		}
		if port, ok := cur.Compiled.Ports[seg]; ok {
			return port, true
		}
		i++
	}
	if port, ok := cur.Compiled.Ports[stepID]; ok {
		return port, true
	}
	return PortSpec{}, false
}

// ValidateResultPayload validates a JSON result object against a pinned port schema.
func ValidateResultPayload(schemaRaw, payloadRaw json.RawMessage) error {
	var schema struct {
		Type       string   `json:"type"`
		Required   []string `json:"required"`
		Properties map[string]struct {
			Type  string `json:"type"`
			Items *struct {
				Type string `json:"type"`
			} `json:"items"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(schemaRaw, &schema); err != nil {
		return fmt.Errorf("invalid pinned schema: %w", err)
	}
	var data map[string]any
	if err := json.Unmarshal(payloadRaw, &data); err != nil || data == nil {
		return fmt.Errorf("expected a JSON object")
	}
	if len(schema.Properties) == 0 && len(schema.Required) == 0 {
		return nil
	}
	for _, req := range schema.Required {
		val, ok := data[req]
		if !ok || val == nil {
			return fmt.Errorf("missing required field %q", req)
		}
	}
	for field, prop := range schema.Properties {
		val, ok := data[field]
		if !ok || prop.Type == "" {
			continue
		}
		if !matchesSchemaType(val, prop.Type) {
			return fmt.Errorf("expected %s for %q", prop.Type, field)
		}
		if prop.Type == "array" && prop.Items != nil && prop.Items.Type != "" {
			arr, _ := val.([]any)
			for i, elem := range arr {
				if !matchesSchemaType(elem, prop.Items.Type) {
					return fmt.Errorf("expected array item type %s for %s[%d]", prop.Items.Type, field, i)
				}
			}
		}
	}
	return nil
}

func matchesSchemaType(v any, typ string) bool {
	switch typ {
	case "string":
		_, ok := v.(string)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "number":
		_, ok := v.(float64)
		return ok
	case "integer":
		f, ok := v.(float64)
		return ok && math.Trunc(f) == f
	case "array":
		_, ok := v.([]any)
		return ok
	case "object":
		_, ok := v.(map[string]any)
		return ok
	default:
		return true
	}
}
