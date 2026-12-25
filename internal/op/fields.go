package op

import (
	"bytes"
	"encoding"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// field is one argument, read from a struct field and its tags:
//
//	arg:"movie"       positional, shown under this name; in struct order
//	optional:"true"   a positional that may be left out
//	rest:"true"       a string positional that takes all remaining words
//	flag:"tmdb"       flag name, when not the field name in kebab-case
//	short:"s"         one-letter flag
//	required:"true"   a flag that must be given
//	doc:"..."         help
//	default:"-1"      also the value that means "not given"
//	min:"0" max:"9"   limits on a given number
//	enum:"a,b"        allowed values
//	cli:"-"           no flag; remote callers only
//	remote:"-"        not offered to remote callers
type field struct {
	index                                     int
	name                                      string // snake_case, the JSON name
	flag                                      string
	short                                     string
	doc                                       string
	def                                       string
	arg                                       string
	enum                                      []string
	min, max                                  *float64
	optional, rest, required, noCLI, noRemote bool

	typ reflect.Type
}

var textType = reflect.TypeFor[encoding.TextUnmarshaler]()

// parsesText reports whether the field reads its own text, as an ID or title.
func (f field) parsesText() bool { return reflect.PointerTo(f.typ).Implements(textType) }

func fieldsOf[In any](op string) []field {
	t := reflect.TypeFor[In]()
	var fields []field
	for i := range t.NumField() {
		sf := t.Field(i)
		if !sf.IsExported() {
			continue
		}
		tag := sf.Tag
		f := field{
			index: i, typ: sf.Type, name: snake(sf.Name),
			arg: tag.Get("arg"), flag: tag.Get("flag"), short: tag.Get("short"),
			doc: tag.Get("doc"), def: tag.Get("default"),
			optional: tag.Get("optional") != "", rest: tag.Get("rest") != "", required: tag.Get("required") != "",
			noCLI: tag.Get("cli") == "-", noRemote: tag.Get("remote") == "-",
			min: number(tag.Get("min")), max: number(tag.Get("max")),
		}
		if e := tag.Get("enum"); e != "" {
			f.enum = strings.Split(e, ",")
		}
		if f.flag == "" {
			f.flag = strings.ReplaceAll(f.name, "_", "-")
		}
		if f.doc == "" {
			panic(fmt.Sprintf("op %q: field %s has no doc", op, sf.Name))
		}
		if !f.parsesText() {
			switch f.typ.Kind() {
			case reflect.String, reflect.Int, reflect.Int64, reflect.Bool, reflect.Float64:
			case reflect.Slice:
				if f.typ.Elem().Kind() != reflect.String {
					panic(fmt.Sprintf("op %q: field %s: unsupported type %s", op, sf.Name, f.typ))
				}
			default:
				panic(fmt.Sprintf("op %q: field %s: unsupported type %s", op, sf.Name, f.typ))
			}
		} else if f.arg == "" && !f.noCLI {
			panic(fmt.Sprintf("op %q: field %s must be positional", op, sf.Name))
		}
		fields = append(fields, f)
	}
	return fields
}

func number(s string) *float64 {
	if s == "" {
		return nil
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil {
		panic(err)
	}
	return &n
}

func (f field) value(in any) reflect.Value { return reflect.ValueOf(in).Elem().Field(f.index) }

// setText sets the field from a word on the command line.
func (f field) setText(in any, text string) error {
	v := f.value(in)
	if f.parsesText() {
		return v.Addr().Interface().(encoding.TextUnmarshaler).UnmarshalText([]byte(text))
	}
	switch f.typ.Kind() {
	case reflect.String:
		v.SetString(text)
	case reflect.Slice:
		v.Set(reflect.ValueOf(strings.Split(text, ",")).Convert(f.typ))
	case reflect.Bool:
		b, err := strconv.ParseBool(text)
		if err != nil {
			return fmt.Errorf("%q is not true or false", text)
		}
		v.SetBool(b)
	case reflect.Int, reflect.Int64:
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return fmt.Errorf("%q is not a number", text)
		}
		v.SetInt(n)
	case reflect.Float64:
		n, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return fmt.Errorf("%q is not a number", text)
		}
		v.SetFloat(n)
	}
	return nil
}

