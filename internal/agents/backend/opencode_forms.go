package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

type ocForm struct {
	ID        string           `json:"id"`
	SessionID string           `json:"sessionID"`
	Title     string           `json:"title"`
	Fields    []map[string]any `json:"fields"`
}

func (f ocForm) schema() (map[string]any, error) {
	properties := map[string]any{}
	required := []string{}
	conditions := []any{}
	for _, field := range f.Fields {
		key, _ := field["key"].(string)
		kind, _ := field["type"].(string)
		if key == "" {
			return nil, fmt.Errorf("OpenCode form field is missing its key")
		}
		property := map[string]any{"type": kind}
		for _, k := range []string{"title", "description", "default", "minimum", "maximum", "minLength", "maxLength", "pattern", "format"} {
			if v, ok := field[k]; ok {
				property[k] = v
			}
		}
		choices := []any{}
		if options, ok := field["options"].([]any); ok {
			for _, raw := range options {
				option, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				choices = append(choices, map[string]any{"const": option["value"], "title": option["label"], "description": option["description"]})
			}
		}
		switch kind {
		case "string":
			if len(choices) > 0 {
				property["oneOf"] = choices
			}
		case "number", "integer", "boolean":
		case "multiselect":
			property["type"] = "array"
			property["items"] = map[string]any{"type": "string", "oneOf": choices}
			property["uniqueItems"] = true
			for _, k := range []string{"minItems", "maxItems"} {
				if v, ok := field[k]; ok {
					property[k] = v
				}
			}
		case "external":
			property["type"] = "string"
			property["description"] = fmt.Sprintf("Complete the external step at %v before replying.", field["url"])
		default:
			return nil, fmt.Errorf("unsupported OpenCode form field %q", kind)
		}
		if hidden, _ := field["hidden"].(bool); hidden {
			if value, ok := field["default"]; ok {
				property = map[string]any{"const": value}
			}
		}
		properties[key] = property
		if needed, _ := field["required"].(bool); needed {
			when, _ := field["when"].([]any)
			if len(when) == 0 {
				required = append(required, key)
			} else {
				tests := []any{}
				for _, raw := range when {
					condition, ok := raw.(map[string]any)
					if !ok {
						continue
					}
					property := map[string]any{"const": condition["value"]}
					if condition["op"] == "neq" {
						property = map[string]any{"not": property}
					}
					tests = append(tests, map[string]any{"properties": map[string]any{fmt.Sprint(condition["key"]): property}, "required": []string{fmt.Sprint(condition["key"])}})
				}
				conditions = append(conditions, map[string]any{"if": map[string]any{"allOf": tests}, "then": map[string]any{"required": []string{key}}})
			}
		}
	}
	if len(properties) == 0 {
		return nil, fmt.Errorf("OpenCode form contains no fields")
	}
	schema := map[string]any{"type": "object", "title": f.Title, "properties": properties, "required": required, "additionalProperties": false}
	if len(conditions) > 0 {
		schema["allOf"] = conditions
	}
	return schema, nil
}
func (o *OpenCode) answerForm(ctx context.Context, base string, form ocForm, sink Sink) error {
	schema, err := form.schema()
	if err != nil {
		return err
	}
	prompt := form.Title
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		answer, err := sink.Ask(ctx, Question{Prompt: prompt, InputID: form.ID, Schema: schema})
		if err != nil {
			return err
		}
		var value map[string]any
		if json.Unmarshal([]byte(answer), &value) != nil || value == nil {
			prompt = form.Title + "\nPlease reply with a JSON object matching the form."
			continue
		}
		err = o.call(ctx, "POST", base+"/form/"+url.PathEscape(form.ID)+"/reply", map[string]any{"answer": value}, nil)
		if err == nil {
			return nil
		}
		// The native server is authoritative for conditional fields and validation.
		if strings.Contains(err.Error(), "returned HTTP 400") {
			prompt = form.Title + "\nThe previous answer failed native form validation. Check the fields and reply again."
			continue
		}
		return fmt.Errorf("OpenCode form reply was not confirmed: %w", err)
	}
}
