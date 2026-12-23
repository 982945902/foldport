package external

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"unicode/utf8"

	"foldport/internal/pluginrt"
	"foldport/internal/workflow"
)

type identity struct {
	API int    `json:"api"`
	ID  string `json:"id"`
}

type scope struct {
	Profile string `json:"profile"`
	Group   string `json:"group"`
	Session string `json:"session,omitempty"`
}

type invocation struct {
	Kernel string          `json:"kernel"`
	Args   json.RawMessage `json:"args"`
	Inputs workflow.Inputs `json:"inputs"`
	Scope  scope           `json:"scope"`
}

func (m manifest) setup(h pluginrt.Host, cfg json.RawMessage, dir string) error {
	var options map[string]json.RawMessage
	if err := pluginrt.Decode(cfg, &options); err != nil || options == nil {
		return errors.New("external plugin config must be a JSON object")
	}
	c, err := start(dir, m)
	if err != nil {
		return err
	}
	id := identity{API: m.API, ID: m.ID}
	ctx, cancel := context.WithTimeout(context.Background(), controlTimeout)
	defer cancel()
	raw, err := c.call(ctx, "initialize", id)
	if err == nil {
		var reply identity
		if pluginrt.Decode(raw, &reply) != nil || reply != id {
			err = fmt.Errorf("initialize must confirm plugin %q API %d", m.ID, m.API)
		}
	}
	if err == nil {
		err = c.acknowledge(ctx, "activate", cfg)
	}
	if err != nil {
		c.stop(err)
		<-c.waited
		return err
	}
	// Once activated the generation owns the process, including rollback if
	// any subsequent registration or compilation of this profile fails.
	h.OnDispose(c.dispose)
	for _, k := range m.Kernels {
		kernel := pluginrt.Kernel{Name: k.Name, Description: k.Description,
			Run: func(ctx context.Context, call *pluginrt.Call, args json.RawMessage, inputs workflow.Inputs) (json.RawMessage, error) {
				if call == nil {
					return nil, errors.New("external kernel requires an invocation scope")
				}
				if inputs == nil {
					inputs = workflow.Inputs{}
				}
				ctx, cancel := context.WithTimeout(ctx, invokeTimeout)
				defer cancel()
				return c.call(ctx, "invoke", invocation{
					Kernel: k.Name, Args: args, Inputs: inputs,
					Scope: scope{Profile: call.Profile, Group: call.Group, Session: call.Session},
				})
			},
		}
		if err := h.Kernel(kernel); err != nil {
			return err
		}
	}
	for _, g := range m.Graphs {
		if err := h.Graph(g.Name, g.Graph); err != nil {
			return err
		}
	}
	for _, t := range m.Tools {
		if err := h.Tool(pluginrt.Tool{
			Name: t.Name, Description: t.Description, InputSchema: t.InputSchema, Target: t.Target, Approval: t.Approval,
		}); err != nil {
			return err
		}
	}
	for _, e := range m.Endpoints {
		if err := h.Endpoint(e.Name, jsonEndpoint(e.Target)); err != nil {
			return err
		}
	}
	for _, kind := range m.Events {
		if err := h.Observe(kind, func(ctx context.Context, event pluginrt.Event) {
			ctx, cancel := context.WithTimeout(ctx, controlTimeout)
			defer cancel()
			// Whitelist the wire fields even if the native event type grows.
			params := struct {
				Kind    string `json:"kind"`
				Profile string `json:"profile"`
				Group   string `json:"group,omitempty"`
				Session string `json:"session,omitempty"`
			}{event.Kind, event.Profile, event.Group, event.Session}
			if err := c.acknowledge(ctx, "event", params); err != nil && ctx.Err() != context.Canceled {
				log.Printf("external plugin %s failed to acknowledge %s", m.ID, kind)
			}
		}); err != nil {
			return err
		}
	}
	return nil
}

func jsonEndpoint(defaultTarget string) func(pluginrt.Route) (http.Handler, error) {
	return func(route pluginrt.Route) (http.Handler, error) {
		target := defaultTarget
		if route.Workflow != "" {
			target = route.Workflow
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", http.MethodPost)
				http.Error(w, "expected POST", http.StatusMethodNotAllowed)
				return
			}
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, frameLimit))
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, "argument exceeds 16 MiB", http.StatusRequestEntityTooLarge)
				return
			}
			if err != nil || !utf8.Valid(body) || !json.Valid(body) {
				http.Error(w, "expected one UTF-8 JSON argument", http.StatusBadRequest)
				return
			}
			result, err := route.Profile.Invoke(r.Context(), pluginrt.FromContext(r.Context()), target, body, nil)
			if err != nil {
				status := http.StatusBadGateway
				var he *pluginrt.HTTPError
				if errors.As(err, &he) {
					status = he.Status
				} else if errors.Is(err, context.DeadlineExceeded) {
					status = http.StatusGatewayTimeout
				}
				http.Error(w, err.Error(), status)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(result)
		}), nil
	}
}
