package jev

import (
	"bytes"
	"errors"
	"net/http"
	"strings"
)

// Host is the native extension's sideband, never part of an upstream request.
// A provider's prompt_cache_key, session_id or transport session is not proof
// of ownership: multiple OMP children can share those identifiers.
type Host struct {
	owner  string
	optOut bool
}

// StripHost removes only the three private top-level fields. Keep all retained
// values, field order and numeric spellings intact; don't decode tool output.
func StripHost(body []byte) ([]byte, Host, error) {
	input := bytes.TrimSpace(body)
	v := span{data: input}
	var h Host
	var out []byte
	start, kept, n := 1, false, 0
	var sawOwner, duplicate bool
	ok := v.children('{', func(key string, item span) {
		end := item.at + len(item.data)
		skip := true
		switch key {
		case "biliJevHostSession":
			if sawOwner {
				duplicate = true
			}
			sawOwner = true
			h.owner, _ = item.str()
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
					from += bytes.IndexByte(input[start:item.at], ',') + 1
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
