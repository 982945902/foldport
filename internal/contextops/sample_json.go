package contextops

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Bound the standard decoder's buffer for a single very large JSON value.
const maxSampleJSON = 16 << 20

type jsonCollection struct {
	path    string
	body    string
	count   int
	objects int
}

func sampleJSON(text string, budget int) string {
	text = strings.TrimSpace(text)
	if len(text) == 0 || len(text) > maxSampleJSON || (text[0] != '[' && text[0] != '{') {
		return ""
	}
	d := json.NewDecoder(strings.NewReader(text))
	d.UseNumber()
	var chosen jsonCollection
	var raw json.RawMessage
	// Walk object envelopes, considering each array as one collection. Prefer
	// arrays of records to metadata arrays, then the larger collection.
	var walk func(string, int) error
	walk = func(path string, depth int) error {
		if depth > 6 {
			return d.Decode(&raw)
		}
		token, err := d.Token()
		if err != nil {
			return err
		}
		switch token {
		case json.Delim('{'):
			for d.More() {
				key, err := d.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				if !ok {
					return fmt.Errorf("expected JSON object key")
				}
				if err := walk(path+"["+strconv.Quote(prefix(name, 48))+"]", depth+1); err != nil {
					return err
				}
			}
		case json.Delim('['):
			start := d.InputOffset() - 1
			c := jsonCollection{path: path}
			for d.More() {
				if err := d.Decode(&raw); err != nil {
					return err
				}
				c.count++
				if raw[0] == '{' {
					c.objects++
				}
			}
			if _, err := d.Token(); err != nil {
				return err
			}
			if c.objects > chosen.objects || (c.objects == chosen.objects && c.count > chosen.count) {
				c.body = text[start:d.InputOffset()]
				chosen = c
			}
			return nil
		default:
			return nil
		}
		_, err = d.Token()
		return err
	}
	if err := walk("$", 0); err != nil || chosen.count == 0 || strings.TrimSpace(text[d.InputOffset():]) != "" {
		return ""
	}
	var patterns rowPatterns
	d = json.NewDecoder(strings.NewReader(chosen.body))
	d.Token() // validated opening bracket
	for i := 1; d.More(); i++ {
		row, hash, rank, focus := readJSONRow(d, chosen.body, &raw)
		patterns.add(hash, sampleRow{row, i, rank, focus})
	}
	path := focusedExcerpt(chosen.path, len(chosen.path), min(96, budget/4))
	return patterns.render(fmt.Sprintf("%s%s (%d records)\n", jsonSample, path, chosen.count), budget)
}

// Ignore volatile identity fields. Include category and message shapes so a
// minority state can survive among thousands of otherwise identical records.
func readJSONRow(d *json.Decoder, body string, raw *json.RawMessage) (row string, hash uint64, rank, focus int) {
	remaining := strings.TrimLeft(body[d.InputOffset():], ", \r\n\t")
	start := len(body) - len(remaining)
	if remaining[0] != '{' {
		d.Decode(raw) // the collection scan already validated each value
		row = body[start:d.InputOffset()]
		rank, focus = diagnostic(row)
		return row, patternHash(row), rank, focus
	}
	d.Token()
	var categories, diagnosis uint64
	for d.More() {
		key, _ := d.Token()
		name := strings.ToLower(key.(string))
		atKey := d.InputOffset()
		d.Decode(raw)
		value := strings.TrimLeft(body[atKey:d.InputOffset()], ": \t\r\n")
		field := patternHash(name)
		level, at := 0, 0
		category := false
		switch name {
		case "id", "uuid", "timestamp", "time", "created_at", "updated_at", "request_id", "trace_id":
		case "error", "errors", "exception", "failure", "fatal":
			if value != "false" && value != "null" && value != "0" && value != `""` && value != "[]" && value != "{}" {
				field ^= patternHash(value)
				level = 2
			}
		case "ok", "success", "healthy":
			category = true
			if value == "false" {
				field++
				level = 2
			}
		case "status", "status_code", "code", "http_status":
			category = true
			field ^= patternHash(value)
			if n, err := strconv.Atoi(strings.Trim(value, `"`)); err == nil && n >= 400 && n <= 599 {
				field += uint64(n)
				level = 2
			} else {
				level, at = diagnostic(value)
			}
		case "state", "kind", "type", "level", "severity", "action", "event", "category":
			category = true
			field ^= patternHash(value)
			level, at = diagnostic(value)
		default:
			if value[0] == '"' || value == "true" || value == "false" {
				field ^= patternHash(value)
			}
			level, at = diagnostic(value)
		}
		// Addition makes the pattern independent of object key order.
		const mix = 0x9e3779b185ebca87
		hash += field * mix
		if category {
			categories += field * mix
		}
		if level > 0 {
			diagnosis += field * mix
		}
		if level > rank || (rank == 0 && category && focus == 0) {
			rank, focus = level, int(d.InputOffset())-len(value)-start+at
		}
	}
	d.Token()
	if categories != 0 {
		hash = categories + diagnosis
	}
	return body[start:d.InputOffset()], hash ^ hash>>32, rank, focus
}
