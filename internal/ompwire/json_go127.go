//go:build go1.27

package ompwire

import (
	"bytes"
	"encoding/json/jsontext"
)

// Children visits an object's or array's values without re-encoding them. The
// offset and value slice both refer to data. It returns false on malformed JSON.
func Children(data []byte, kind byte, visit func(string, int, []byte)) bool {
	if len(data) == 0 || data[0] != kind {
		return false
	}
	// jsontext reads a bytes.Buffer in place. Keep the legacy decoder's
	// acceptance rules; callers make their own decisions about duplicate keys.
	d := jsontext.NewDecoder(bytes.NewBuffer(data), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	if _, err := d.ReadToken(); err != nil {
		return false
	}
	for next := d.PeekKind(); next != 0 && next != '}' && next != ']'; next = d.PeekKind() {
		var key string
		if kind == '{' {
			token, err := d.ReadToken()
			if err != nil || token.Kind() != '"' {
				return false
			}
			key = token.String()
		}
		value, err := d.ReadValue()
		if err != nil {
			return false
		}
		end := int(d.InputOffset())
		start := end - len(value)
		visit(key, start, data[start:end])
	}
	_, err := d.ReadToken()
	return err == nil && len(bytes.TrimSpace(data[d.InputOffset():])) == 0
}
