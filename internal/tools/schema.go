package tools

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
)

var (
	errInvalidInput = errors.New("invalid input")

	errUnknownInputField = errors.New("unknown input field")
)

type Property struct {
	Type     string `json:"-"`
	Nullable bool   `json:"-"`

	Description          string              `json:"description,omitempty"`
	Enum                 []string            `json:"enum,omitempty"`
	Items                *Property           `json:"items,omitzero"`
	MinItems             *int                `json:"minItems,omitzero"`
	Properties           map[string]Property `json:"properties,omitempty"`
	Required             []string            `json:"required,omitempty"`
	AdditionalProperties *bool               `json:"additionalProperties,omitzero"`
}

func (p Property) MarshalJSONTo(enc *jsontext.Encoder) error {
	type wire struct {
		Type                 any                 `json:"type"`
		Description          string              `json:"description,omitempty"`
		Enum                 []string            `json:"enum,omitempty"`
		Items                *Property           `json:"items,omitzero"`
		MinItems             *int                `json:"minItems,omitzero"`
		Properties           map[string]Property `json:"properties,omitempty"`
		Required             []string            `json:"required,omitempty"`
		AdditionalProperties *bool               `json:"additionalProperties,omitzero"`
	}
	typ := any(p.Type)
	if p.Nullable {
		typ = []string{p.Type, "null"}
	}
	return json.MarshalEncode(enc, wire{
		Type:                 typ,
		Description:          p.Description,
		Enum:                 p.Enum,
		Items:                p.Items,
		MinItems:             p.MinItems,
		Properties:           p.Properties,
		Required:             p.Required,
		AdditionalProperties: p.AdditionalProperties,
	})
}

type Parameters struct {
	Properties map[string]Property `json:"properties"`
	Required   []string            `json:"required,omitempty"`
}

func (p Parameters) MarshalJSONTo(enc *jsontext.Encoder) error {
	type wire struct {
		Type                 string              `json:"type"`
		Properties           map[string]Property `json:"properties"`
		Required             []string            `json:"required,omitempty"`
		AdditionalProperties bool                `json:"additionalProperties"`
	}
	return json.MarshalEncode(enc, wire{
		Type:                 "object",
		Properties:           p.Properties,
		Required:             p.Required,
		AdditionalProperties: false,
	})
}

// Unmarshal validates input against schema then deserializes into T.
func Unmarshal[T any](schema Parameters, input jsontext.Value) (T, error) {
	var (
		zero   T
		fields map[string]jsontext.Value
	)
	if err := json.Unmarshal(input, &fields); err != nil {
		return zero, fmt.Errorf("%w: %w", errInvalidInput, err)
	}

	if err := validateProperties("", schema.Properties, schema.Required, false, fields); err != nil {
		return zero, err
	}

	var v T
	if err := json.Unmarshal(input, &v); err != nil {
		return zero, fmt.Errorf("%w: %w", errInvalidInput, err)
	}
	return v, nil
}

func validateProperties(path string, properties map[string]Property, required []string, additional bool, fields map[string]jsontext.Value) error {
	for name := range fields {
		if _, ok := properties[name]; !ok && !additional {
			return fmt.Errorf("%w %q", errUnknownInputField, childPath(path, name))
		}
	}
	for name, prop := range properties {
		raw, ok := fields[name]
		if !ok {
			continue
		}
		if err := validateProperty(childPath(path, name), prop, raw); err != nil {
			return err
		}
	}
	for _, name := range required {
		if _, ok := fields[name]; !ok {
			return fmt.Errorf("missing required field %q", childPath(path, name))
		}
	}
	return nil
}

func validateProperty(name string, prop Property, raw jsontext.Value) error {
	first := raw[0]
	if first == 'n' {
		if prop.Nullable {
			return nil
		}
		return fmt.Errorf("field %q: expected %s, got null", name, prop.Type)
	}
	switch prop.Type {
	case "string":
		if first != '"' {
			return fmt.Errorf("field %q: expected string, got %s", name, jsonTypeName(first))
		}
	case "integer":
		if first != '-' && (first < '0' || first > '9') {
			return fmt.Errorf("field %q: expected integer, got %s", name, jsonTypeName(first))
		}
		if bytes.ContainsAny(raw, ".eE") {
			return fmt.Errorf("field %q: expected integer, got number", name)
		}
	case "boolean":
		if first != 't' && first != 'f' {
			return fmt.Errorf("field %q: expected boolean, got %s", name, jsonTypeName(first))
		}
	case "array":
		if first != '[' {
			return fmt.Errorf("field %q: expected array, got %s", name, jsonTypeName(first))
		}
		return validateArray(name, prop, raw)
	case "object":
		if first != '{' {
			return fmt.Errorf("field %q: expected object, got %s", name, jsonTypeName(first))
		}
		return validateObject(name, prop, raw)
	}
	return nil
}

func validateArray(name string, prop Property, raw jsontext.Value) error {
	var items []jsontext.Value
	json.Unmarshal(raw, &items)
	if prop.MinItems != nil && len(items) < *prop.MinItems {
		return fmt.Errorf("field %q: requires at least %d items, got %d", name, *prop.MinItems, len(items))
	}
	if prop.Items == nil {
		return nil
	}
	for i, raw := range items {
		if err := validateProperty(fmt.Sprintf("%s[%d]", name, i), *prop.Items, raw); err != nil {
			return err
		}
	}
	return nil
}

func validateObject(name string, prop Property, raw jsontext.Value) error {
	var fields map[string]jsontext.Value
	json.Unmarshal(raw, &fields)
	additional := prop.AdditionalProperties == nil || *prop.AdditionalProperties
	return validateProperties(name, prop.Properties, prop.Required, additional, fields)
}

func childPath(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "." + name
}

func jsonTypeName(first byte) string {
	switch {
	case first == '"':
		return "string"
	case first == 't' || first == 'f':
		return "bool"
	case first == '[':
		return "array"
	case first == '{':
		return "object"
	case first == 'n':
		return "null"
	default:
		return "number"
	}
}
