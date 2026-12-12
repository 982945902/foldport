package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"foldport/internal/native"
)

// ModelSpec accepts a named model or the legacy explicit Chat Completions settings.
type ModelSpec struct {
	Ref       string `json:"model_ref,omitempty"`
	URL       string `json:"url,omitempty"`
	Model     string `json:"model,omitempty"`
	APIKeyEnv string `json:"api_key_env,omitempty"`
}

func (s ModelSpec) ResolveChat(c *Catalog, allowQuery bool) (Model, error) {
	if s.Ref != "" {
		if s.URL != "" || s.Model != "" || s.APIKeyEnv != "" {
			return Model{}, errors.New("model_ref cannot be combined with url, model or api_key_env")
		}
		return c.Model(s.Ref, Chat)
	}
	if _, err := parseURL(s.URL, allowQuery); err != nil {
		return Model{}, fmt.Errorf("model URL: %w", err)
	}
	if strings.TrimSpace(s.Model) == "" {
		return Model{}, errors.New("model is required")
	}
	return Model{Provider: "inline", ID: s.Model, protocol: Chat, endpoint: endpoint{address: s.URL}, legacyKeyEnv: s.APIKeyEnv}, nil
}

// Model is a connection and model ID resolved during profile assembly.
type Model struct {
	Provider     string
	ID           string
	protocol     Protocol
	endpoint     endpoint
	legacyKeyEnv string
}

// WithCredentials captures inline credentials at the call site's existing
// lifecycle boundary. Named models already hold the generation's snapshot.
func (m Model) WithCredentials() (Model, error) {
	if m.legacyKeyEnv != "" {
		m.endpoint.bearer, m.endpoint.err = envKey(m.legacyKeyEnv)
		m.legacyKeyEnv = ""
	}
	return m, m.endpoint.err
}

// Transport shares idle model connections across protocols and generations.
var Transport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = 128
	return t
}()

var client = &http.Client{Transport: Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (m Model) PostJSON(ctx context.Context, payload any, maxReply int64, out any) error {
	if m.endpoint.err != nil {
		return m.endpoint.err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode model request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.endpoint.address, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid model request URL")
	}
	req.Header.Set("Content-Type", "application/json")
	if m.endpoint.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+m.endpoint.bearer)
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("model request transport failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("model HTTP status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
	if err != nil {
		return fmt.Errorf("read model response: %w", err)
	}
	if int64(len(data)) > maxReply {
		return fmt.Errorf("model response exceeds %d bytes", maxReply)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return errors.New("invalid model response JSON")
	}
	return nil
}

func (m Model) Log(ctx context.Context, operation, result string, elapsed time.Duration) {
	slog.InfoContext(ctx, "foldport provider call", "operation", operation, "provider", m.Provider, "model", m.ID, "result", result, "elapsed", elapsed)
	native.Provider(ctx, operation, result, m.Provider, m.ID, elapsed)
}

type relayModelKey struct{}

func WithRelayModel(ctx context.Context, model string) context.Context {
	return context.WithValue(ctx, relayModelKey{}, model)
}

func RelayModel(ctx context.Context) string {
	model, _ := ctx.Value(relayModelKey{}).(string)
	return model
}