// setJSON sets the field from a JSON value. A field that parses text takes a
// string or a number, so an ID can be either.
func (f field) setJSON(in any, raw json.RawMessage) error {
	if f.parsesText() {
		text := string(raw)
		if raw[0] == '"' {
			if err := json.Unmarshal(raw, &text); err != nil {
				return err
			}
		} else if !json.Valid(raw) || strings.ContainsAny(text[:1], "{[tfn") {
			return fmt.Errorf("must be text or a number")
		}
		return f.setText(in, text)
	}
	if string(raw) == "null" {
		return fmt.Errorf("must not be null")
	}
	if err := json.Unmarshal(raw, f.value(in).Addr().Interface()); err != nil {
		return fmt.Errorf("must be a %s", f.schemaType())
	}
	return nil
}

// check applies the limits to a value the caller gave.
func (f field) check(in any) error {
	v := f.value(in)
	var n float64
	switch f.typ.Kind() {
	case reflect.Int, reflect.Int64:
		n = float64(v.Int())
	case reflect.Float64:
		n = v.Float()
	case reflect.String:
		if f.enum != nil && !slices.Contains(f.enum, v.String()) {
			return fmt.Errorf("%q is not one of %s", v.String(), strings.Join(f.enum, ", "))
		}
		return nil
	default:
		return nil
	}
	if f.def != "" && fmt.Sprint(v.Interface()) == f.def {
		return nil
	}
	if f.min != nil && n < *f.min {
		return fmt.Errorf("must be at least %v", *f.min)
	}
	if f.max != nil && n > *f.max {
		return fmt.Errorf("must be at most %v", *f.max)
	}
	return nil
}

// must reports whether a remote caller has to give the field.
func (f field) must() bool { return f.required || f.arg != "" && !f.optional }

// decode fills in from a JSON object. Unknown names are refused: a misspelled
// season must not turn into a whole series.
func decode(fields []field, in any, raw []byte) error {
	given := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &given); err != nil {
			return fmt.Errorf("arguments must be a JSON object")
		}
	}
	for _, f := range fields {
		value, ok := given[f.name]
		if f.noRemote {
			continue
		}
		delete(given, f.name)
		if !ok {
			if f.must() {
				return fmt.Errorf("%s is required", f.name)
			}
			continue
		}
		if err := f.setJSON(in, value); err != nil {
			return fmt.Errorf("%s: %w", f.name, err)
		}
		if err := f.check(in); err != nil {
			return fmt.Errorf("%s: %w", f.name, err)
		}
		if f.must() && f.value(in).IsZero() && f.typ.Kind() != reflect.Int {
			return fmt.Errorf("%s is required", f.name)
		}
	}
	for name := range given {
		return fmt.Errorf("unknown argument %q", name)
	}
	return nil
}

func (f field) schemaType() string {
	switch f.typ.Kind() {
	case reflect.Int, reflect.Int64:
		return "integer"
	case reflect.Float64:
		return "number"
	case reflect.Bool:
		return "boolean"
	case reflect.Slice:
		return "array"
	}
	return "string"
}

// Schema is the JSON schema of the input a remote caller may send.
func (o *Op) Schema() map[string]any {
	props, required := map[string]any{}, []string{}
	for _, f := range o.fields {
		if f.noRemote {
			continue
		}
		p := map[string]any{"type": f.schemaType(), "description": f.doc}
		if f.parsesText() {
			p["type"] = []string{"string", "integer"}
		}
		if f.typ.Kind() == reflect.Slice {
			p["items"] = map[string]any{"type": "string"}
		}
		if f.enum != nil {
			p["enum"] = f.enum
		}
		if f.min != nil {
			p["minimum"] = *f.min
		}
		if f.max != nil {
			p["maximum"] = *f.max
		}
		props[f.name] = p
		if f.must() {
			required = append(required, f.name)
		}
	}
	return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
}

// snake turns a Go name into its JSON name: TmdbID is tmdb_id, NZBName nzb_name.
func snake(name string) string {
	var b strings.Builder
	r := []rune(name)
	for i, c := range r {
		if unicode.IsUpper(c) && i > 0 &&
			(!unicode.IsUpper(r[i-1]) || i+1 < len(r) && unicode.IsLower(r[i+1])) {
			b.WriteByte('_')
		}
		b.WriteRune(unicode.ToLower(c))
	}
	return b.String()
}
