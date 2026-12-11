package v1alpha1

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
)

// Tag is a parsed `egress:"..."` field tag.
type Tag struct {
	Enum       []string
	Default    json.RawMessage
	Min, Max   *int64
	MinLength  *int64
	MaxLength  *int64
	MinItems   *int64
	MaxItems   *int64
	Pattern    string
	Required   bool
	ListMapKey string
	Preserve   bool
	Duration   bool
}

// ParseTag parses a field tag (an error is a mistake in the API sources).
func ParseTag(s string) (Tag, error) {
	var t Tag
	if s == "" {
		return t, nil
	}
	for _, part := range splitTag(s) {
		k, v, _ := strings.Cut(part, "=")
		num := func() (*int64, error) {
			var n int64
			if _, err := fmt.Sscan(v, &n); err != nil {
				return nil, fmt.Errorf("%s=%q: %w", k, v, err)
			}
			return &n, nil
		}
		var err error
		switch k {
		case "enum":
			t.Enum = strings.Split(v, "|")
		case "default":
			if !json.Valid([]byte(v)) {
				return t, fmt.Errorf("default=%s: not JSON", v)
			}
			t.Default = json.RawMessage(v)
		case "min":
			t.Min, err = num()
		case "max":
			t.Max, err = num()
		case "minLength":
			t.MinLength, err = num()
		case "maxLength":
			t.MaxLength, err = num()
		case "minItems":
			t.MinItems, err = num()
		case "maxItems":
			t.MaxItems, err = num()
		case "pattern":
			t.Pattern = v
		case "required":
			t.Required = true
		case "listMapKey":
			t.ListMapKey = v
		case "preserve":
			t.Preserve = true
		case "duration":
			t.Duration = true
		default:
			return t, fmt.Errorf("unknown tag key %q", k)
		}
		if err != nil {
			return t, err
		}
	}
	return t, nil
}

// splitTag splits a tag at ";" (a default value is JSON without ";").
func splitTag(s string) []string {
	var out []string
	for p := range strings.SplitSeq(s, ";") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// JSONName returns the JSON name of a field and whether it is omitempty; "-"
// means the field is not serialized.
func JSONName(f reflect.StructField) (string, bool) {
	tag := f.Tag.Get("json")
	name, opts, _ := strings.Cut(tag, ",")
	if name == "" {
		name = f.Name
	}
	return name, strings.Contains(opts, "omitempty")
}

// Default fills unset spec fields with the defaults from the tags, the same
// way the API server does from the CRD schema (a set field is left alone;
// "unset" is nil for a pointer and the zero value otherwise).
func Default(s *EgressSpec) {
	defaultValue(reflect.ValueOf(s).Elem())
}

func defaultValue(v reflect.Value) {
	switch v.Kind() {
	case reflect.Struct:
		t := v.Type()
		for i := range t.NumField() {
			f := t.Field(i)
			if !f.IsExported() {
				continue
			}
			fv := v.Field(i)
			tag, err := ParseTag(f.Tag.Get("egress"))
			if err != nil {
				panic(fmt.Sprintf("v1alpha1: %s.%s: %v", t.Name(), f.Name, err))
			}
			if tag.Default != nil && fv.IsZero() {
				target := fv
				if fv.Kind() == reflect.Pointer {
					fv.Set(reflect.New(fv.Type().Elem()))
					target = fv.Elem()
				}
				if err := json.Unmarshal(tag.Default, target.Addr().Interface()); err != nil {
					panic(fmt.Sprintf("v1alpha1: %s.%s: default: %v", t.Name(), f.Name, err))
				}
			}
			defaultValue(fv)
		}
	case reflect.Pointer:
		if !v.IsNil() {
			defaultValue(v.Elem())
		}
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Struct {
			for i := range v.Len() {
				defaultValue(v.Index(i))
			}
		}
	}
}
