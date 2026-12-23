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
