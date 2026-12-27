// Package history mounts history projection and model-authored compression.
package history

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sync/atomic"
	"time"

	"foldport/internal/archive"
	"foldport/internal/frame"
	folds "foldport/internal/history"
	firstview "foldport/internal/jev"
	"foldport/internal/ompwire"
	"foldport/internal/pluginrt"
	jevplugin "foldport/internal/plugins/jev"
	"foldport/internal/provider"
	"foldport/internal/scoped"
	"foldport/internal/toolresult"
	"foldport/internal/workflow"
)

var Plugin = pluginrt.Plugin{
	ID: "history", API: pluginrt.APIVersion, Requires: []string{scoped.Service},
	Optional: []string{"archive.expand", "archive.retrieve", "jev.native", firstview.ShakeJournalService, toolresult.QuietService}, Setup: setup,
}

func setup(h pluginrt.Host, raw json.RawMessage) error {
	cfg := struct {
		folds.Policy
		priceConfig
		Summarizer       *folds.SummarizerConfig `json:"summarizer,omitempty"`
		GapAuditModelRef string                  `json:"summary_gap_audit_model_ref,omitempty"`
		CacheReviewRef   string                  `json:"cache_review_model_ref,omitempty"`
		Snapshot         *struct {
			Journal     string `json:"journal"`
			SessionsDir string `json:"sessions_dir"`
		} `json:"omp_snapshot,omitempty"`
	}{Policy: folds.DefaultPolicy()}
	if err := pluginrt.Decode(raw, &cfg); err != nil {
		return err
	}
	p := cfg.Policy
	p.QuietReceipts = h.Service(toolresult.QuietService) != nil
	if err := p.Validate(); err != nil {
		return err
	}
	var snapshots ompwire.RecentSessions[folds.BranchSnapshot]
	var cacheSamples ompwire.RecentSessions[cacheObservation]
	prices, err := newCachePrices(cfg.priceConfig)
	if err != nil {
		return err
	}
	if cfg.Snapshot != nil {
		if (cfg.Snapshot.Journal == "") == (cfg.Snapshot.SessionsDir == "") {
			return errors.New("omp_snapshot requires exactly one of journal or sessions_dir")
		}
		if !p.TokenTrigger || p.BatchApplySubmitted || p.Author != "model" {
			return errors.New("omp_snapshot requires token_trigger and immediate submission")
		}
		if journal, ok := h.Service(firstview.ShakeJournalService).(*jevplugin.ShakeJournal); ok {
			*journal = func(c *pluginrt.Call, branch, previous ompwire.Branch) firstview.ShakeAttestation {
				return snapshots.Get(c.Group, c.Session).ShakeAttestation(c.Session, cfg.Snapshot.Journal, cfg.Snapshot.SessionsDir, branch, previous)
			}
		}
	}
	a, err := scoped.Resolve(h)
	if err != nil {
		return err
	}
	if cfg.GapAuditModelRef != "" {
		if !p.SummaryGapAudit {
			return errors.New("summary_gap_audit_model_ref requires summary_gap_audit")
		}
		p.GapAuditJudge, err = h.Providers().Model(cfg.GapAuditModelRef, provider.SystemOne)
		if err != nil {
			return err
		}
	} else if p.SummaryGapAudit {
		p.GapAuditJudge, _ = h.Service("jev.native").(provider.Model)
	}
	var reviewer provider.Model
	var reviewRetryAt atomic.Int64
	if cfg.CacheReviewRef != "" {
		reviewer, err = h.Providers().Model(cfg.CacheReviewRef, provider.SystemOne)
		if err != nil {
			return err
		}
	}
	var summarizer *folds.Summarizer
	var nudges folds.Nudges
	canRecover := h.Service("archive.expand") != nil || h.Service("archive.retrieve") != nil
	if p.SummaryBudgetTokens > 0 && h.Service("archive.retrieve") == nil {
		return errors.New("summary_budget_tokens requires archive retrieval")
	}
	if cfg.Summarizer != nil {
		if p.BatchApplySubmitted {
			return errors.New("batch_apply_submitted is only available for submitted summaries")
		}
		if p.ReplayOfferNotices && !cfg.Summarizer.FallbackAfterOffer {
			return errors.New("replay_offer_notices is only available for submitted summaries")
		}
		if p.Author != "model" || !canRecover {
			return errors.New("independent history summarization requires author=model and archive recovery")
		}
		summarizer, err = folds.NewSummarizer(*cfg.Summarizer, p, h.Providers())
		if err != nil {
			return err
		}
		h.OnDispose(summarizer.Close)
	}
	if p.Author == "model" && p.TokenTrigger {
		h.OnDispose(prices.watch())
	}
	err = h.Kernel(pluginrt.Kernel{
		Name: "history.project", Description: "Project recoverable history folds into the current Responses turn.", WritesTurn: true,
		Run: func(ctx context.Context, c *pluginrt.Call, _ json.RawMessage, _ workflow.Inputs) (json.RawMessage, error) {
			f, err := frame.From(c)
			if err != nil {
				return nil, err
			}
			store, err := a.Store(c)
			if err != nil {
				return nil, err
			}
			window := f.ContextTokens
			if f.HistoryBudget > 0 && (window <= 0 || f.HistoryBudget < window) {
				window = f.HistoryBudget
			}
			policy := p.WithWindow(window, &nudges).WithOfferTrace(archive.FoldOfferTrace{RequestID: c.RequestID, Profile: c.Profile, Group: c.Group})
			policy.Memory = f.Memory
			original := len(f.Body) > 0 && len(f.Body) == len(f.Original) && &f.Body[0] == &f.Original[0]
			if original {
				policy.ToolSavings = f.ToolSavings
				policy.MemoryItems = f.MemoryItems
				policy.EarlyOffers = f.EarlyOffers
			}
			if p.Author == "model" {
				branch, valid := ompwire.HandoffBranch(c.Header, c.Session)
				if p.TokenTrigger && valid && branch.Lineage != "" && ompwire.MainRequest(c.Header) &&
					ompwire.From(c).Owns(c.Header, c.Session) && ompwire.From(c).OptedIn(c.Header) {
					var model string
					ompwire.Children(bytes.TrimSpace(f.Body), '{', func(key string, _ int, raw []byte) {
						if key == "model" {
							_ = json.Unmarshal(raw, &model)
						}
					})
					if model != "" {
						observation := cacheSamples.Get(c.Group, c.Session)
						scope := cacheScope{model, branch.Lineage, branch.Boundary}
						incoming := inspectCachePrompt(f.Original)
						usage := cacheUsage{started: time.Now(), incoming: incoming.fingerprint(), transport: cacheTransport(c.Header)}
						cost := observation.begin(scope, &usage, incoming, prices.resolve(model))
						cost.Reviewer = reviewer
						cost.ReviewRetryAt = &reviewRetryAt
						policy = policy.WithCacheEconomics(cost)
						f.OnProviderUsage = func(sentModel string, input, cached *int64, historySaved int) {
							if sentModel != model {
								return
							}
							usage.finished, usage.historySaved = time.Now(), historySaved
							usage.historyTool = f.HistoryOffers || f.StableHistoryTool
							if input != nil && cached != nil {
								usage.input, usage.cached = *input, *cached
							}
							observation.observe(scope, usage, inspectCachePrompt(f.Body))
						}
					}
				}
				if cfg.Snapshot != nil && valid && original && branch.Lineage != "" && ompwire.From(c).OptedIn(c.Header) &&
					ompwire.MainRequest(c.Header) && ompwire.From(c).Owns(c.Header, c.Session) {
					snapshot := snapshots.Get(c.Group, c.Session)
					policy = policy.WithBranchSnapshot(snapshot, branch)
					policy.SnapshotJournal = cfg.Snapshot.Journal
					policy.SnapshotDir = cfg.Snapshot.SessionsDir
				}
				if valid && branch.Lineage != "" && original && f.Memory != nil {
					if values := c.Header.Values(ompwire.BranchNoteHeader); len(values) == 1 {
						policy.BranchNote = values[0]
					}
				}
				if valid && summarizer != nil && original {
					policy.Learning = ompwire.From(c).LearningFor(c.Header, c.Session, branch)
				}
				if p.ReplayOfferNotices || summarizer != nil {
					policy = policy.WithCompactionBoundary(branch.Boundary)
				}
				turn := c.Header.Values("X-Foldport-Omp-Agent-Turn")
				if valid && len(turn) == 1 && turn[0] == "1" && ompwire.From(c).Owns(c.Header, c.Session) {
					policy = policy.WithOMPAgentTurn()
				}
			}
			f.StableHistoryTool = p.ReplayOfferNotices
			var body []byte
			var started bool
			if summarizer == nil {
				body, f.HistoryOffers, err = folds.ProjectWithOffers(ctx, store, c.Session, a.TTL, f.Body, policy)
			} else {
				body, started, err = summarizer.Project(ctx, store, c.Session, a.TTL, f.Body, policy)
			}
			if err != nil {
				log.Printf("history projection in group %s: %v", c.Group, err)
				return nil, pluginrt.Errorf(http.StatusServiceUnavailable, "archive commit failed")
			}
			if started {
				f.Header.Set(frame.SummaryStatusHeader, "started")
			}
			policy.Learning.WriteHeader(f.Header)
			f.Body = body
			return json.RawMessage(`{}`), nil
		},
	})
	if err != nil || p.Author != "model" || !canRecover || (cfg.Summarizer != nil && !cfg.Summarizer.FallbackAfterOffer) {
		return err
	}
	if err := h.Kernel(pluginrt.Kernel{
		Name: "history.compress", Description: "Commit summaries of offered history ranges in this conversation.",
		Run: func(ctx context.Context, c *pluginrt.Call, args json.RawMessage, _ workflow.Inputs) (json.RawMessage, error) {
			var input struct {
				Content string `json:"content"`
			}
			if err := pluginrt.Decode(args, &input); err != nil {
				return nil, err
			}
			store, err := a.Store(c)
			if err != nil {
				return nil, err
			}
			refs, err := folds.Compress(ctx, store, c.Session, a.TTL, p, input.Content)
			if err != nil {
				return nil, err
			}
			if p.TokenTrigger && len(refs) > 0 {
				nudges.Reset(store, c.Session)
			}
			return json.Marshal(struct {
				Refs []string `json:"refs"`
			}{refs})
		},
	}); err != nil {
		return err
	}
	if err := h.Tool(pluginrt.Tool{
		Approval: "write",
		Name:     "compress", Description: "Commit summaries of current Foldport history offers. Copy the full hashed start and end refs from the same current offer. Call only when this request includes an offer. If a failure returns a Foldport ticket number, use it to track the problem and wait for a fresh offer before retrying.",
		Target: "history.compress", InputSchema: json.RawMessage(`{"type":"object","properties":{"content":{"type":"string","minLength":1}},"required":["content"],"additionalProperties":false}`),
	}); err != nil {
		return err
	}
	// Only structured offers in assisted profiles get the short publication
	// window. Legacy compress and explicit manual-only batching stay separate.
	submit := p
	if cfg.Summarizer != nil && cfg.Summarizer.FallbackAfterOffer && a.TTL == 0 {
		submit.BatchApplySubmitted = true
	}
	return registerSummaryTool(h, a, submit, &nudges)
}
