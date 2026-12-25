package sink

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/SmrutAI/databridge/internal/core"
)

// smriteaMemoriesPath is the SDK endpoint that Client.AddConversation posts to.
const smriteaMemoriesPath = "/api/v1/sdk/memories"

// wantSpeakerActorID and wantSpeakerActorType pin the fixed speaker the sink writes as.
const (
	wantSpeakerActorID   = "codewatch"
	wantSpeakerActorType = "system"
)

// Response bodies the fake server answers with.
const (
	queuedHandleBody     = `{"job_id":"job_abc123","status":"queued"}`
	processingHandleBody = `{"job_id":"job_def456","status":"processing"}`
	legacyResultBody     = `{"document":{"document_id":"doc_1"}}`
	handleWithoutIDBody  = `{"status":"queued"}`
	rejectionBody        = `{"code":"BAD_REQUEST","message":"rejected"}`
)

// fakeDocumentsServer is a loopback HTTP server that records every request body
// sent to the memories endpoint and answers with a fixed status and body.
type fakeDocumentsServer struct {
	mu       sync.Mutex
	status   int
	body     string
	paths    []string
	requests []map[string]any
}

func newFakeDocumentsServer(t *testing.T, status int, body string) *fakeDocumentsServer {
	t.Helper()

	fake := &fakeDocumentsServer{status: status, body: body}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body failed", http.StatusInternalServerError)
			return
		}
		var reqBody map[string]any
		if err := json.Unmarshal(raw, &reqBody); err != nil {
			http.Error(w, "body is not json", http.StatusBadRequest)
			return
		}

		fake.mu.Lock()
		fake.paths = append(fake.paths, r.URL.Path)
		fake.requests = append(fake.requests, reqBody)
		fake.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(fake.status)
		if _, writeErr := w.Write([]byte(fake.body)); writeErr != nil {
			t.Errorf("fake server failed to write response: %v", writeErr)
		}
	}))
	t.Cleanup(srv.Close)

	t.Setenv("SMRITEA_API_KEY", "test-key")
	t.Setenv("SMRITEA_APP_ID", "app_test")
	t.Setenv("SMRITEA_BASE_URL", srv.URL)
	return fake
}

func (f *fakeDocumentsServer) snapshot() ([]string, []map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.paths...), append([]map[string]any(nil), f.requests...)
}

