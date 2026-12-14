package contract

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// Draft202012 is the JSON Schema dialect emitted by GenerateJSONSchema.
const Draft202012 = "https://json-schema.org/draft/2020-12/schema"

// SchemaMetadata supplies document-level metadata for a generated JSON Schema.
type SchemaMetadata struct {
	ID          string
	Title       string
	Description string
}

// JSONSchema represents a Draft 2020-12 JSON Schema node.
type JSONSchema struct {
	Schema               string                 `json:"$schema,omitempty"`
	ID                   string                 `json:"$id,omitempty"`
	Title                string                 `json:"title,omitempty"`
	Description          string                 `json:"description,omitempty"`
	Type                 any                    `json:"type,omitempty"`
	Required             []string               `json:"required,omitempty"`
	AdditionalProperties *bool                  `json:"additionalProperties,omitempty"`
	Properties           map[string]*JSONSchema `json:"properties,omitempty"`
	Items                *JSONSchema            `json:"items,omitempty"`
	Enum                 []string               `json:"enum,omitempty"`
}

// GenerateJSONSchema builds a Draft 2020-12 JSON Schema document from a Go
// struct type t. Anonymous embedded structs are flattened following
// encoding/json field promotion rules. Non-omitempty fields are marked
// required.
func GenerateJSONSchema(t reflect.Type, meta SchemaMetadata) (*JSONSchema, error) {
	if t == nil {
		return nil, fmt.Errorf("contract: nil type")
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("contract: root JSON schema type must be a struct, got %s", t.String())
	}
	node, err := schemaForType(t, false)
	if err != nil {
		return nil, err
	}
	node.Schema = Draft202012
	node.ID = meta.ID
	node.Title = meta.Title
	node.Description = meta.Description
	return node, nil
}

// MarshalJSONSchema encodes a generated schema with canonical indentation and
// no HTML escaping, ending with a trailing newline.
func MarshalJSONSchema(s *JSONSchema) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(s); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func schemaForType(t reflect.Type, nullable bool) (*JSONSchema, error) {
	if t.Kind() == reflect.Pointer {
		return schemaForType(t.Elem(), nullable)
	}
	typeVal := func(base string) any {
		if nullable {
			return []string{base, "null"}
		}
		return base
	}
	switch {
	case t == reflect.TypeFor[json.RawMessage]():
		return &JSONSchema{}, nil
	case t.Kind() == reflect.Interface && t.NumMethod() == 0:
		return &JSONSchema{}, nil
	case t.Kind() == reflect.String:
		return &JSONSchema{Type: typeVal("string")}, nil
	case t.Kind() == reflect.Bool:
		return &JSONSchema{Type: typeVal("boolean")}, nil
	case t.Kind() >= reflect.Float32 && t.Kind() <= reflect.Float64:
		return &JSONSchema{Type: typeVal("number")}, nil
	case t.Kind() >= reflect.Int && t.Kind() <= reflect.Uint64:
		return &JSONSchema{Type: typeVal("integer")}, nil
	case t.Kind() == reflect.Slice:
		elem, err := schemaForType(t.Elem(), false)
		if err != nil {
			return nil, err
		}
		return &JSONSchema{Type: typeVal("array"), Items: elem}, nil
	case t.Kind() == reflect.Map:
		elem, err := schemaForType(t.Elem(), false)
		if err != nil {
			return nil, err
		}
		return &JSONSchema{
			Type:       typeVal("object"),
			Properties: nil,
			Items:      nil,
			// additionalProperties schema omitted for generic maps; kept as object
			Description: fmt.Sprintf("map[%s]%s", t.Key().String(), elem.Type),
		}, nil
	case t.Kind() == reflect.Struct:
		props := map[string]*JSONSchema{}
		var required []string
		if err := collectStructProperties(t, props, &required, false); err != nil {
			return nil, err
		}
		slices.Sort(required)
		noExtra := false
		return &JSONSchema{
			Type:                 typeVal("object"),
			Required:             required,
			AdditionalProperties: &noExtra,
			Properties:           props,
		}, nil
	default:
		return nil, fmt.Errorf("contract: unsupported JSON schema type %s", t.String())
	}
}

func collectStructProperties(t reflect.Type, props map[string]*JSONSchema, required *[]string, fromPointerEmbed bool) error {
	var embedded []reflect.StructField
	for i := range t.NumField() {
		f := t.Field(i)
		tag, hasTag := f.Tag.Lookup("json")
		if tag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		if f.Anonymous && name == "" {
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				embedded = append(embedded, f)
				continue
			}
		}
		if !f.IsExported() || !hasTag {
			continue
		}
		if name == "" {
			name = f.Name
		}
		if _, exists := props[name]; exists {
			continue
		}
		omitEmpty := opts != "" && slices.Contains(strings.Split(opts, ","), "omitempty")
		nullable := f.Type.Kind() == reflect.Pointer && !omitEmpty
		child, err := schemaForType(f.Type, nullable)
		if err != nil {
			return fmt.Errorf("%s.%s: %w", t.Name(), f.Name, err)
		}
		props[name] = child
		if !omitEmpty && !fromPointerEmbed {
			*required = append(*required, name)
		}
	}
	for _, f := range embedded {
		ft := f.Type
		isPtr := fromPointerEmbed
		if ft.Kind() == reflect.Pointer {
			isPtr = true
			ft = ft.Elem()
		}
		if err := collectStructProperties(ft, props, required, isPtr); err != nil {
			return err
		}
	}
	return nil
}
