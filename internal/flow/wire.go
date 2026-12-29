package flow

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type object = map[string]any

func merge(values ...object) object {
	result := object{}
	for _, value := range values {
		maps.Copy(result, value)
	}
	return result
}

type invalidFields struct{ label, expected string }

func (e invalidFields) Error() string { return "invalid fields: " + e.label }

func fields(v any, names, label string) (object, error) {
	obj, ok := v.(object)
	keys := strings.Fields(names)
	if !ok || len(obj) != len(keys) {
		return nil, invalidFields{label, names}
	}
	for _, key := range keys {
		if _, found := obj[key]; !found {
			return nil, invalidFields{label, names}
		}
	}
	return obj, nil
}

func str(v any) string { s, _ := v.(string); return s }
func hasText(v any) bool {
	return strings.TrimFunc(str(v), func(r rune) bool { return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f }) != ""
}

func stringList(v any) ([]string, bool) {
	entries, ok := v.([]any)
	if !ok {
		return nil, false
	}
	result := make([]string, len(entries))
	for i, v := range entries {
		if !hasText(v) {
			return nil, false
		}
		result[i] = str(v)
	}
	return result, true
}

func integer(v any) (int, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(string(n))
	return i, err == nil
}

func strictJSON(data []byte) (any, error) {
	if !utf8.Valid(data) || !validSurrogates(data) {
		return nil, errors.New("invalid UTF-8 JSON string")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	value, err := jsonValue(d, 0)
	if err != nil {
		return nil, err
	}
	if _, err = d.Token(); err != io.EOF {
		return nil, errors.New("trailing JSON data")
	}
	return value, nil
}

func validSurrogates(data []byte) bool {
	for i := 0; i < len(data); i++ {
		if data[i] != '\\' {
			continue
		}
		i++
		if i+4 >= len(data) || data[i] != 'u' {
			continue
		}
		r, e := strconv.ParseUint(string(data[i+1:i+5]), 16, 16)
		if e != nil {
			continue
		}
		i += 4
		if r >= 0xdc00 && r <= 0xdfff {
			return false
		}
		if r < 0xd800 || r > 0xdbff {
			continue
		}
		if i+6 >= len(data) || data[i+1] != '\\' || data[i+2] != 'u' {
			return false
		}
		low, e := strconv.ParseUint(string(data[i+3:i+7]), 16, 16)
		if e != nil || low < 0xdc00 || low > 0xdfff {
			return false
		}
		i += 6
	}
	return true
}

func jsonValue(d *json.Decoder, depth int) (any, error) {
	if depth >= 1000 {
		return nil, errors.New("JSON nesting limit exceeded")
	}
	token, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		obj := object{}
		for d.More() {
			name, err := d.Token()
			if err != nil {
				return nil, err
			}
			key := name.(string)
			if _, exists := obj[key]; exists {
				return nil, errors.New("duplicate JSON key")
			}
			value, err := jsonValue(d, depth+1)
			if err != nil {
				return nil, err
			}
			obj[key] = value
		}
		_, err = d.Token()
		return obj, err
	case json.Delim('['):
		result := []any{}
		for d.More() {
			value, err := jsonValue(d, depth+1)
			if err != nil {
				return nil, err
			}
			result = append(result, value)
		}
		_, err = d.Token()
		return result, err
	default:
		if n, ok := token.(json.Number); ok {
			if strings.ContainsAny(string(n), ".eE") {
				if _, err := strconv.ParseFloat(string(n), 64); err != nil {
					return nil, errors.New("non-finite JSON number")
				}
			} else if len(strings.TrimPrefix(string(n), "-")) > 4300 {
				return nil, errors.New("JSON integer exceeds digit limit")
			}
		}
		return token, nil
	}
}

func jsonBytes(value any) []byte { return appendJSON(nil, value) }
func jsonLine(value any) []byte  { return append(jsonBytes(value), '\n') }