// TestSmriteaSink_Write checks the request the sink sends and that it accepts only a
// 202 job handle: success, rejection and malformed bodies are all asserted exactly.
func TestSmriteaSink_Write(t *testing.T) {
	upsertRecord := &core.Record{
		ID:          "rec-1",
		SourceID:    "ws-1",
		Path:        "pkg/auth/login.go",
		Symbol:      "Login",
		SymbolType:  "func",
		Language:    "go",
		Content:     "func Login() {}",
		ContentHash: "abc123",
		Action:      core.ActionUpsert,
	}

	tests := []struct {
		name            string
		record          *core.Record
		serverStatus    int
		serverBody      string
		wantRequests    int
		wantErr         bool
		wantErrContains string
	}{
		{
			name:         "upsert posts one request and accepts a queued job handle",
			record:       upsertRecord,
			serverStatus: http.StatusAccepted,
			serverBody:   queuedHandleBody,
			wantRequests: 1,
		},
		{
			name:         "a processing job handle is accepted",
			record:       upsertRecord,
			serverStatus: http.StatusAccepted,
			serverBody:   processingHandleBody,
			wantRequests: 1,
		},
		{
			name:         "empty action is treated as upsert",
			record:       &core.Record{SourceID: "ws-1", Path: "a.go", Content: "x", Action: ""},
			serverStatus: http.StatusAccepted,
			serverBody:   queuedHandleBody,
			wantRequests: 1,
		},
		{
			name:         "delete action sends nothing",
			record:       &core.Record{SourceID: "ws-1", Path: "a.go", Action: core.ActionDelete},
			serverStatus: http.StatusAccepted,
			serverBody:   queuedHandleBody,
			wantRequests: 0,
		},
		{
			name:            "server rejection is wrapped with path and symbol",
			record:          upsertRecord,
			serverStatus:    http.StatusBadRequest,
			serverBody:      rejectionBody,
			wantRequests:    1,
			wantErr:         true,
			wantErrContains: "pkg/auth/login.go#Login",
		},
		{
			name:            "legacy synchronous result body is rejected as a malformed handle",
			record:          upsertRecord,
			serverStatus:    http.StatusOK,
			serverBody:      legacyResultBody,
			wantRequests:    1,
			wantErr:         true,
			wantErrContains: "pkg/auth/login.go#Login",
		},
		{
			name:            "accepted response without a job id is rejected",
			record:          upsertRecord,
			serverStatus:    http.StatusAccepted,
			serverBody:      handleWithoutIDBody,
			wantRequests:    1,
			wantErr:         true,
			wantErrContains: "pkg/auth/login.go#Login",
		},
	}

	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			fake := newFakeDocumentsServer(t, tt.serverStatus, tt.serverBody)
			sink, err := NewSmriteaSink()
			if err != nil {
				t.Fatalf("NewSmriteaSink() unexpected error: %v", err)
			}

			err = sink.Write(context.Background(), tt.record)

			if tt.wantErr {
				if err == nil {
					t.Fatalf("Write() error = nil, want error containing %q", tt.wantErrContains)
				}
				if !strings.Contains(err.Error(), tt.wantErrContains) {
					t.Errorf("Write() error = %q, want it to contain %q", err.Error(), tt.wantErrContains)
				}
			} else if err != nil {
				t.Fatalf("Write() unexpected error: %v", err)
			}

			paths, bodies := fake.snapshot()
			if got := len(bodies); got != tt.wantRequests {
				t.Fatalf("memories requests = %d, want %d", got, tt.wantRequests)
			}
			for i := range paths {
				if paths[i] != smriteaMemoriesPath {
					t.Errorf("request %d path = %q, want %q", i, paths[i], smriteaMemoriesPath)
				}
			}
			if tt.wantRequests == 0 {
				return
			}

			body := bodies[0]
			if _, hasScope := body["scope"]; hasScope {
				t.Errorf("body carries scope %v, want none: no document identifier is derived from the record", body["scope"])
			}
			messages, ok := body["messages"].([]any)
			if !ok {
				t.Fatalf("body messages = %v (%T), want array", body["messages"], body["messages"])
			}
			if got := len(messages); got != 1 {
				t.Fatalf("body messages length = %d, want exactly 1", got)
			}
			msg, ok := messages[0].(map[string]any)
			if !ok {
				t.Fatalf("messages[0] = %v (%T), want object", messages[0], messages[0])
			}
			if got := msg["actor_id"]; got != wantSpeakerActorID {
				t.Errorf("messages[0].actor_id = %v, want %q", got, wantSpeakerActorID)
			}
			if got := msg["actor_type"]; got != wantSpeakerActorType {
				t.Errorf("messages[0].actor_type = %v, want %q", got, wantSpeakerActorType)
			}
			if got := msg["content"]; got != tt.record.Content {
				t.Errorf("messages[0].content = %v, want %q", got, tt.record.Content)
			}

			wantMeta := map[string]any{
				"workspace_id": tt.record.SourceID,
				"file_path":    tt.record.Path,
				"symbol":       tt.record.Symbol,
				"symbol_type":  tt.record.SymbolType,
				"language":     tt.record.Language,
				"content_hash": tt.record.ContentHash,
				"source":       "codewatch",
			}
			meta, ok := body["metadata"].(map[string]any)
			if !ok {
				t.Fatalf("body metadata = %v (%T), want object", body["metadata"], body["metadata"])
			}
			for key, want := range wantMeta {
				if got := meta[key]; got != want {
					t.Errorf("metadata[%q] = %v, want %v", key, got, want)
				}
			}
		})
	}
}

func TestNewSmriteaSink_RequiredEnv(t *testing.T) {
	tests := []struct {
		name    string
		apiKey  string
		appID   string
		wantErr bool
	}{
		{name: "both set", apiKey: "k", appID: "app", wantErr: false},
		{name: "missing api key", apiKey: "", appID: "app", wantErr: true},
		{name: "missing app id", apiKey: "k", appID: "", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("SMRITEA_API_KEY", tt.apiKey)
			t.Setenv("SMRITEA_APP_ID", tt.appID)
			t.Setenv("SMRITEA_BASE_URL", "")

			sink, err := NewSmriteaSink()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("NewSmriteaSink() error = nil, want error")
				}
				if sink != nil {
					t.Errorf("NewSmriteaSink() sink = %v, want nil on error", sink)
				}
				return
			}
			if err != nil {
				t.Fatalf("NewSmriteaSink() unexpected error: %v", err)
			}
			if sink == nil {
				t.Errorf("NewSmriteaSink() sink = nil, want non-nil")
			}
		})
	}
}
