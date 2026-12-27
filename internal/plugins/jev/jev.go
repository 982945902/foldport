// Package jev mounts the native first-view policy as composable turn kernels.
package jev

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"strconv"
	"sync"

	"foldport/internal/frame"
	firstview "foldport/internal/jev"
	"foldport/internal/ompwire"
	"foldport/internal/pluginrt"
	"foldport/internal/provider"
	"foldport/internal/scoped"
	"foldport/internal/toolresult"
	"foldport/internal/workflow"
)

var Plugin = pluginrt.Plugin{
	ID: "jev", API: pluginrt.APIVersion,
	Requires: []string{scoped.Service, "archive.retrieve", "tools.mcp"}, Optional: []string{toolresult.TrimService, adaptiveService}, Provides: []string{"jev.native", firstview.ShakeJournalService}, Setup: setup,
}

type policy struct {
	archive  *scoped.Archive
	policy   firstview.Policy
	adaptive bool
	shake    *ompwire.RecentSessions[shakeState]
	journal  *ShakeJournal
}

type ShakeJournal func(*pluginrt.Call, ompwire.Branch, ompwire.Branch) firstview.ShakeAttestation

type shakeState struct {
	branch ompwire.Branch
	replay firstview.ShakeReplay
}

func setup(h pluginrt.Host, raw json.RawMessage) error {
	cfg := struct {
		firstview.Policy
		ModelRef string `json:"model_ref,omitempty"`
	}{Policy: firstview.DefaultPolicy()}
	if err := pluginrt.Decode(raw, &cfg); err != nil {
		return err
	}
	p := cfg.Policy
	if err := p.Validate(); err != nil {
		return err
	}
	a, err := scoped.Resolve(h)
	if err != nil {
		return err
	}
	p.Trim, _ = h.Service(toolresult.TrimService).(toolresult.Trimmer)
	if cfg.ModelRef != "" {
		p.Judge, err = h.Providers().Model(cfg.ModelRef, provider.SystemOne)
		if err != nil {
			return err
		}
	}
	journal := new(ShakeJournal)
	if err := h.Provide(firstview.ShakeJournalService, journal); err != nil {
		return err
	}
	j := policy{archive: a, policy: p, adaptive: h.Service(adaptiveService) != nil, shake: new(ompwire.RecentSessions[shakeState]), journal: journal}
	if err := h.Provide("jev.native", p.Judge); err != nil {
		return err
	}
	if err := h.Kernel(pluginrt.Kernel{
		Name: "jev.prepare", Description: "Verify native ownership and commit this conversation's first-view decisions.",
		WritesTurn: true, Run: j.prepare,
	}); err != nil {
		return err
	}
	if err := h.Kernel(pluginrt.Kernel{
		Name: "jev.render", Description: "Render verified pointers for surviving first-view exchanges.",
		WritesTurn: true, Run: render,
	}); err != nil {
		return err
	}
	return h.Graph("jev.first_view", pluginrt.Graph{
		Nodes: workflow.Graph{
			{ID: "prepare", Op: "jev.prepare"},
			{ID: "render", Op: "jev.render", Needs: []string{"prepare"}, When: &workflow.Condition{Node: "prepare", Field: "armed"}},
		}, Output: "prepare",
	})
}

// A gate spans prepare through render and recovery, including any intervening
// projections. A reload shares the same gate with its predecessor until Finish.
var activeTurns = struct {
	sync.Mutex
	byOwner map[owner]*turnGate
}{byOwner: make(map[owner]*turnGate)}

type owner struct{ group, session string }
type turnGate struct {
	slot  chan struct{}
	users int
}

func enterTurn(ctx context.Context, id owner) (func(), error) {
	activeTurns.Lock()
	g := activeTurns.byOwner[id]
	if g == nil {
		g = &turnGate{slot: make(chan struct{}, 1)}
		activeTurns.byOwner[id] = g
	}
	g.users++
	activeTurns.Unlock()
	drop := func() {
		activeTurns.Lock()
		g.users--
		if g.users == 0 {
			delete(activeTurns.byOwner, id)
		}
		activeTurns.Unlock()
	}
	select {
	case g.slot <- struct{}{}:
		return func() { <-g.slot; drop() }, nil
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	}
}

type decision struct {
	Owned bool `json:"owned"`
	Armed bool `json:"armed"`
}

type viewKey struct{}

