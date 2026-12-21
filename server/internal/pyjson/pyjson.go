// Package pyjson provides JSON encoders matching Python's json module output
// (compact API responses and default spaced settings values).
package pyjson

import (
	"bytes"
	"encoding/json"
)

// Compact encodes v with no spaces and no HTML escaping (Python
// json.dumps(..., ensure_ascii=False, separators=(",", ":"))).
func Compact(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// Spaced encodes v like Python json.dumps(v, ensure_ascii=False): a space
// after ':' and ',' outside strings.
func Spaced(v any) ([]byte, error) {
	compact, err := Compact(v)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(compact)+16)
	inString := false
	escaped := false
	for i := 0; i < len(compact); i++ {
		c := compact[i]
		if inString {
			out = append(out, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			out = append(out, c)
			continue
		}
		if c == ':' || c == ',' {
			out = append(out, c, ' ')
			continue
		}
		out = append(out, c)
	}
	return out, nil
}
