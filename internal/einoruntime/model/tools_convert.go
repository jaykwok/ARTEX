package model

import (
	"encoding/json"
	"fmt"

	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
)

// ToolInfoFromMap converts a raw JSON Schema map into an Eino *schema.ToolInfo.
func ToolInfoFromMap(name, desc string, rawSchema map[string]any) (*schema.ToolInfo, error) {
	info := &schema.ToolInfo{
		Name: name,
		Desc: desc,
	}
	if len(rawSchema) == 0 {
		return info, nil
	}
	b, err := json.Marshal(rawSchema)
	if err != nil {
		return nil, fmt.Errorf("marshal tool schema %q: %w", name, err)
	}
	var js jsonschema.Schema
	if err := json.Unmarshal(b, &js); err != nil {
		return nil, fmt.Errorf("unmarshal tool schema %q: %w", name, err)
	}
	info.ParamsOneOf = schema.NewParamsOneOfByJSONSchema(&js)
	return info, nil
}

// toolInfoToSchemaMap extracts a plain JSON-serializable map for a ToolInfo's parameters.
func toolInfoToSchemaMap(t *schema.ToolInfo) (map[string]any, error) {
	if t == nil || t.ParamsOneOf == nil {
		return map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		}, nil
	}
	js, err := t.ParamsOneOf.ToJSONSchema()
	if err != nil {
		return nil, fmt.Errorf("tool %q schema: %w", t.Name, err)
	}
	if js == nil {
		return map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		}, nil
	}
	b, err := json.Marshal(js)
	if err != nil {
		return nil, fmt.Errorf("marshal tool %q schema: %w", t.Name, err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("decode tool %q schema: %w", t.Name, err)
	}
	if _, ok := out["type"]; !ok {
		out["type"] = "object"
	}
	if out["type"] == "object" {
		if _, ok := out["properties"]; !ok {
			out["properties"] = map[string]any{}
		}
	}
	return out, nil
}

func intPtr(v int) *int { return &v }
