package appmanifest

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
)

const (
	// maxUnknownFields bounds the fields named in one error.
	maxUnknownFields = 10
	// maxFieldNameBytes bounds one field path in an error.
	maxFieldNameBytes = 200
)

var errTooManyUnknownFields = errors.New("too many unknown fields")

// checkUnknownFields refuses fields that rawManifest does not declare. Like the
// TOML decoder, it matches field names by their lower-case form.
func checkUnknownFields(doc map[string]any) error {
	var unknown []string
	err := walkFields(doc, reflect.TypeFor[rawManifest](), make([]string, 0, 8), func(path []string) error {
		if len(unknown) == maxUnknownFields {
			return errTooManyUnknownFields
		}
		unknown = append(unknown, joinFieldPath(path))
		return nil
	})
	if len(unknown) == 0 {
		return nil
	}
	list := strings.Join(unknown, ", ")
	if err != nil {
		list += ", and more"
	}
	return fmt.Errorf("unknown TOML fields or tables: %s", list)
}

// boundFieldName cuts a name taken from the manifest before an error quotes it.
func boundFieldName(name string) string {
	if len(name) > maxFieldNameBytes {
		return strings.ToValidUTF8(name[:maxFieldNameBytes], "") + "..."
	}
	return name
}

// joinFieldPath returns the dotted path, bounded like boundFieldName. It copies
// no more of the segments than the bound needs.
func joinFieldPath(path []string) string {
	var b strings.Builder
	for i, segment := range path {
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(segment[:min(len(segment), maxFieldNameBytes+1)])
		if b.Len() > maxFieldNameBytes {
			break
		}
	}
	return boundFieldName(b.String())
}

// walkFields reports each key of value that schema does not declare. It stops at
// free-form and scalar types: what is below them is left to the decoder, which
// already accepted it, and to the conversion checks.
// path holds the keys leading to value. It is joined only for a reported field:
// joining it at each level costs memory for every entry below a long name.
func walkFields(value any, schema reflect.Type, path []string, report func(path []string) error) error {
	for schema.Kind() == reflect.Pointer {
		schema = schema.Elem()
	}
	switch value := value.(type) {
	case []any:
		if schema.Kind() != reflect.Slice {
			return nil
		}
		for _, item := range value {
			if err := walkFields(item, schema.Elem(), path, report); err != nil {
				return err
			}
		}
	case map[string]any:
		// The decoder also accepts one table where a list of tables is declared.
		for schema.Kind() == reflect.Slice || schema.Kind() == reflect.Pointer {
			schema = schema.Elem()
		}
		if schema.Kind() != reflect.Struct && schema.Kind() != reflect.Map {
			return nil
		}
		for _, key := range slices.Sorted(maps.Keys(value)) {
			next, ok := fieldType(schema, key)
			if !ok {
				if err := report(append(path, key)); err != nil {
					return err
				}
				continue
			}
			if err := walkFields(value[key], next, append(path, key), report); err != nil {
				return err
			}
		}
	}
	return nil
}

// fieldType returns the type a key of schema, a struct or a map, decodes to. ok
// is false only for a struct without that field.
func fieldType(schema reflect.Type, key string) (reflect.Type, bool) {
	if schema.Kind() == reflect.Map {
		return schema.Elem(), true
	}
	// Not strings.EqualFold: its Unicode folding accepts names that the decoder
	// ignores.
	lower := strings.ToLower(key)
	for i := range schema.NumField() {
		field := schema.Field(i)
		if strings.ToLower(field.Tag.Get("toml")) == lower {
			return field.Type, true
		}
	}
	return nil, false
}
