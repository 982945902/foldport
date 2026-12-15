package responses

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"sync"
	"time"

	"foldport/internal/archive"
	"foldport/internal/ompwire"
	"foldport/internal/promptstats"
)

// Content hashes stay in memory. Logs use fixed labels and hashed owner and
// response IDs so transfer metrics can be joined without storing prompts.
type prefixTrace struct {
	session string
	owners  ompwire.RecentSessions[prefixBaseline]
}

type prefixBaseline struct {
	mu       sync.Mutex
	previous *prefixSample
}

type prefixSample struct {
	at                time.Time
	request, response string
	branch            ompwire.Branch
	before, sent      prefixShape
}

func traceDigest(id string) string {
	if id == "" {
		return ""
	}
	h := sha256.Sum256([]byte(id))
	return hex.EncodeToString(h[:16])
}

func (s *prefixSample) identify(id string) { s.response = traceDigest(id) }

type prefixItem struct {
	digest  [32]byte
	payload [32]byte
	kind    string
	weight  int
}

type prefixShape struct {
	input, tools  []prefixItem
	controls      [len(controlNames)][32]byte
	initialWeight int
	truncated     bool
}

var controlNames = [...]string{"model", "instructions", "tools", "reasoning", "prompt_cache_key", "previous_response_id", "tool_choice", "text", "other"}

func fingerprint(body []byte) (p prefixShape) {
	// Bound diagnostics independently of the gateway's byte limit, including
	// pathological arrays of tiny items. Unknown controls get a single digest.
	other := sha256.New()
	add := func(dst *[]prefixItem, v wireValue, tool bool) {
		if len(*dst) >= 16384 {
			p.truncated = true
			return
		}
		item := prefixItem{digest: sha256.Sum256(v.raw), kind: "tool", weight: promptstats.Weight(v.raw)}
		if !tool {
			item.kind = prefixKind(v, &item.payload)
		}
		*dst = append(*dst, item)
	}
	wireValue{raw: body}.children('{', func(key string, field wireValue) {
		switch key {
		case "input":
			if !field.children('[', func(_ string, v wireValue) { add(&p.input, v, false) }) {
				add(&p.input, field, false)
			}
			return
		case "tools":
			field.children('[', func(_ string, v wireValue) { add(&p.tools, v, true) })
			p.initialWeight += promptstats.Weight(field.raw)
		case "instructions":
			p.initialWeight += promptstats.Weight(field.raw)
		}
		for i, name := range controlNames[:len(controlNames)-1] {
			if key == name {
				p.controls[i] = sha256.Sum256(field.raw)
				return
			}
		}
		other.Write([]byte(key))
		other.Write([]byte{0})
		other.Write(field.raw)
		other.Write([]byte{0})
	})
	other.Sum(p.controls[len(controlNames)-1][:0])
	return p
}

// A changed ID or reasoning signature can break the wire prefix even when
// the rendered message is unchanged. Retain no text or free-form field names.
// Labels are a closed vocabulary. Even role/type can contain arbitrary text.
func prefixKind(item wireValue, payload *[32]byte) string {
	var role, kind string
	item.children('{', func(key string, v wireValue) {
		switch key {
		case "content", "output", "arguments", "summary":
			*payload = sha256.Sum256(v.raw)
		case "role":
			role = v.text()
		case "type":
			kind = v.text()
		}
	})
	switch role {
	case "system", "developer", "user", "assistant":
		for _, tag := range []struct{ marker, label string }{
			{"[Foldport history fold: ", "fold"}, {"[Foldport compact handoff]", "handoff"},
			{"[Foldport branch notes]", "notes"}, {"<kata_todo>", "kata"}, {"<system-reminder>", "reminder"},
		} {
			if bytes.Contains(item.raw, []byte(tag.marker)) {
				return tag.label
			}
		}
		return role
	}
	switch kind {
	case "function_call_output", "custom_tool_call_output":
		if bytes.Contains(item.raw, []byte(archive.ToolHeader)) {
			return "pointer"
		}
		if bytes.Contains(item.raw, []byte("[shaken ~")) {
			return "shake"
		}
		return "result"
	case "function_call", "reasoning", "configuration_update", "message":
		return kind
	}
	return "other"
}

