package tooltrim

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"foldport/internal/provider"
	"foldport/internal/toolresult"
)

func TestTrimKeepHealth(t *testing.T) {
	old := slog.Default()
	defer slog.SetDefault(old)
	for _, tc := range []struct{ body, want string }{{`{"results":[]}`, "inline"}, {`{"results":null}`, "inline_fallback"}, {`{}`, "inline_fallback"}, {`not json`, "inline_fallback"}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"role": "assistant", "content": tc.body}}}})
		}))
		defer srv.Close()
		m, err := (provider.ModelSpec{Model: "trim", URL: srv.URL}).ResolveChat(nil, false)
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
		kept := trim(context.Background(), m, time.Second, "inspect", []toolresult.TrimInput{{Tool: "read", Text: strings.Repeat("important long output to keep unchanged\n", 30)}})
		if len(kept) != 0 || !strings.Contains(buf.String(), `"result":"`+tc.want+`"`) {
			t.Fatalf("%s: %s", tc.body, buf.String())
		}
	}
}