func appendString(b []byte, v string) []byte {
	const hexDigits = "0123456789abcdef"
	b = append(b, '"')
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch c {
		case '"', '\\':
			b = append(b, '\\', c)
		case '\b':
			b = append(b, '\\', 'b')
		case '\f':
			b = append(b, '\\', 'f')
		case '\n':
			b = append(b, '\\', 'n')
		case '\r':
			b = append(b, '\\', 'r')
		case '\t':
			b = append(b, '\\', 't')
		default:
			if c < 32 {
				b = append(b, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&15])
			} else {
				b = append(b, c)
			}
		}
	}
	return append(b, '"')
}

func appendJSON(b []byte, value any) []byte {
	switch v := value.(type) {
	case object:
		b = append(b, '{')
		for i, key := range slices.Sorted(maps.Keys(v)) {
			if i > 0 {
				b = append(b, ',')
			}
			b = append(appendString(b, key), ':')
			b = appendJSON(b, v[key])
		}
		return append(b, '}')
	case []object:
		return appendArray(b, v)
	case []any:
		return appendArray(b, v)
	case []string:
		return appendArray(b, v)
	case [][]string:
		return appendArray(b, v)
	case string:
		return appendString(b, v)
	case int:
		return strconv.AppendInt(b, int64(v), 10)
	case json.Number:
		n := string(v)
		if !strings.ContainsAny(n, ".eE") {
			if n == "-0" {
				n = "0"
			}
			return append(b, n...)
		}
		f, _ := strconv.ParseFloat(n, 64)
		e := strconv.FormatFloat(f, 'e', -1, 64)
		exponent, _ := strconv.Atoi(e[strings.IndexByte(e, 'e')+1:])
		if exponent < -4 || exponent >= 16 {
			return append(b, e...)
		}
		n = strconv.FormatFloat(f, 'f', -1, 64)
		b = append(b, n...)
		if !strings.Contains(n, ".") {
			b = append(b, '.', '0')
		}
		return b
	case bool:
		return strconv.AppendBool(b, v)
	case nil:
		return append(b, "null"...)
	default:
		panic(fmt.Sprintf("unhandled JSON value %T", v))
	}
}

func appendArray[T any](b []byte, vs []T) []byte {
	b = append(b, '[')
	for i, v := range vs {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendJSON(b, v)
	}
	return append(b, ']')
}

func pythonRepr(s string) string {
	var out strings.Builder
	quote := rune('\'')
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		quote = '"'
	}
	out.WriteRune(quote)
	for _, r := range s {
		switch {
		case r == quote || r == '\\':
			out.WriteByte('\\')
			out.WriteRune(r)
		case r == '\n':
			out.WriteString(`\n`)
		case r == '\r':
			out.WriteString(`\r`)
		case r == '\t':
			out.WriteString(`\t`)
		case unicode.IsPrint(r):
			out.WriteRune(r)
		case r < 256:
			fmt.Fprintf(&out, `\x%02x`, r)
		case r < 65536:
			fmt.Fprintf(&out, `\u%04x`, r)
		default:
			fmt.Fprintf(&out, `\U%08x`, r)
		}
	}
	out.WriteRune(quote)
	return out.String()
}

func textWithReplacement(data []byte) string {
	if utf8.Valid(data) {
		return string(data)
	}
	var out strings.Builder
	for len(data) > 0 {
		r, n := utf8.DecodeRune(data)
		out.WriteRune(r)
		if r == utf8.RuneError && n == 1 {
			b := data[0]
			count := 1
			switch {
			case b >= 0xc2 && b <= 0xdf:
				count = 2
			case b >= 0xe0 && b <= 0xef:
				count = 3
			case b >= 0xf0 && b <= 0xf4:
				count = 4
			}
			for n < count && n < len(data) {
				next := data[n]
				if next < 0x80 || next > 0xbf {
					break
				}
				if n == 1 && (b == 0xe0 && next < 0xa0 || b == 0xed && next >= 0xa0 || b == 0xf0 && next < 0x90 || b == 0xf4 && next >= 0x90) {
					break
				}
				n++
			}
		}
		data = data[n:]
	}
	return out.String()
}
