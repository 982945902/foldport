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
	if err := h.Kernel(pluginrt.Kernel{Name: t.Target, Description: t.Description, Run: func(ctx context.Context, c *pluginrt.Call, args json.RawMessage, _ workflow.Inputs) (json.RawMessage, error) {
		store, err := a.Store(c)
		if err != nil {
			return nil, err
		}
		value, err := read(ctx, store, c, args)
		if err != nil {
			return nil, err
		}
		return json.Marshal(value)
	}}); err != nil {
		return err
	}
	return h.Tool(t)
}

var (
	errLocalArchiveRef    = errors.New("local:// is an OMP artifact URI. Use read to open it, or pass an exact Foldport archive ref.")
	errArchiveRefNotFound = errors.New("reference not found in this conversation. Copy the exact case-sensitive ref from a Foldport result in this conversation.")
)

const pageSchema = `{"type":"object","properties":{"ref":{"type":"string"},"offset":{"type":"integer","minimum":0},"max_bytes":{"type":"integer","minimum":4,"maximum":65536}},"required":["ref"],"additionalProperties":false}`

type pageArgs struct {
	Ref    string `json:"ref"`
	Offset int    `json:"offset"`
	Max    int    `json:"max_bytes"`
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

func readArchivePage(ctx context.Context, store *archive.Store, session, kind string, a pageArgs, budget int) (archive.Page, error) {
	if a.Ref == "" || a.Max > 65536 {
		return archive.Page{}, errors.New("supply ref and max_bytes 4–65536")
	}
	if strings.HasPrefix(a.Ref, "local://") {
		return archive.Page{}, errLocalArchiveRef
	}
	p, err := store.ReadPage(ctx, session, a.Ref, a.Offset, min(a.Max, budget))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return archive.Page{}, errArchiveRefNotFound
	case errors.Is(err, archive.ErrPageRange):
		return archive.Page{}, errors.New("invalid archive page range. Use max_bytes 4–65536. Omit offset for the first page and copy next_offset verbatim for later pages. When next_offset is absent, the entry is complete.")
	case err == nil && kind != "" && p.Kind != kind:
		return archive.Page{}, errors.New("reference is not a folded history block. Use foldport_retrieve for this archive ref.")
	}
	return p, err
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
