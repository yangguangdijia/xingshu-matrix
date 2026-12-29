package apidoc

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
)

// Schema is the inline OpenAPI 3.0 schema vocabulary used by Matrix contracts.
type Schema struct {
	Type                 string             `json:"type,omitempty"`
	Format               string             `json:"format,omitempty"`
	Nullable             bool               `json:"nullable,omitempty"`
	Properties           map[string]*Schema `json:"properties,omitempty"`
	Required             []string           `json:"required,omitempty"`
	Items                *Schema            `json:"items,omitempty"`
	AdditionalProperties *Schema            `json:"additionalProperties,omitempty"`
	AnyOf                []*Schema          `json:"anyOf,omitempty"`
	MinLength            *int64             `json:"minLength,omitempty"`
	MaxLength            *int64             `json:"maxLength,omitempty"`
	Minimum              *int64             `json:"minimum,omitempty"`
	Maximum              *int64             `json:"maximum,omitempty"`
}

var (
	timeType = reflect.TypeFor[time.Time]()
	jsonType = reflect.TypeFor[json.Marshaler]()
	rawType  = reflect.TypeFor[json.RawMessage]()
)

func schemaOf(v any, request bool) *Schema {
	return reflectSchema(reflect.TypeOf(v), request, map[reflect.Type]bool{})
}

func reflectSchema(t reflect.Type, request bool, stack map[reflect.Type]bool) *Schema {
	if t == nil || t == rawType || t.Kind() == reflect.Interface && t.NumMethod() == 0 {
		return &Schema{}
	}
	if t.Kind() == reflect.Pointer {
		s := reflectSchema(t.Elem(), request, stack)
		s.Nullable = s.Type != ""
		return s
	}
	if t == timeType {
		return &Schema{Type: "string", Format: "date-time"}
	}
	if stack[t] || t.Implements(jsonType) || reflect.PointerTo(t).Implements(jsonType) {
		panic(fmt.Sprintf("apidoc: explicit schema required for %v", t))
	}
	stack[t] = true
	defer delete(stack, t)

	switch t.Kind() {
	case reflect.Bool:
		return &Schema{Type: "boolean"}
	case reflect.String:
		return &Schema{Type: "string"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		format := "int32"
		if t.Kind() == reflect.Int || t.Kind() == reflect.Int64 {
			format = "int64"
		}
		return &Schema{Type: "integer", Format: format}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return &Schema{Type: "integer"}
	case reflect.Float32, reflect.Float64:
		return &Schema{Type: "number"}
	case reflect.Slice, reflect.Array:
		if t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8 {
			return &Schema{Type: "string", Format: "byte", Nullable: true}
		}
		return &Schema{Type: "array", Items: reflectSchema(t.Elem(), request, stack), Nullable: t.Kind() == reflect.Slice}
	case reflect.Map:
		if t.Key().Kind() != reflect.String {
			panic(fmt.Sprintf("apidoc: only string map keys are supported: %v", t))
		}
		return &Schema{Type: "object", AdditionalProperties: reflectSchema(t.Elem(), request, stack), Nullable: true}
	case reflect.Struct:
		s := &Schema{Type: "object", Properties: map[string]*Schema{}}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			name, options, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name == "-" || !f.IsExported() {
				continue
			}
			if f.Anonymous && name == "" {
				panic(fmt.Sprintf("apidoc: explicit schema required for embedded field %v.%s", t, f.Name))
			}
			if name == "" {
				name = f.Name
			}
			if _, exists := s.Properties[name]; exists {
				panic(fmt.Sprintf("apidoc: ambiguous JSON field %v.%s", t, name))
			}
			p := reflectSchema(f.Type, request, stack)
			required := true
			for _, option := range strings.Split(options, ",") {
				switch option {
				case "omitempty", "omitzero":
					required = false
				case "string":
					p = &Schema{Type: "string", Nullable: p.Nullable}
				}
			}
			if request {
				required = applyBinding(p, f.Tag.Get("binding"))
			}
			s.Properties[name] = p
			if required {
				s.Required = append(s.Required, name)
			}
		}
		return s
	default:
		panic(fmt.Sprintf("apidoc: unsupported JSON type %v", t))
	}
}

func applyBinding(s *Schema, binding string) bool {
	required := false
	for _, rule := range strings.Split(binding, ",") {
		if rule == "dive" || strings.Contains(rule, "|") {
			break
		}
		if rule == "required" {
			required, s.Nullable = true, false
			if s.Type == "string" && s.MinLength == nil {
				one := int64(1)
				s.MinLength = &one
			}
			continue
		}
		name, value, hasValue := strings.Cut(rule, "=")
		if !hasValue || (name != "min" && name != "max") {
			continue
		}
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			continue
		}
		switch s.Type {
		case "string":
			if name == "min" {
				s.MinLength = &n
			} else {
				s.MaxLength = &n
			}
		case "integer", "number":
			if name == "min" {
				s.Minimum = &n
			} else {
				s.Maximum = &n
			}
		}
	}
	return required
}

func jsonContent(s *Schema) map[string]MediaType {
	return map[string]MediaType{"application/json": {Schema: s}}
}

func envelopeSchema(data *Schema) *Schema {
	s := schemaOf(httpx.Envelope{}, false)
	s.Properties["data"] = data
	return s
}
