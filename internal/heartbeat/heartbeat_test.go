package heartbeat

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestParseRepoURL(t *testing.T) {
	owner, repo, err := ParseRepoURL("https://github.com/vscode-shellcheck/vscode-shellcheck")
	if err != nil {
		t.Fatalf("ParseRepoURL() error: %v", err)
	}
	if owner != "vscode-shellcheck" || repo != "vscode-shellcheck" {
		t.Fatalf("got %s/%s, want vscode-shellcheck/vscode-shellcheck", owner, repo)
	}

	if _, _, err := ParseRepoURL("https://github.com/only-org"); err == nil {
		t.Fatal("expected error for org-only URL")
	}
}

func TestPublisherCreatesVariableOn404ThenPatches(t *testing.T) {
	var mu sync.Mutex
	var exists bool
	var lastMethod string
	var lastValue string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		lastMethod = r.Method

		if r.Header.Get("Authorization") != "Bearer test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		var body struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		switch r.Method {
		case http.MethodPatch:
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			lastValue = body.Value
			w.WriteHeader(http.StatusNoContent)
		case http.MethodPost:
			exists = true
			lastValue = body.Value
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	pub := NewPublisher(Options{
		APIBaseURL:   srv.URL,
		Owner:        "vscode-shellcheck",
		Repo:         "vscode-shellcheck",
		VariableName: "MACOS_RUNNER_HEARTBEAT",
		TokenFunc: func(_ context.Context) (string, error) {
			return "test-token", nil
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	if err := pub.Beat(context.Background(), "1700000001"); err != nil {
		t.Fatalf("first Beat() error: %v", err)
	}
	mu.Lock()
	if lastMethod != http.MethodPost || lastValue != "1700000001" {
		t.Fatalf("first beat: method=%s value=%s, want POST/1700000001", lastMethod, lastValue)
	}
	mu.Unlock()

	if err := pub.Beat(context.Background(), "1700000120"); err != nil {
		t.Fatalf("second Beat() error: %v", err)
	}
	mu.Lock()
	if lastMethod != http.MethodPatch || lastValue != "1700000120" {
		t.Fatalf("second beat: method=%s value=%s, want PATCH/1700000120", lastMethod, lastValue)
	}
	mu.Unlock()
}

func TestPublisherRunBeatsImmediatelyAndClearsOnCancel(t *testing.T) {
	var mu sync.Mutex
	var values []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Value string `json:"value"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		values = append(values, body.Value)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	pub := NewPublisher(Options{
		APIBaseURL:   srv.URL,
		Owner:        "org",
		Repo:         "repo",
		VariableName: "MACOS_RUNNER_HEARTBEAT",
		Interval:     50 * time.Millisecond,
		TokenFunc:    func(_ context.Context) (string, error) { return "tok", nil },
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		pub.Run(ctx)
		close(done)
	}()

	time.Sleep(80 * time.Millisecond)
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if len(values) < 2 {
		t.Fatalf("expected at least 2 beats (startup + clear), got %v", values)
	}
	if values[len(values)-1] != "0" {
		t.Fatalf("last heartbeat value on shutdown = %q, want %q", values[len(values)-1], "0")
	}
}

func TestParseRepoSpec(t *testing.T) {
	tests := []struct {
		in        string
		wantOwner string
		wantRepo  string
		wantErr   bool
	}{
		{in: "vscode-shellcheck/ci-macos-runner", wantOwner: "vscode-shellcheck", wantRepo: "ci-macos-runner"},
		{in: "https://github.com/vscode-shellcheck/ci-macos-runner", wantOwner: "vscode-shellcheck", wantRepo: "ci-macos-runner"},
		{in: "https://github.com/only-org", wantErr: true},
		{in: "invalid", wantErr: true},
	}
	for _, tc := range tests {
		owner, repo, err := ParseRepoURL(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("ParseRepoURL(%q) succeeded, want error", tc.in)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ParseRepoURL(%q) error: %v", tc.in, err)
		}
		if owner != tc.wantOwner || repo != tc.wantRepo {
			t.Fatalf("ParseRepoURL(%q) = %s/%s, want %s/%s", tc.in, owner, repo, tc.wantOwner, tc.wantRepo)
		}
	}
}

func TestPublisherReleaseCreatesOn404ThenPatchesAndRecoversFrom404(t *testing.T) {
	var mu sync.Mutex
	var releaseExists bool
	var releaseID int64 = 42
	var lastMethod string
	var lastPath string
	var lastBody string
	var getCount int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		if r.Header.Get("Authorization") != "Bearer test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		lastMethod = r.Method
		lastPath = r.URL.Path

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/vscode-shellcheck/ci-macos-runner/releases/tags/heartbeat":
			getCount++
			if !releaseExists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": releaseID})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/vscode-shellcheck/ci-macos-runner/releases":
			var req struct {
				TagName    string `json:"tag_name"`
				Body       string `json:"body"`
				Prerelease bool   `json:"prerelease"`
				MakeLatest string `json:"make_latest"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if req.TagName != "heartbeat" || !req.Prerelease || req.MakeLatest != "false" {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			releaseExists = true
			releaseID++
			lastBody = req.Body
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": releaseID})
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/vscode-shellcheck/ci-macos-runner/releases/43":
			if !releaseExists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			var req struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			lastBody = req.Body
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": releaseID})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	pub := NewPublisher(Options{
		APIBaseURL: srv.URL,
		Owner:      "vscode-shellcheck",
		Repo:       "ci-macos-runner",
		Mode:       ModeRelease,
		ReleaseTag: "heartbeat",
		TokenFunc:  func(_ context.Context) (string, error) { return "test-token", nil },
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	// First beat: GET 404 -> POST creates release (id 43).
	if err := pub.Beat(context.Background(), "1700000001"); err != nil {
		t.Fatalf("first Beat() error: %v", err)
	}
	mu.Lock()
	if lastMethod != http.MethodPost || lastBody != "1700000001" || getCount != 1 {
		t.Fatalf("first beat: method=%s body=%s getCount=%d", lastMethod, lastBody, getCount)
	}
	mu.Unlock()

	// Second beat: uses cached release ID -> PATCH directly without GET.
	if err := pub.Beat(context.Background(), "1700000120"); err != nil {
		t.Fatalf("second Beat() error: %v", err)
	}
	mu.Lock()
	if lastMethod != http.MethodPatch || lastBody != "1700000120" || getCount != 1 {
		t.Fatalf("second beat: method=%s path=%s body=%s getCount=%d", lastMethod, lastPath, lastBody, getCount)
	}
	// Simulate external deletion of the release.
	releaseExists = false
	mu.Unlock()

	// Third beat: PATCH returns 404 -> clears cache -> GET 404 -> POST recreates.
	if err := pub.Beat(context.Background(), "1700000240"); err != nil {
		t.Fatalf("third Beat() error: %v", err)
	}
	mu.Lock()
	if lastMethod != http.MethodPost || lastBody != "1700000240" {
		t.Fatalf("third beat: method=%s body=%s, want POST/1700000240", lastMethod, lastBody)
	}
	mu.Unlock()
}
