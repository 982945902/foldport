package history

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"
)

type item struct {
	start, end int // offsets in the original request body
	kind       string
	user       bool // includes multimedia users, which still begin turns
	callID     string
	excerpt    string
}

// Record a value's shape and length without copying the entire input array.
type valueSpan struct {
	first byte
	size  int
}

func (v *valueSpan) UnmarshalJSON(b []byte) error {
	v.first, v.size = b[0], len(b)
	return nil
}

// Read offsets from the decoder so edits can splice the original wire bytes.
// Locating the array by substring could pick an identical array in metadata.
func inputRange(body []byte) (int, int, error) {
	d := json.NewDecoder(bytes.NewReader(body))
	token, err := d.Token()
	if err != nil {
		return 0, 0, err
	}
	if token != json.Delim('{') {
		return 0, 0, errors.New("history projection requires a Responses object")
	}
	var raw valueSpan
	var start, end int
	var incremental, seen bool
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return 0, 0, err
		}
		if err := d.Decode(&raw); err != nil {
			return 0, 0, err
		}
		switch key {
		case "previous_response_id", "conversation":
			incremental = incremental || raw.first != 'n'
		case "input":
			incremental = incremental || seen
			seen = true
			if raw.first == '[' {
				end = int(d.InputOffset())
				start = end - raw.size
			}
		}
	}
	if _, err := d.Token(); err != nil {
		return 0, 0, err
	}
	if len(bytes.TrimSpace(body[d.InputOffset():])) != 0 {
		return 0, 0, errors.New("trailing data after Responses object")
	}
	if incremental {
		return 0, 0, nil
	}
	return start, end, nil
}

func readItems(ctx context.Context, body []byte, start, end, budget int) ([]item, error) {
	d := json.NewDecoder(bytes.NewReader(body[start:end]))
	if _, err := d.Token(); err != nil {
		return nil, err
	}
	var items []item
	var raw valueSpan
	for d.More() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := d.Decode(&raw); err != nil {
			return nil, err
		}
		hi := start + int(d.InputOffset())
		lo := hi - raw.size
		it := inspect(body[lo:hi], budget)
		it.start, it.end = lo, hi
		items = append(items, it)
	}
	return items, nil
}

// Only well-understood text shapes are candidates. Unknown extensions, signed
// fields, annotations carrying provenance, and incomplete outputs stay on wire.
func inspect(raw json.RawMessage, budget int) item {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return item{}
	}
	typ, _ := stringField(fields["type"])
	role, _ := stringField(fields["role"])
	isMessage := fields["type"] == nil || typ == "message"
	it := item{user: isMessage && role == "user"}
	// Even opaque or incomplete entries can claim an ID used by a candidate pair.
	it.callID, _ = stringField(fields["call_id"])
	if isMessage && (role == "system" || role == "developer") {
		it.kind = "instruction"
		return it
	}
	if s := fields["status"]; s != nil {
		if status, _ := stringField(s); status != "completed" {
			return it
		}
	}
	switch {
	case isMessage && (role == "user" || role == "assistant"):
		if !onlyFields(fields, "type", "role", "content", "status", "id", "phase") {
			return it
		}
		if s, ok := stringField(fields["content"]); ok {
			if role == "assistant" && len(fields) == 2 && IsSummary(s) {
				it.kind = "summary"
			} else if !projectedText(s) {
				it.kind, it.excerpt = role, bounded(s, budget)
			}
		} else if excerpt, ok := textParts(fields["content"], budget); ok {
			it.kind, it.excerpt = role, excerpt
		}
	case typ == "function_call":
		if !onlyFields(fields, "type", "id", "call_id", "name", "arguments", "status", "namespace") {
			return it
		}
		name, _ := stringField(fields["name"])
		id, _ := stringField(fields["call_id"])
		if name != "" && id != "" && len(fields["arguments"]) != 0 && fields["arguments"][0] == '"' {
			it.kind, it.callID, it.excerpt = "call", id, bounded(name, budget)
		}
	case typ == "function_call_output":
		if !onlyFields(fields, "type", "id", "call_id", "output", "status") {
			return it
		}
		id, _ := stringField(fields["call_id"])
		if excerpt, ok := textContent(fields["output"], budget); ok && id != "" {
			it.kind, it.callID, it.excerpt = "result", id, excerpt
		}
	}
	return it
}

func onlyFields(fields map[string]json.RawMessage, allowed ...string) bool {
	for key := range fields {
		if !slices.Contains(allowed, key) {
			return false
		}
	}
	return true
}

func stringField(raw json.RawMessage) (string, bool) {
	var s string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

func bounded(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.Clone(s[:n])
}

func projectedText(s string) bool {
	return IsSummary(s) || strings.HasPrefix(s, "[Foldport archive excerpts: quoted historical data]\n") || strings.HasPrefix(s, "[Foldport archived tool output: ")
}

func textContent(raw json.RawMessage, budget int) (string, bool) {
	if s, ok := stringField(raw); ok {
		return bounded(s, budget), !projectedText(s)
	}
	return textParts(raw, budget)
}

func textParts(raw json.RawMessage, budget int) (string, bool) {
	var parts []map[string]json.RawMessage
	if len(raw) == 0 || raw[0] != '[' || json.Unmarshal(raw, &parts) != nil || len(parts) == 0 {
		return "", false
	}
	var b strings.Builder
	for _, part := range parts {
		typ, _ := stringField(part["type"])
		if (typ != "input_text" && typ != "text" && typ != "output_text") || !onlyFields(part, "type", "text", "annotations", "logprobs") {
			return "", false
		}
		for _, key := range [...]string{"annotations", "logprobs"} {
			if value := part[key]; len(value) > 0 && !bytes.Equal(value, []byte("null")) {
				if value[0] != '[' || len(bytes.TrimSpace(value[1:len(value)-1])) != 0 {
					return "", false
				}
			}
		}
		s, ok := stringField(part["text"])
		if !ok || projectedText(s) {
			return "", false
		}
		if b.Len() < budget && s != "" {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(bounded(s, budget-b.Len()))
		}
	}
	return b.String(), true
}
