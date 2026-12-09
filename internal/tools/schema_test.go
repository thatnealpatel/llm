package tools

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"reflect"
	"slices"
	"testing"
)

func TestParametersMarshalEmptyProperties(t *testing.T) {
	got, err := json.Marshal(Parameters{})
	if err != nil {
		t.Fatalf("marshal parameters: %v", err)
	}
	var schema map[string]any
	if err := json.Unmarshal(got, &schema); err != nil {
		t.Fatalf("unmarshal parameters: %v", err)
	}
	want := map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}
	if !reflect.DeepEqual(schema, want) {
		t.Errorf("got %v, want %v", schema, want)
	}
}

func TestUnmarshalNestedConstraints(t *testing.T) {
	schema := Parameters{
		Properties: map[string]Property{
			"values": {
				Type:     "array",
				MinItems: new(1),
				Items: &Property{
					Type: "object",
					Properties: map[string]Property{
						"name": {Type: "string"},
					},
					Required:             []string{"name"},
					AdditionalProperties: new(false),
				},
			},
		},
		Required: []string{"values"},
	}
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "Valid", input: `{"values":[{"name":"one"},{"name":"two"}]}`},
		{
			name:    "NullArray",
			input:   `{"values":null}`,
			wantErr: true,
		},
		{
			name:    "TooFewItems",
			input:   `{"values":[]}`,
			wantErr: true,
		},
		{
			name:    "NullItem",
			input:   `{"values":[null]}`,
			wantErr: true,
		},
		{
			name:    "WrongItemType",
			input:   `{"values":["one"]}`,
			wantErr: true,
		},
		{
			name:    "MissingNestedField",
			input:   `{"values":[{}]}`,
			wantErr: true,
		},
		{
			name:    "UnknownNestedField",
			input:   `{"values":[{"name":"one","extra":true}]}`,
			wantErr: true,
		},
		{
			name:    "WrongNestedType",
			input:   `{"values":[{"name":1}]}`,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Unmarshal[map[string]any](schema, jsontext.Value(tt.input))
			if got := err != nil; got != tt.wantErr {
				t.Errorf("error = %v, want error %t", err, tt.wantErr)
			}
		})
	}
}

func TestReadSchemaNullableSelectorsRequired(t *testing.T) {
	raw, err := json.Marshal(readSchema)
	if err != nil {
		t.Fatalf("marshal read schema: %v", err)
	}
	var schema struct {
		Properties map[string]struct {
			Type jsontext.Value `json:"type"`
		} `json:"properties"`
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("unmarshal read schema: %v", err)
	}
	if got, want := schema.Required, []string{"path"}; !slices.Equal(got, want) {
		t.Errorf("required = %v, want %v", got, want)
	}
	for name, want := range map[string]string{
		"path": `"string"`,
		"line": `["integer","null"]`,
		"d":    `["integer","null"]`,
	} {
		if got := string(schema.Properties[name].Type); got != want {
			t.Errorf("%s type = %s, want %s", name, got, want)
		}
	}
}

func TestPropertyMarshalConstraints(t *testing.T) {
	for _, test := range []struct {
		name     string
		property Property
		want     string
	}{
		{
			name:     "OptionalCollectionsNil",
			property: Property{Type: "object"},
			want:     `{"type":"object"}`,
		},
		{
			name: "OptionalCollectionsEmpty",
			property: Property{
				Type:       "object",
				Enum:       []string{},
				Properties: map[string]Property{},
				Required:   []string{},
			},
			want: `{"type":"object"}`,
		},
		{
			name: "ExplicitZeroConstraints",
			property: Property{
				Type:     "array",
				Items:    &Property{Type: "object", AdditionalProperties: new(false)},
				MinItems: new(0),
			},
			want: `{"type":"array","items":{"type":"object","additionalProperties":false},"minItems":0}`,
		},
		{
			name: "RequiredCollection",
			property: Property{
				Type:       "object",
				Properties: map[string]Property{"values": {Type: "array", Items: &Property{Type: "string"}}},
				Required:   []string{"values"},
			},
			want: `{"type":"object","properties":{"values":{"type":"array","items":{"type":"string"}}},"required":["values"]}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw, err := json.Marshal(test.property)
			if err != nil {
				t.Fatalf("marshal property: %v", err)
			}
			var got, want any
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("unmarshal property: %v", err)
			}
			if err := json.Unmarshal([]byte(test.want), &want); err != nil {
				t.Fatalf("unmarshal expectation: %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got %v, want %v", got, want)
			}
		})
	}
}

func TestUnmarshalRejectsAmbiguousArguments(t *testing.T) {
	schema := Parameters{Properties: map[string]Property{"count": {Type: "integer"}}, Required: []string{"count"}}
	for _, test := range []struct {
		name, input string
		want        error
	}{
		{"DuplicateName", `{"count":1,"count":2}`, errInvalidInput},
		{"WrongCase", `{"Count":1}`, errUnknownInputField},
		{"TrailingValue", `{"count":1} {}`, errInvalidInput},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := Unmarshal[struct {
				Count int `json:"count"`
			}](schema, jsontext.Value(test.input))
			if !errors.Is(err, test.want) {
				t.Errorf("got %v, want %v", err, test.want)
			}
		})
	}
}
