package plugins

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"

	"foldport/internal/archive"
	"foldport/internal/gateway"
	"foldport/internal/history"
)

// A stateless Streamable HTTP server. MCP transport sessions are not chat IDs;
// only the gateway's regular conversation binding can select an archive.
type mcpServer struct {
	archive *archivePolicy
	history *history.Policy
	jev     bool
	tools   []mcpTool
}

type mcpTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"inputSchema"`
}

const pageSchema = `{"type":"object","properties":{"ref":{"type":"string"},"offset":{"type":"integer","minimum":0},"max_bytes":{"type":"integer","minimum":4,"maximum":65536}},"required":["ref"],"additionalProperties":false}`

func mountMCP(m *gateway.Mount, raw json.RawMessage) (io.Closer, error) {
	cfg := struct {
		Route string `json:"route"`
	}{"/mcp"}
	if err := gateway.Decode(raw, &cfg); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(cfg.Route, "/") {
		return nil, errors.New("mcp requires an absolute route")
	}
	h := &mcpServer{}
	if m.Lookup("mcp") == nil {
		if err := m.Provide("mcp", h); err != nil {
			return nil, err
		}
	}
	m.OnReady(func() error {
		h.archive, _ = m.Lookup(archiveKey).(*archivePolicy)
		if h.archive == nil {
			return errors.New("mcp requires the archive plugin")
		}
		ops, _ := m.Lookup("operations").(bindings)
		for _, t := range []mcpTool{
			{"foldport_search", "Search originals in this conversation. Returns ranked references with snippets.", json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","minLength":1},"limit":{"type":"integer","minimum":1,"maximum":100}},"required":["query"],"additionalProperties":false}`)},
			{"foldport_retrieve", "Read original text by reference. Continue with next_offset; omit offset to start at byte zero.", json.RawMessage(pageSchema)},
			{"foldport_expand", "Read the original ordered Responses items from a history fold. Concatenate text pages at next_offset to obtain its JSON array.", json.RawMessage(pageSchema)},
		} {
			if ops[strings.TrimPrefix(t.Name, "foldport_")] != nil {
				h.tools = append(h.tools, t)
			}
		}
		h.history, _ = m.Lookup("history").(*history.Policy)
		h.jev = m.Lookup("jev") != nil
		if h.history != nil && h.history.Author == "model" && (ops["expand"] != nil || ops["retrieve"] != nil) {
			h.tools = append(h.tools, mcpTool{"compress", "Commit the current model's summaries of offered history ranges in one batch.", json.RawMessage(`{"type":"object","properties":{"content":{"type":"string","minLength":1}},"required":["content"],"additionalProperties":false}`)})
		}
		if ops["search"] != nil && ops["retrieve"] != nil {
			h.tools = append(h.tools, mcpTool{"search_context", "Search compressed summaries, folded originals and eligible archived tool outputs in this conversation.", json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","minLength":1},"limit":{"type":"integer","minimum":1}},"required":["query"],"additionalProperties":false}`)})
		}
		if len(h.tools) == 0 {
			return errors.New("mcp requires at least one of search, retrieve or expand")
		}
		return nil
	})
	return nil, m.Handle("POST "+cfg.Route, h)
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

const mcpVersion = "2025-06-18"

func (h *mcpServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
	if v := r.Header.Get("MCP-Protocol-Version"); v != "" && v != mcpVersion && v != "2025-03-26" {
		http.Error(w, "unsupported MCP version", http.StatusBadRequest)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 65536)
	body, err := io.ReadAll(r.Body)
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
		result, failure = h.dispatch(r, req)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Version string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result,omitempty"`
		Error   *rpcError       `json:"error,omitempty"`
	}{"2.0", req.ID, result, failure})
}

func (h *mcpServer) dispatch(r *http.Request, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			Version string `json:"protocolVersion"`
		}
		if json.Unmarshal(req.Params, &p) != nil || p.Version == "" {
			return nil, &rpcError{-32602, "protocolVersion required"}
		}
		v := mcpVersion
		if p.Version == "2025-03-26" {
			v = p.Version
		}
		return map[string]any{"protocolVersion": v, "capabilities": map[string]any{"tools": struct{}{}}, "serverInfo": map[string]string{"name": "foldport", "version": "1"}}, nil
	case "ping":
		return struct{}{}, nil
	case "tools/list":
		return map[string]any{"tools": h.tools}, nil
	case "tools/call":
		var p struct {
			Name string          `json:"name"`
			Args json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal(req.Params, &p) != nil {
			return nil, &rpcError{-32602, "invalid tool parameters"}
		}
		for _, t := range h.tools {
			if t.Name != p.Name {
				continue
			}
			s := gateway.Selected(r)
			if s.Session == "" {
				return nil, &rpcError{-32602, "supply X-Foldport-Session for the conversation"}
			}
			store, ok := h.archive.groups.Store(s.Group)
			if !ok {
				return nil, &rpcError{-32603, "storage group unavailable"}
			}
			value, err := h.call(r, store, s.Session, p.Name, p.Args)
			text := ""
			if err == nil {
				var b []byte
				b, err = json.Marshal(value)
				text = string(b)
			}
			if err != nil {
				text = err.Error()
			}
			return map[string]any{"content": []map[string]string{{"type": "text", "text": text}}, "isError": err != nil}, nil
		}
		return nil, &rpcError{-32602, "tool not mounted"}
	default:
		return nil, &rpcError{-32601, "method not found"}
	}
}

func (h *mcpServer) call(r *http.Request, store *archive.Store, session, name string, args json.RawMessage) (any, error) {
	switch name {
	case "compress":
		var a struct {
			Content string `json:"content"`
		}
		if err := gateway.Decode(args, &a); err != nil {
			return nil, err
		}
		refs, err := history.Compress(r.Context(), store, session, h.archive.ttl, *h.history, a.Content)
		if err != nil {
			return nil, err
		}
		return map[string]any{"refs": refs}, nil
	case "search_context":
		a := struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}{Limit: 5}
		if err := gateway.Decode(args, &a); err != nil {
			return nil, err
		}
		includeJev := h.jev && r.Header.Get("X-Foldport-Jev-Ccr") == "1"
		return store.SearchContext(r.Context(), session, a.Query, a.Limit, includeJev)
	default:
		return mcpRead(r.Context(), store, session, name, args)
	}
}

func mcpRead(ctx context.Context, store *archive.Store, session, name string, args json.RawMessage) (any, error) {
	if name == "foldport_search" {
		a := struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}{Limit: 10}
		if err := gateway.Decode(args, &a); err != nil {
			return nil, err
		}
		if n := len(strings.Fields(a.Query)); len(a.Query) > 8192 || n < 1 || n > 32 || a.Limit < 1 || a.Limit > 100 {
			return nil, errors.New("query must have 1–32 terms, limit 1–100")
		}
		return store.Search(ctx, session, a.Query, a.Limit)
	}
	a := struct {
		Ref    string `json:"ref"`
		Offset int    `json:"offset"`
		Max    int    `json:"max_bytes"`
	}{Max: 8192}
	if err := gateway.Decode(args, &a); err != nil {
		return nil, err
	}
	if a.Ref == "" || a.Max > 65536 {
		return nil, errors.New("supply ref and max_bytes 4–65536")
	}
	p, err := store.ReadPage(ctx, session, a.Ref, a.Offset, a.Max)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && name == "foldport_expand" && p.Kind != history.BlockKind) {
		return nil, errors.New("reference not found in this conversation")
	}
	return p, err
}
