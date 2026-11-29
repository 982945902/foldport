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
	for _, name := range [...]string{"X-Bili-Host-Recovery-Owner", "X-Bili-Plugin", "X-Bili-Plugin-Conversation", "X-Bili-Pf-Delta"} {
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
