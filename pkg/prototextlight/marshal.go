// Package prototextlight encodes tagged Go configuration structs into
// a Protobuf text format-compatible representation without requiring an actual .proto schema.
package prototextlight

import (
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxMessageDepth = 100

var identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Marshal uses explicit prototext:"FieldName[,enum][,omitempty]" tags.
// Untagged exported fields are errors; "-" skips a field. Nil pointers are
// omitted, while non-nil pointers preserve explicit zero/false/empty values.
// Slices repeat their field, structs become nested messages.
func Marshal(config any) ([]byte, error) {
	value := indirect(reflect.ValueOf(config))
	if !value.IsValid() {
		return nil, nil
	}
	var output strings.Builder
	if err := message(&output, value, 0); err != nil {
		return nil, err
	}
	return []byte(output.String()), nil
}

func indirect(value reflect.Value) reflect.Value {
	for value.IsValid() && (value.Kind() == reflect.Pointer || value.Kind() == reflect.Interface) {
		if value.IsNil() {
			return reflect.Value{}
		}
		value = value.Elem()
	}
	return value
}

func message(output *strings.Builder, value reflect.Value, depth int) error {
	if depth > maxMessageDepth {
		return fmt.Errorf("prototextlight: maximum message depth exceeded")
	}
	if value.Kind() != reflect.Struct {
		return fmt.Errorf("prototextlight: expected struct, got %s", value.Type())
	}
	for i := 0; i < value.NumField(); i++ {
		field := value.Type().Field(i)
		if !field.IsExported() {
			continue
		}
		tag, ok := field.Tag.Lookup("prototext")
		if !ok {
			return fmt.Errorf("prototextlight: missing tag for %s.%s", value.Type(), field.Name)
		}
		if tag == "-" {
			continue
		}
		parts := strings.Split(tag, ",")
		name := parts[0]
		if !identifier.MatchString(name) {
			return fmt.Errorf("prototextlight: invalid field name %q", name)
		}
		var enum, omitEmpty bool
		for _, option := range parts[1:] {
			switch option {
			case "enum":
				enum = true
			case "omitempty":
				omitEmpty = true
			default:
				return fmt.Errorf("prototextlight: unknown option %q on %s", option, field.Name)
			}
		}
		item := value.Field(i)
		if omitEmpty && (item.IsZero() || ((item.Kind() == reflect.Slice || item.Kind() == reflect.Map) && item.Len() == 0)) {
			continue
		}
		if err := writeField(output, name, item, enum, depth); err != nil {
			return fmt.Errorf("%s.%s: %w", value.Type(), field.Name, err)
		}
	}
	return nil
}

func writeField(output *strings.Builder, name string, value reflect.Value, enum bool, depth int) error {
	value = indirect(value)
	if !value.IsValid() {
		return nil
	}
	if value.Kind() == reflect.Slice {
		for i := 0; i < value.Len(); i++ {
			if err := writeField(output, name, value.Index(i), enum, depth); err != nil {
				return fmt.Errorf("item %d: %w", i, err)
			}
		}
		return nil
	}
	indent := strings.Repeat("  ", depth)
	if enum {
		if value.Kind() != reflect.String || !identifier.MatchString(value.String()) {
			return fmt.Errorf("prototextlight: enum must be an identifier string")
		}
		fmt.Fprintf(output, "%s%s: %s\n", indent, name, value.String())
		return nil
	}
	if value.Kind() == reflect.Struct {
		fmt.Fprintf(output, "%s%s {\n", indent, name)
		if err := message(output, value, depth+1); err != nil {
			return err
		}
		fmt.Fprintf(output, "%s}\n", indent)
		return nil
	}
	var scalar string
	switch value.Kind() {
	case reflect.String:
		if !utf8.ValidString(value.String()) {
			return fmt.Errorf("prototextlight: invalid UTF-8 string")
		}
		scalar = strconv.Quote(value.String())
	case reflect.Bool:
		scalar = strconv.FormatBool(value.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		scalar = strconv.FormatInt(value.Int(), 10)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		scalar = strconv.FormatUint(value.Uint(), 10)
	default:
		return fmt.Errorf("prototextlight: unsupported type %s", value.Type())
	}
	fmt.Fprintf(output, "%s%s: %s\n", indent, name, scalar)
	return nil
}
