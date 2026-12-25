package op

import (
	"bytes"
	"database/sql/driver"
	"encoding"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// Encode writes a result as JSON. Names are snake_case, a NULL column is left
// out, an empty list is [], a named number is its name, and a field tagged
// json:"-" is never shown.
func Encode(v any) []byte {
	var b bytes.Buffer
	encode(&b, reflect.ValueOf(v))
	return b.Bytes()
}

func encode(b *bytes.Buffer, v reflect.Value) {
	if !v.IsValid() {
		b.WriteString("null")
		return
	}
	switch x := v.Interface().(type) {
	case driver.Valuer: // sql.NullString and friends
		value, err := x.Value()
		if err != nil {
			panic(fmt.Sprintf("encode %s: %v", v.Type(), err))
		}
		plain(b, value)
		return
	case json.Marshaler, encoding.TextMarshaler:
		plain(b, x)
		return
	case fmt.Stringer: // a named number, such as a quality
		if v.CanInt() {
			plain(b, x.String())
			return
		}
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		encode(b, v.Elem())
	case reflect.Struct:
		b.WriteByte('{')
		encodeFields(b, v, true)
		b.WriteByte('}')
	case reflect.Slice, reflect.Array:
		b.WriteByte('[')
		for i := range v.Len() {
			if i > 0 {
				b.WriteByte(',')
			}
			encode(b, v.Index(i))
		}
		b.WriteByte(']')
	case reflect.Map:
		keys := v.MapKeys()
		slices.SortFunc(keys, func(a, b reflect.Value) int {
			return strings.Compare(fmt.Sprint(a.Interface()), fmt.Sprint(b.Interface()))
		})
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			plain(b, fmt.Sprint(k.Interface()))
			b.WriteByte(':')
			encode(b, v.MapIndex(k))
		}
		b.WriteByte('}')
	default:
		plain(b, v.Interface())
	}
}

// encodeFields writes the fields of a struct, an embedded one among them.
func encodeFields(b *bytes.Buffer, v reflect.Value, first bool) bool {
	for i := range v.NumField() {
		sf, fv := v.Type().Field(i), v.Field(i)
		name, options, _ := strings.Cut(sf.Tag.Get("json"), ",")
		if !sf.IsExported() || name == "-" {
			continue
		}
		if sf.Anonymous && name == "" && fv.Kind() == reflect.Struct {
			first = encodeFields(b, fv, first)
			continue
		}
		if strings.Contains(options, "omit") && (fv.IsZero() || fv.Kind() == reflect.Slice && fv.Len() == 0) {
			continue
		}
		if null, ok := fv.Interface().(driver.Valuer); ok {
			if value, _ := null.Value(); value == nil {
				continue
			}
		}
		if name == "" {
			name = snake(sf.Name)
		}
		if !first {
			b.WriteByte(',')
		}
		first = false
		plain(b, name)
		b.WriteByte(':')
		encode(b, fv)
	}
	return first
}

func plain(b *bytes.Buffer, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("encode %T: %v", v, err))
	}
	b.Write(raw)
}
