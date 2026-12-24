// Package ompwire handles native OMP metadata at the HTTP transport boundary.
package ompwire

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"foldport/internal/pluginrt"
)

// Host is the native extension's sideband, never part of an upstream request.
// A provider's prompt_cache_key, session_id or transport session is not proof
// of ownership: multiple OMP children can share those identifiers.
type Host struct {
	owner  string
	optOut bool
}

type hostKey struct{}

func (h Host) Attach(c *pluginrt.Call) { c.Set(hostKey{}, h) }

func From(c *pluginrt.Call) Host {
	h, _ := c.Get(hostKey{}).(Host)
	return h
}

func Native(headers http.Header) bool {
	return headers.Get("X-Bili-Host-Recovery-Owner") != "" || headers.Get("X-Bili-Plugin") == "omp"
}

func StripHeaders(headers http.Header) {
	for _, name := range [...]string{
		"X-Bili-Host-Recovery-Owner", "X-Bili-Plugin", "X-Bili-Plugin-Conversation", "X-Bili-Pf-Delta",
		"X-Foldport-Omp-Lineage", "X-Foldport-Omp-Agent-Turn", MemoryHeader, BranchNoteHeader, LearnHeader, CandidatesHeader,
		"X-Foldport-Omp-Tool-Sources", "X-Foldport-Omp-Boundary-Type",
	} {
		headers.Del(name)
	}
}

// StripHost removes only the three private top-level fields. Keep all retained
// values, field order and numeric spellings intact; don't decode tool output.
func StripHost(body []byte) ([]byte, Host, error) {
	input := bytes.TrimSpace(body)
	var h Host
	var out []byte
	start, kept, n := 1, false, 0
	var sawOwner, duplicate bool
	ok := Children(input, '{', func(key string, at int, item []byte) {
		end := at + len(item)
		skip := true
		switch key {
		case "biliJevHostSession":
			if sawOwner {
				duplicate = true
			}
			sawOwner = true
			_ = json.Unmarshal(item, &h.owner)
		case "biliJevCcr":
			h.optOut = true // presence, even `null`, opts out
		case "biliOmpSyntheticPck":
		default:
			skip = false
		}
		if skip {
			if out == nil {
				out = make([]byte, 0, len(input))
				out = append(out, input[:start]...)
			}
		} else {
			if out != nil {
				from := start
				if !kept && n > 0 {
					from += bytes.IndexByte(input[start:at], ',') + 1
				}
				out = append(out, input[from:end]...)
			}
			kept = true
		}
		start = end
		n++
	})
	if !ok {
		return nil, Host{}, errors.New("expected a JSON Responses request object")
	}
	if duplicate {
		h.owner = ""
	}
	if out == nil {
		return body, h, nil
	}
	return append(out, input[start:]...), h, nil
}

func (h Host) Owns(headers http.Header, session string) bool {
	one := func(name, value string) bool { v := headers.Values(name); return len(v) == 1 && v[0] == value }
	return session != "" && h.owner == session && strings.TrimSpace(session) == session && len(session) <= 512 &&
		one("X-Bili-Host-Recovery-Owner", "omp") && one("X-Bili-Plugin", "omp") && one("X-Bili-Plugin-Conversation", session) &&
		(len(headers.Values("X-Foldport-Session")) == 0 || one("X-Foldport-Session", session)) &&
		len(headers.Values("X-Bili-Ws-Lane")) == 0 && len(headers.Values("X-Codex-Turn-Metadata")) == 0
}
func (h Host) OptedIn(headers http.Header) bool {
	return !h.optOut && len(headers.Values("X-Bili-Pf-Delta")) == 0 && len(headers.Values("X-Openai-Internal-Codex-Responses-Lite")) == 0
}

type Branch struct {
	Tip      string
	Boundary string
	Lineage  string
}

func ValidEntryID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for i := range len(id) {
		c := id[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func HandoffSession(headers http.Header) string {
	values := headers.Values("X-Foldport-Session")
	if len(values) != 1 || len(values[0]) == 0 || len(values[0]) > 512 {
		return ""
	}
	for i := range len(values[0]) {
		if values[0][i] < 0x21 || values[0][i] > 0x7e {
			return ""
		}
	}
	return values[0]
}

func HandoffBranch(headers http.Header, session string) (Branch, bool) {
	tips := headers.Values("X-Foldport-Omp-Tip")
	if len(tips) != 1 || !ValidEntryID(tips[0]) || HandoffSession(headers) != session {
		return Branch{}, false
	}
	branch := Branch{Tip: tips[0]}
	if ids := headers.Values("X-Foldport-Omp-Boundary"); len(ids) != 0 {
		if len(ids) != 1 || !ValidEntryID(ids[0]) {
			return Branch{}, false
		}
		branch.Boundary = ids[0]
	}
	if ids := headers.Values("X-Foldport-Omp-Lineage"); len(ids) == 1 && ValidEntryID(ids[0]) {
		branch.Lineage = ids[0]
	}
	return branch, true
}