type prefixDelta struct {
	Payload   string   `json:"payload,omitempty"`
	Tail      string   `json:"tail,omitempty"`
	Controls  []string `json:"controls,omitempty"`
	FirstTool int      `json:"first_tool,omitempty"`
	Change    string   `json:"change"`
	First     int      `json:"first_item,omitempty"`
	From      string   `json:"from,omitempty"`
	To        string   `json:"to,omitempty"`
	Before    int      `json:"old_count"`
	After     int      `json:"new_count"`
	Estimate  int      `json:"estimated_tokens_before_item"`
}

// Both indices are one-based. Text weights are diagnostic approximations, not
// provider tokenizer offsets. A control change is independent of input changes.
func comparePrefix(a, b prefixShape) prefixDelta {
	d := prefixDelta{Before: len(a.input), After: len(b.input)}
	if n := len(b.input); n != 0 && !b.truncated {
		d.Tail = b.input[n-1].kind
	}
	for i, name := range controlNames {
		if a.controls[i] != b.controls[i] {
			d.Controls = append(d.Controls, name)
		}
	}
	for i, t := range b.tools {
		if i >= len(a.tools) || a.tools[i].digest != t.digest {
			d.FirstTool = i + 1
			break
		}
	}
	if d.FirstTool == 0 && len(a.tools) > len(b.tools) {
		d.FirstTool = len(b.tools) + 1
	}
	i, weight := 0, b.initialWeight
	for i < len(a.input) && i < len(b.input) && a.input[i].digest == b.input[i].digest {
		weight += b.input[i].weight
		i++
	}
	d.Estimate = promptstats.Tokens(weight)
	if a.truncated || b.truncated {
		d.Change = "limit"
		return d
	}
	if i == len(a.input) && i == len(b.input) {
		d.Change = "same"
		return d
	}
	d.First = i + 1
	if i < len(a.input) {
		d.From = a.input[i].kind
	}
	if i < len(b.input) {
		d.To = b.input[i].kind
	}
	switch {
	case i == len(a.input):
		d.Change = "append"
	case i == len(b.input):
		d.Change = "shorten"
	case i+1 < len(b.input) && a.input[i].digest == b.input[i+1].digest:
		d.Change = "insert"
	case i+1 < len(a.input) && a.input[i+1].digest == b.input[i].digest:
		d.Change = "remove"
	default:
		d.Change = "replace"
		if a.input[i].kind == b.input[i].kind && a.input[i].payload != ([32]byte{}) && b.input[i].payload != ([32]byte{}) {
			d.Payload = "changed"
			if a.input[i].payload == b.input[i].payload {
				d.Payload = "same"
			}
		}
	}
	return d
}

func (b *prefixBaseline) advance(s *prefixSample) *prefixSample {
	b.mu.Lock()
	defer b.mu.Unlock()
	previous := b.previous
	if previous == nil || s.at.After(previous.at) {
		b.previous = s
	}
	return previous
}

func (t *prefixTrace) record(group, session string, s *prefixSample, snapshot promptstats.Snapshot) {
	previous := t.owners.Get(group, session).advance(s)
	event := map[string]any{
		"at": s.at, "request": s.request, "response_hash": s.response, "session_hash": traceDigest(session),
		"input": snapshot.ProviderInputTokens, "cached": snapshot.ProviderCachedTokens,
		"fold_saved": snapshot.FoldTokens, "pointer_saved": snapshot.PointerTokens,
	}
	if previous == nil {
		event["baseline"] = true
	} else if !s.at.After(previous.at) {
		event["out_of_order"] = true
	} else {
		event["previous"] = previous.request
		event["branch_changed"] = s.branch.Lineage != previous.branch.Lineage || s.branch.Boundary != previous.branch.Boundary
		event["ingress"] = comparePrefix(previous.before, s.before)
		event["egress"] = comparePrefix(previous.sent, s.sent)
	}
	line, err := json.Marshal(event)
	if err == nil {
		log.Printf("foldport prefix_trace %s", line)
	}
}
