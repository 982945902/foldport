package recall

import (
	"context"
	"encoding/json"
	"slices"
	"unicode/utf8"

	"foldport/internal/archive"
	"foldport/internal/pluginrt"
	"foldport/internal/projection"
	"foldport/internal/shared"
)

type mountedRead func(context.Context, *pluginrt.Call, string, json.RawMessage) (json.RawMessage, bool, error)

func mountReader(h pluginrt.Host, t *pluginrt.Tool) (mountedRead, error) {
	s, _ := h.Service(sharingService).(*sharing)
	if s == nil {
		return nil, nil
	}
	var help string
	switch t.Name {
	case "foldport_retrieve":
		help = "With mount use a published native entry ID as ref."
	case "foldport_expand":
		help = "With mount use its share_id as ref to page through the authorized JSON array of native entries."
	case "foldport_search", "search_context":
		help = "With mount search only the authorized history locally. Use the same mount with returned entry refs."
	default:
		return nil, nil
	}
	var schema map[string]json.RawMessage
	if err := json.Unmarshal(t.InputSchema, &schema); err != nil {
		return nil, err
	}
	var props map[string]json.RawMessage
	if err := json.Unmarshal(schema["properties"], &props); err != nil {
		return nil, err
	}
	props["mount"] = json.RawMessage(mountSchema)
	var err error
	schema["properties"], err = json.Marshal(props)
	if err != nil {
		return nil, err
	}
	private := *t
	t.Discover = func(c *pluginrt.Call, declaration *pluginrt.Tool) bool {
		if !s.authorized(c) {
			*declaration = private
		}
		return true
	}
	t.InputSchema, err = json.Marshal(schema)
	t.Description += " " + help
	return s.mounted, err
}

func (s *sharing) mounted(ctx context.Context, c *pluginrt.Call, tool string, raw json.RawMessage) (json.RawMessage, bool, error) {
	var args struct {
		pageArgs
		queryArgs
		Mount string `json:"mount"`
	}
	args.Max = 8192
	args.Limit = 10
	if tool == "search_context" {
		args.Limit = 5
	}
	if err := pluginrt.Decode(raw, &args); err != nil {
		return nil, true, invalidShare("invalid read arguments")
	}
	if args.Mount == "" {
		return nil, false, nil
	}
	if !s.authorized(c) {
		return nil, true, unavailable()
	}
	id, body, err := s.store.Read(ctx, s.scope(c), c.Session, args.Mount)
	if err != nil {
		return nil, true, sharingError(err)
	}
	var value any
	if tool == "foldport_expand" {
		if id != args.Ref {
			return nil, true, unavailable()
		}
		value, err = mountedPage(args.Mount, tool, "shared_history", args.pageArgs, string(body))
	} else {
		var entries []shared.Entry
		if err = json.Unmarshal(body, &entries); err != nil {
			return nil, true, sharingError(err)
		}
		if args.Ref != "" {
			i := entryIndex(entries, args.Ref)
			if i < 0 {
				return nil, true, unavailable()
			}
			entries = entries[i : i+1]
		}
		switch tool {
		case "foldport_retrieve":
			if args.Ref == "" {
				return nil, true, unavailable()
			}
			value, err = mountedPage(args.Mount, tool, entries[0].Role, args.pageArgs, entries[0].Text)
		case "foldport_search", "search_context":
			if args.Limit < 1 || args.Limit > 100 || args.Ref == "" && !validQuery(args.Query) {
				return nil, true, invalidShare("query requires 1–32 terms and limit 1–100")
			}
			docs := make([]archive.Entry, len(entries))
			for i, e := range entries {
				docs[i] = archive.Entry{Ref: e.ID, Kind: e.Role, Text: e.Text}
			}
			if args.Ref != "" {
				value, err = archive.LiteralHits(docs[0], args.Query, args.Limit)
				if err != nil {
					return nil, true, archiveQueryError(err)
				}
			} else {
				hits := archive.SearchEntries(docs, args.Query, args.Limit)
				if tool == "search_context" {
					results := make([]archive.ContextHit, len(hits))
					for i, x := range hits {
						results[i] = archive.ContextHit{Ref: x.Ref, Source: "original", Title: x.Kind, Snippet: x.Snippet, Tool: "foldport_retrieve"}
					}
					value = results
				} else {
					value = hits
				}
			}
		}
	}
	if err != nil {
		return nil, true, err
	}
	encoded, err := json.Marshal(value)
	return encoded, true, err
}

func mountedPage(mount, tool, kind string, a pageArgs, text string) (pageResult, error) {
	if a.Offset < 0 || a.Offset > len(text) || a.Offset < len(text) && !utf8.RuneStart(text[a.Offset]) || a.Max < 4 || a.Max > 65536 {
		return pageResult{}, invalidShare("invalid UTF-8 page offset or byte limit")
	}
	part := projection.Prefix(text[a.Offset:], a.Max)
	result := pageResult{Page: archive.Page{Ref: a.Ref, Kind: kind, Text: part, Total: len(text), Offset: a.Offset,
		UpstreamIncomplete: archive.ArchivedToolIncomplete(kind, text)}}
	if next := a.Offset + len(part); next < len(text) {
		result.Next = next
		result.NextCall = pageCall("continue", tool, a.Ref, next, a.Max)
		result.NextCall.Arguments["mount"] = mount
	}
	return result, nil
}

func entryIndex(entries []shared.Entry, id string) int {
	return slices.IndexFunc(entries, func(e shared.Entry) bool { return e.ID == id })
}

type historyResult struct {
	Entries []shared.Entry `json:"entries"`
	Next    string         `json:"next_before_id,omitempty"`
}

func historyPage(body []byte, cursor string, limit int, ref string, before, after *int) (historyResult, error) {
	var entries []shared.Entry
	if err := json.Unmarshal(body, &entries); err != nil {
		return historyResult{}, err
	}
	lo, hi := 0, len(entries)
	if ref != "" {
		if cursor != "" {
			return historyResult{}, invalidShare("choose ref or before_id")
		}
		i := entryIndex(entries, ref)
		if i < 0 {
			return historyResult{}, shared.ErrUnavailable
		}
		left, right := 5, 5
		if before != nil {
			left = *before
		}
		if after != nil {
			right = *after
		}
		lo, hi = max(0, i-left), min(hi, i+1+right)
	} else {
		if before != nil || after != nil {
			return historyResult{}, invalidShare("before and after require ref")
		}
		if cursor != "" {
			hi = entryIndex(entries, cursor)
			if hi < 0 {
				return historyResult{}, shared.ErrUnavailable
			}
		}
		lo = max(0, hi-limit)
	}
	result := historyResult{Entries: entries[lo:hi]}
	for i := range result.Entries {
		e := &result.Entries[i]
		if len(e.Text) > 960 {
			e.Text = projection.Prefix(e.Text, 960) + "…"
		}
	}
	if lo > 0 {
		result.Next = entries[lo].ID
	}
	return result, nil
}
