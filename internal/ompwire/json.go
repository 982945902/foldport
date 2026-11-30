//go:build !go1.27

package ompwire

import (
	"bytes"
	"encoding/json"
)

type valueSize int

func (n *valueSize) UnmarshalJSON(b []byte) error { *n = valueSize(len(b)); return nil }

// Children visits an object's or array's values without re-encoding them. The
// offset and value slice both refer to data. It returns false on malformed JSON.
func Children(data []byte, kind byte, visit func(string, int, []byte)) bool {
	if len(data) == 0 || data[0] != kind {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(data))
	if _, err := d.Token(); err != nil {
		return false
	}
	var size valueSize
	for d.More() {
		var key string
		if kind == '{' {
			t, err := d.Token()
			if err != nil {
				return false
			}
			key = t.(string)
		}
		if err := d.Decode(&size); err != nil {
			return false
		}
		end := int(d.InputOffset())
		start := end - int(size)
		visit(key, start, data[start:end])
	}
	_, err := d.Token()
	return err == nil && len(bytes.TrimSpace(data[d.InputOffset():])) == 0
}
