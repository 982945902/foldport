// Package mcp serves a profile's declared tools over stateless Streamable HTTP.
package mcp

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"

	"foldport/internal/pluginrt"
)

var Plugin = pluginrt.Plugin{
	ID: "mcp", API: pluginrt.APIVersion, Provides: []string{"tools.mcp"},
	Setup: func(h pluginrt.Host, raw json.RawMessage) error {
		if err := pluginrt.Decode(raw, &struct{}{}); err != nil {
			return err
		}
		if err := h.Provide("tools.mcp", struct{}{}); err != nil {
			return err
		}
		if err := registerTicketTool(h); err != nil {
			return err
		}
		return h.Endpoint("mcp", func(route pluginrt.Route) (http.Handler, error) {
			if route.Workflow != "" {
				return nil, errors.New("MCP dispatches the target registered by each tool")
			}
			return server{profile: route.Profile}, nil
		})
	},
}

type server struct {
	profile *pluginrt.Profile
}

type rpcRequest struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

const version = "2025-06-18"

func (s server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		if err != nil || u.Scheme != scheme || !strings.EqualFold(u.Host, r.Host) || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || (!strings.EqualFold(u.Hostname(), "localhost") && !net.ParseIP(u.Hostname()).IsLoopback()) {
			http.Error(w, "untrusted MCP origin", http.StatusForbidden)
			return
		}
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/json" {
		http.Error(w, "expected application/json", http.StatusUnsupportedMediaType)
		return
	}
	if v := r.Header.Get("MCP-Protocol-Version"); v != "" && v != version && v != "2025-03-26" {
		http.Error(w, "unsupported MCP version", http.StatusBadRequest)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 65536))
	if err != nil {
		http.Error(w, "could not read MCP request", http.StatusRequestEntityTooLarge)
		return
	}
	var req rpcRequest
	var result any
	var failure *rpcError
	switch {
	case !json.Valid(body):
		failure = &rpcError{-32700, "parse error"}
	case json.Unmarshal(body, &req) != nil || req.Version != "2.0" || req.Method == "" || (len(req.ID) != 0 && req.ID[0] != '"' && req.ID[0] != '-' && (req.ID[0] < '0' || req.ID[0] > '9')):
		req.ID = nil
		failure = &rpcError{-32600, "invalid request"}
	case len(req.ID) == 0:
		w.WriteHeader(http.StatusAccepted)
		return
	default:
		result, failure = s.dispatch(r, req)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Version string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result,omitempty"`
		Error   *rpcError       `json:"error,omitempty"`
	}{"2.0", req.ID, result, failure})
}

func (s server) dispatch(r *http.Request, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			Version string `json:"protocolVersion"`
		}
		if json.Unmarshal(req.Params, &p) != nil || p.Version == "" {
			return nil, &rpcError{-32602, "protocolVersion required"}
		}
		v := version
		if p.Version == "2025-03-26" {
			v = p.Version
		}
		return map[string]any{"protocolVersion": v, "capabilities": map[string]any{"tools": struct{}{}}, "serverInfo": map[string]string{"name": "foldport", "version": "1"}}, nil
	case "ping":
		return struct{}{}, nil
	case "tools/list":
		tools := s.profile.Tools()
		call := pluginrt.FromContext(r.Context())
		visible := tools[:0]
		for i := range tools {
			t := &tools[i]
			if t.Discover == nil || t.Discover(call, t) {
				visible = append(visible, *t)
			}
		}
		if visible == nil {
			visible = []pluginrt.Tool{}
		}
		return map[string]any{"tools": visible}, nil
	case "tools/call":
		var p struct {
			Name string          `json:"name"`
			Args json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal(req.Params, &p) != nil {
			return nil, &rpcError{-32602, "invalid tool parameters"}
		}
		t, ok := s.profile.Tool(p.Name)
		if !ok {
			return nil, &rpcError{-32602, "tool not mounted"}
		}
		call := pluginrt.FromContext(r.Context())
		if call == nil || call.Session == "" {
			return nil, &rpcError{-32602, "supply X-Foldport-Session for the conversation"}
		}
		if p.Args == nil {
			p.Args = json.RawMessage(`{}`)
		}
		value, err := s.profile.InvokeTool(r.Context(), call, t, p.Args)
		text := string(value)
		if err != nil {
			text = ticketToolError(r.Context(), call, t, err)
		} else if trackToolRecovery(t.Target) {
			call.RecordToolRecovery(r.Context(), t.Name)
		}
		content := []map[string]string{{"type": "text", "text": text}}
		if err == nil && t.Target == "archive.search.tool" && text == "[]" {
			var scope struct{ Ref, Mount string }
			notice := "No matching original or summary found in this conversation."
			if json.Unmarshal(p.Args, &scope) == nil {
				if scope.Ref != "" {
					notice = "No match found in the specified archive entry."
				} else if scope.Mount != "" {
					notice = "No match found in the mounted history."
				}
			}
			content = append(content, map[string]string{"type": "text", "text": notice})
		}
		return map[string]any{"content": content, "isError": err != nil}, nil
	default:
		return nil, &rpcError{-32601, "method not found"}
	}
}