type prepared struct {
	decision decision
	views    firstview.Views
	shake    *shakeState
	branch   ompwire.Branch
}

func (j policy) prepare(ctx context.Context, c *pluginrt.Call, _ json.RawMessage, _ workflow.Inputs) (json.RawMessage, error) {
	f, err := frame.From(c)
	if err != nil {
		return nil, err
	}
	if previous, ok := c.Get(viewKey{}).(prepared); ok {
		return json.Marshal(previous.decision)
	}
	host := ompwire.From(c)
	d := decision{Owned: host.Owns(c.Header, c.Session)}
	if !d.Owned {
		f.Header.Set("X-Foldport-Jev", "bypass")
		return json.Marshal(d)
	}
	store, err := j.archive.Store(c)
	if err != nil {
		return nil, err
	}
	leave, err := enterTurn(ctx, owner{c.Group, c.Session})
	if err != nil {
		return nil, err
	}
	f.OnDone(leave)
	policy := j.policy
	policy.Memory = f.Memory
	if j.adaptive && adaptiveOwner(c) {
		policy.Feedback = new(firstview.RetrievalFeedback)
	}
	optedIn := host.OptedIn(c.Header)
	branch, valid := ompwire.HandoffBranch(c.Header, c.Session)
	var shake *shakeState
	if *j.journal != nil && ompwire.MainRequest(c.Header) {
		shake = j.shake.Get(c.Group, c.Session)
		if optedIn && valid && branch.Lineage != "" {
			policy.Shake = &shake.replay
			if shake.replay.HasPointers() && bytes.Contains(f.Original, []byte("[shaken ~")) {
				shake.replay.Attest = (*j.journal)(c, branch, shake.branch)
			}
		} else {
			*shake = shakeState{}
			shake = nil
		}
	}
	views, prepareErr := firstview.Prepare(ctx, store, c.Session, j.archive.TTL, f.Original, policy, optedIn)
	if shake != nil {
		shake.replay.Attest = nil
	}
	d.Armed = views.Armed()
	f.Recover = func(ctx context.Context, cause error) bool {
		if ctx.Err() != nil {
			return false
		}
		if shake != nil {
			*shake = shakeState{}
		}
		f.Body = f.Original
		f.Header.Del("X-Foldport-Plan")
		f.Header.Del("X-Foldport-Nodes")
		f.Header.Del("X-Foldport-Jev-Refs")
		if prepareErr == nil && !d.Armed {
			log.Printf("history projection unavailable in group %s: %v", c.Group, cause)
			f.Header.Set("X-Foldport-Jev", "bypass")
			return true
		}
		log.Printf("Jev projection unavailable in group %s: %v; forwarding originals", c.Group, cause)
		if _, err := firstview.Prepare(ctx, store, c.Session, j.archive.TTL, f.Original, j.policy, false); err != nil {
			log.Printf("Jev full-view pin unavailable in group %s: %v", c.Group, err)
		}
		f.Header.Set("X-Foldport-Jev", "unconfirmed")
		return true
	}
	if prepareErr != nil {
		return nil, prepareErr
	}
	f.PreserveTools = d.Armed
	f.ToolSavings = views.ToolSavings
	if d.Armed && policy.Feedback != nil {
		applyFeedback(f, policy.Feedback)
	}
	if !d.Armed {
		if shake != nil {
			*shake = shakeState{}
		}
		f.Header.Set("X-Foldport-Jev", "bypass")
	}
	c.Set(viewKey{}, prepared{d, views, shake, branch})
	return json.Marshal(d)
}

func render(ctx context.Context, c *pluginrt.Call, _ json.RawMessage, _ workflow.Inputs) (json.RawMessage, error) {
	f, err := frame.From(c)
	if err != nil {
		return nil, err
	}
	p, ok := c.Get(viewKey{}).(prepared)
	if !ok || !p.decision.Armed {
		return nil, errors.New("jev.render requires an armed jev.prepare")
	}
	body, count, err := p.views.Render(ctx, f.Body)
	if err != nil {
		return nil, err
	}
	f.Body = body
	if p.shake != nil {
		p.shake.branch = p.branch
	}
	state := "inline"
	if count > 0 {
		state = "stored"
	}
	f.Header.Set("X-Foldport-Jev", state)
	f.Header.Set("X-Foldport-Jev-Refs", strconv.Itoa(count))
	return json.Marshal(p.decision)
}
