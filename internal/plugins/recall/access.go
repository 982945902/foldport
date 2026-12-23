package recall

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"

	"foldport/internal/archive"
	"foldport/internal/pluginrt"
	"foldport/internal/projection"
	"foldport/internal/scoped"
	"foldport/internal/workflow"
)

type operation func(context.Context, *archive.Store, string, *projection.Turn, json.RawMessage, workflow.Inputs) (json.RawMessage, error)

func registerOperation(h pluginrt.Host, raw json.RawMessage, a *scoped.Archive, name, description string, run operation) error {
	return projection.RegisterOperation(h, raw, pluginrt.Kernel{Name: name, Description: description, ReadsTurn: true, Run: func(ctx context.Context, c *pluginrt.Call, args json.RawMessage, inputs workflow.Inputs) (json.RawMessage, error) {
		store, err := a.Store(c)
		if err != nil {
			return nil, err
		}
		t, err := projection.From(c)
		if err != nil {
			return nil, err
		}
		return run(ctx, store, c.Session, t, args, inputs)
	}})
}

type readTool func(context.Context, *archive.Store, *pluginrt.Call, json.RawMessage) (any, error)

func registerTool(h pluginrt.Host, a *scoped.Archive, t pluginrt.Tool, read readTool) error {
	t.Approval = "read"
	mounted, err := mountReader(h, &t)
	if err != nil {
		return err
	}
	if err := h.Kernel(pluginrt.Kernel{Name: t.Target, Description: t.Description, Run: func(ctx context.Context, c *pluginrt.Call, args json.RawMessage, _ workflow.Inputs) (json.RawMessage, error) {
		if mounted != nil {
			if result, handled, err := mounted(ctx, c, t.Name, args); handled {
				return result, err
			}
		}
		store, err := a.Store(c)
		if err != nil {
			return nil, err
		}
		value, err := read(ctx, store, c, args)
		if err != nil {
			return nil, err
		}
		result, err := json.Marshal(value)
		if err == nil {
			store.RememberArchiveRefs(ctx, c.Session, archiveResultRefs(value))
		}
		return result, err
	}}); err != nil {
		return err
	}
	return h.Tool(t)
}

func localArchiveRef(ref string) *pluginrt.ToolInputError {
	return &pluginrt.ToolInputError{Code: "local_artifact_uri", Message: "local:// is an OMP artifact URI. Use read to open it, or pass an exact Foldport archive ref.",
		Recovery: &pluginrt.ToolRecovery{Action: "retry", Tool: "read", Arguments: map[string]any{"path": ref}}}
}

func archiveRefNotFound(store *archive.Store, session, ref string) *pluginrt.ToolInputError {
	issued := store.ArchiveRefWasIssued(session, ref)
	recovery := &pluginrt.ToolRecovery{Action: "search_again", Tool: "foldport_search"}
	if issued {
		recovery = &pluginrt.ToolRecovery{Action: "use_ticket"}
	}
	return &pluginrt.ToolInputError{Code: "archive_ref_not_found", Message: "reference not found in this conversation. Copy the exact case-sensitive ref from a Foldport result in this conversation.",
		Recovery: recovery, Incident: issued}
}

const pageSchema = `{"type":"object","properties":{"ref":{"type":"string"},"offset":{"type":"integer","minimum":0},"max_bytes":{"type":"integer","minimum":4,"maximum":65536}},"required":["ref"],"additionalProperties":false}`

type pageArgs struct {
	Ref    string `json:"ref"`
	Offset int    `json:"offset"`
	Max    int    `json:"max_bytes"`
}

type pageResult struct {
	archive.Page
	NextCall *pluginrt.ToolRecovery `json:"next_call,omitempty"`
}

func pageCall(action, tool, ref string, offset, maxBytes int) *pluginrt.ToolRecovery {
	return &pluginrt.ToolRecovery{Action: action, Tool: tool,
		Arguments: map[string]any{"ref": ref, "offset": offset, "max_bytes": maxBytes}}
}

