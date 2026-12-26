// Package history folds closed Responses turns into extractive, reversible summaries.
package history

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"foldport/internal/archive"
	"foldport/internal/ompwire"
	"foldport/internal/promptstats"
	"foldport/internal/provider"
	"foldport/internal/toolresult"
)

// BlockKind stores a plain JSON array of complete original Responses items.
const BlockKind = "history_block"

type Policy struct {
	Author              string                    `json:"author,omitempty"`
	TriggerBytes        int                       `json:"trigger_bytes"`
	KeepRecent          int                       `json:"keep_recent"`
	BlockBytes          int                       `json:"block_bytes"`
	SummaryBytes        int                       `json:"summary_bytes"`
	MinSummaryChars     int                       `json:"min_summary_chars"`
	MaxSummaryChars     int                       `json:"max_summary_chars"`
	SummaryBudgetTokens int                       `json:"summary_budget_tokens,omitempty"`
	TokenTrigger        bool                      `json:"token_trigger,omitempty"`
	ReplayOfferNotices  bool                      `json:"replay_offer_notices,omitempty"`
	BatchApplySubmitted bool                      `json:"batch_apply_submitted,omitempty"`
	SummaryGapAudit     bool                      `json:"summary_gap_audit,omitempty"`
	GapAuditJudge       provider.Model            `json:"-"`
	QuietReceipts       bool                      `json:"-"` // enabled by the optional quiet_history plugin
	EarlyOffers         bool                      `json:"-"` // opt-in adaptive_history decision for this request
	ToolSavings         map[int]int               `json:"-"` // original input positions reserved by a later tool projection
	Memory              *ompwire.Memory           `json:"-"`
	BranchNote          string                    `json:"-"` // ordered native input index:digest pairs
	Learning            *ompwire.Learning         `json:"-"`
	MemoryItems         map[int]ompwire.NoteKinds `json:"-"`
	window              int
	cache               CacheEconomics
	nudges              *Nudges
	offerTrace          archive.FoldOfferTrace
	compactionBoundary  string
	gapAuditDeadline    time.Time
	ompAgentTurn        bool
	layer               summaryLayer
	SnapshotJournal     string `json:"-"`
	SnapshotDir         string `json:"-"`
	snapshot            *BranchSnapshot
	branch              ompwire.Branch
}

func DefaultPolicy() Policy {
	return Policy{TriggerBytes: 32768, KeepRecent: 2, BlockBytes: 4096, SummaryBytes: 768, MinSummaryChars: 50, MaxSummaryChars: 20000}
}

func (p Policy) WithOfferTrace(trace archive.FoldOfferTrace) Policy {
	p.offerTrace = trace
	return p
}

func (p Policy) WithCompactionBoundary(boundary string) Policy {
	p.compactionBoundary = boundary
	return p
}

// WithOMPAgentTurn marks a continuation started by the OMP harness.
func (p Policy) WithOMPAgentTurn() Policy {
	p.ompAgentTurn = true
	return p
}

func (p Policy) Validate() error {
	if p.Author != "" && p.Author != "model" {
		return errors.New("history author must be model or omitted")
	}
	if p.TokenTrigger && p.Author != "model" {
		return errors.New("token_trigger requires author=model")
	}
	if p.SummaryBudgetTokens < 0 || p.SummaryBudgetTokens > 0 && !p.TokenTrigger {
		return errors.New("summary_budget_tokens must be nonnegative and requires token_trigger when enabled")
	}
	if p.ReplayOfferNotices && !p.TokenTrigger {
		return errors.New("replay_offer_notices requires token_trigger")
	}
	if p.BatchApplySubmitted && !p.TokenTrigger {
		return errors.New("batch_apply_submitted requires token_trigger")
	}
	if p.TriggerBytes <= 0 || p.KeepRecent <= 0 || p.BlockBytes <= 0 || p.SummaryBytes <= 0 {
		return errors.New("history trigger_bytes, keep_recent, block_bytes and summary_bytes must be positive")
	}
	if p.Author == "model" && (p.MinSummaryChars < 1 || p.MaxSummaryChars < p.MinSummaryChars) {
		return errors.New("model-authored history requires 1 <= min_summary_chars <= max_summary_chars")
	}
	return nil
}

type block struct {
	first, past int // item indexes
}

// Project seals a run only at the first complete turn reaching BlockBytes.
// A short trailing run stays literal until it reaches that threshold, so later
// appends cannot change an already published block. Forks and edits recompute
// from the supplied items and never consult a prior request's positions.
func Project(ctx context.Context, store *archive.Store, session string, ttl time.Duration, body []byte, policy Policy) ([]byte, error) {
	return project(ctx, store, session, ttl, body, policy, nil)
}

// ProjectWithOffers also reports whether the forwarded turn has structured offers.
func ProjectWithOffers(ctx context.Context, store *archive.Store, session string, ttl time.Duration, body []byte, policy Policy) ([]byte, bool, error) {
	var offered bool
	out, err := project(ctx, store, session, ttl, body, policy, &offered)
	return out, offered, err
}

func project(ctx context.Context, store *archive.Store, session string, ttl time.Duration, body []byte, policy Policy, offered *bool) ([]byte, error) {
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if policy.Author == "model" {
		return projectAuthored(ctx, store, session, ttl, body, policy, offered)
	}
	if len(body) < policy.TriggerBytes {
		return body, nil
	}
	start, end, err := inputRange(body)
	if err != nil {
		return nil, err
	}
	if end == 0 {
		return body, nil
	}
	items, err := readItems(ctx, body, start, end, policy.SummaryBytes, policy.QuietReceipts)
	if err != nil {
		return nil, err
	}
	blocks := selectBlocks(items, policy)
	if len(blocks) == 0 {
		return body, nil
	}
	if store == nil {
		return nil, errors.New("history projection requires an archive")
	}
	originals := make([]archive.Original, len(blocks))
	for i, b := range blocks {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		span := body[items[b.first].start:items[b.past-1].end]
		var a strings.Builder
		a.Grow(2 + len(span))
		a.WriteByte('[')
		a.Write(span)
		a.WriteByte(']')
		originals[i] = archive.Original{Kind: BlockKind, Text: a.String()}
	}
	refs, err := store.PutBatch(ctx, session, originals, ttl)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	trace := promptstats.From(ctx)
	last := 0
	for i, b := range blocks {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		lo, hi := items[b.first].start, items[b.past-1].end
		msg := summaryMessage(refs[i], items[b.first:b.past], policy.SummaryBytes, hi-lo)
		if msg != nil {
			out.Write(body[last:lo])
			out.Write(msg)
			measureHistory(trace, body, items[b.first:b.past], msg)
			last = hi
		}
	}
	if last == 0 {
		return body, nil
	}
	out.Write(body[last:])
	return out.Bytes(), nil
}

func selectBlocks(items []item, p Policy) []block {
	var users []int
	started := false
	for i, it := range items {
		if !started && it.kind != "instruction" {
			// A delta beginning with an assistant, tool, or item reference
			// has no known start of history.
			if !it.user && it.kind != "summary" {
				return nil
			}
			started = true
		}
		if it.user {
			users = append(users, i)
		}
	}
	if len(users) <= p.KeepRecent {
		return nil
	}
	var blocks []block
	first, past := -1, -1
	for i, lo := range users[:len(users)-p.KeepRecent] {
		hi := users[i+1]
		for hi > lo && (items[hi-1].kind == "instruction" || items[hi-1].kind == "summary") {
			hi--
		}
		if !complete(items[lo:hi], p.QuietReceipts) {
			first = -1
			continue
		}
		if first < 0 || past != lo {
			first = lo
		}
		past = hi
		if items[hi-1].end-items[first].start >= p.BlockBytes {
			blocks = append(blocks, block{first: first, past: hi})
			first = -1
		}
	}
	return blocks
}

func complete(turn []item, quiet bool) bool {
	if len(turn) < 2 || turn[0].kind != "user" {
		return false
	}
	var calls map[string]bool // false = issued, true = answered
	pending := 0
	for _, it := range turn[1:] {
		if quiet && (it.kind == "call" || it.kind == "result") && (!it.paired || it.disposition == toolresult.Recovery) {
			return false
		}
		switch it.kind {
		case "assistant":
		case "call":
			if _, exists := calls[it.callID]; exists {
				return false
			}
			if calls == nil {
				calls = make(map[string]bool)
			}
			calls[it.callID] = false
			pending++
		case "result":
			if answered, issued := calls[it.callID]; !issued || answered {
				return false
			}
			calls[it.callID] = true
			pending--
		default:
			return false
		}
	}
	return pending == 0
}

// Expand returns original item values in wire order. Wrong-kind refs are
// indistinguishable from missing or expired refs in the selected session.
func Expand(ctx context.Context, store *archive.Store, session, ref string) ([]json.RawMessage, error) {
	if store == nil {
		return nil, errors.New("history expansion requires an archive")
	}
	e, err := store.Get(ctx, session, ref)
	if err != nil {
		return nil, err
	}
	if e.Kind != BlockKind {
		return nil, sql.ErrNoRows
	}
	var items []json.RawMessage
	if err := json.Unmarshal([]byte(e.Text), &items); err != nil {
		return nil, err
	}
	return items, nil
}