func readPage(kind string) readTool {
	return func(ctx context.Context, store *archive.Store, c *pluginrt.Call, args json.RawMessage) (any, error) {
		a := pageArgs{Max: 8192}
		if err := pluginrt.Decode(args, &a); err != nil {
			return nil, err
		}
		return readArchivePage(ctx, store, c.Session, kind, a, a.Max)
	}
}

func readArchivePage(ctx context.Context, store *archive.Store, session, kind string, a pageArgs, budget int) (pageResult, error) {
	tool := "foldport_retrieve"
	if kind != "" {
		tool = "foldport_expand"
	}
	if a.Ref == "" || a.Max > 65536 {
		return pageResult{}, &pluginrt.ToolInputError{Code: "invalid_arguments", Message: "supply ref and max_bytes 4–65536",
			Recovery: &pluginrt.ToolRecovery{Action: "check_tool_schema", Tool: tool}}
	}
	if strings.HasPrefix(a.Ref, "local://") {
		return pageResult{}, localArchiveRef(a.Ref)
	}
	p, err := store.ReadPage(ctx, session, a.Ref, a.Offset, min(a.Max, budget))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return pageResult{}, archiveRefNotFound(store, session, a.Ref)
	case errors.Is(err, archive.ErrPageRange):
		return pageResult{}, &pluginrt.ToolInputError{Code: "invalid_page_range",
			Message:  "invalid archive page range. Use max_bytes 4–65536. Resume from the previous page's next_call or copy next_offset verbatim. If neither is available, restart and discard any partial copy.",
			Recovery: pageCall("restart_pagination", tool, a.Ref, 0, max(4, a.Max))}
	case err == nil && kind != "" && p.Kind != kind:
		return pageResult{}, &pluginrt.ToolInputError{Code: "wrong_archive_kind", Message: "reference is not a folded history block. Use foldport_retrieve for this archive ref.",
			Recovery: pageCall("retry", "foldport_retrieve", a.Ref, a.Offset, a.Max)}
	}
	result := pageResult{Page: p}
	if err == nil && p.Next != 0 {
		result.NextCall = pageCall("continue", tool, a.Ref, p.Next, a.Max)
	}
	return result, err
}

type getRead func(*http.Request, *archive.Store, string) (any, error)

func endpoint(h pluginrt.Host, a *scoped.Archive, name string, read getRead) error {
	return h.Endpoint(name, func(route pluginrt.Route) (http.Handler, error) {
		if route.Workflow != "" {
			return nil, fmt.Errorf("%s does not take a workflow", name)
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			c := pluginrt.FromContext(r.Context())
			if c == nil || c.Session == "" {
				http.Error(w, "archive access requires X-Foldport-Session or a client conversation header", http.StatusBadRequest)
				return
			}
			store, err := a.Store(c)
			var value any
			if err == nil {
				value, err = read(r, store, c.Session)
			}
			var failure *pluginrt.HTTPError
			switch {
			case errors.Is(err, sql.ErrNoRows):
				http.NotFound(w, r)
			case errors.As(err, &failure):
				http.Error(w, failure.Error(), failure.Status)
			case err != nil:
				log.Printf("%s: %v", name, err)
				http.Error(w, "archive read failed", http.StatusInternalServerError)
			default:
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Cache-Control", "no-store")
				if err := json.NewEncoder(w).Encode(value); err != nil {
					log.Printf("archive response: %v", err)
				}
			}
		}), nil
	})
}

func byRef(get func(context.Context, *archive.Store, string, string) (any, error)) getRead {
	return func(r *http.Request, store *archive.Store, session string) (any, error) {
		ref := r.URL.Query().Get("ref")
		if ref == "" {
			return nil, pluginrt.Errorf(http.StatusBadRequest, "missing ref")
		}
		return get(r.Context(), store, session, ref)
	}
}
