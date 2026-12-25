package heartbeat

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	defaultAPIBaseURL = "https://api.github.com"

	ModeVariable = "variable"
	ModeRelease  = "release"
)

type TokenFunc func(ctx context.Context) (string, error)

type Options struct {
	APIBaseURL   string
	Owner        string
	Repo         string
	Mode         string
	VariableName string
	ReleaseTag   string
	Interval     time.Duration
	TokenFunc    TokenFunc
	HTTPClient   *http.Client
	Logger       *slog.Logger
}

type Publisher struct {
	opts      Options
	mu        sync.Mutex
	releaseID int64
}

func NewPublisher(opts Options) *Publisher {
	if opts.APIBaseURL == "" {
		opts.APIBaseURL = defaultAPIBaseURL
	}
	opts.APIBaseURL = strings.TrimRight(opts.APIBaseURL, "/")
	if opts.Mode == "" {
		opts.Mode = ModeVariable
	}
	if opts.ReleaseTag == "" {
		opts.ReleaseTag = "heartbeat"
	}
	if opts.Interval <= 0 {
		opts.Interval = 2 * time.Minute
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: 15 * time.Second}
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Publisher{opts: opts}
}

func ParseRepoURL(rawURL string) (owner, repo string, err error) {
	trimmed := strings.TrimSpace(rawURL)
	if !strings.Contains(trimmed, "://") {
		parts := strings.Split(strings.Trim(trimmed, "/"), "/")
		if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			return parts[0], parts[1], nil
		}
		return "", "", fmt.Errorf("heartbeat requires a repository (owner/repo or https://github.com/owner/repo), got %q", rawURL)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", "", fmt.Errorf("parse repo url: %w", err)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("heartbeat requires a repository URL (https://github.com/owner/repo), got %q", rawURL)
	}
	return parts[0], parts[1], nil
}

// NewAppTokenFunc returns a TokenFunc that mints and caches GitHub App installation tokens.
func NewAppTokenFunc(clientID string, installationID int64, pemBytes []byte) (TokenFunc, error) {
	privKey, err := jwt.ParseRSAPrivateKeyFromPEM(pemBytes)
	if err != nil {
		return nil, fmt.Errorf("parse GitHub App private key: %w", err)
	}
	return newCachedAppTokenFunc(defaultAPIBaseURL, clientID, installationID, privKey, &http.Client{Timeout: 15 * time.Second}), nil
}

func newCachedAppTokenFunc(apiBase, clientID string, installationID int64, key *rsa.PrivateKey, hc *http.Client) TokenFunc {
	var (
		mu        sync.Mutex
		cached    string
		expiresAt time.Time
	)
	return func(ctx context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if cached != "" && time.Now().Add(2*time.Minute).Before(expiresAt) {
			return cached, nil
		}

		now := time.Now()
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.RegisteredClaims{
			Issuer:    clientID,
			IssuedAt:  jwt.NewNumericDate(now.Add(-60 * time.Second)),
			ExpiresAt: jwt.NewNumericDate(now.Add(9 * time.Minute)),
		})
		signedJWT, err := tok.SignedString(key)
		if err != nil {
			return "", fmt.Errorf("sign app JWT: %w", err)
		}

		endpoint := fmt.Sprintf("%s/app/installations/%d/access_tokens", strings.TrimRight(apiBase, "/"), installationID)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+signedJWT)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

		resp, err := hc.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusCreated {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			return "", fmt.Errorf("installation token request failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}

		var out struct {
			Token     string    `json:"token"`
			ExpiresAt time.Time `json:"expires_at"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return "", err
		}
		if out.Token == "" {
			return "", errors.New("empty installation token in response")
		}
		cached = out.Token
		expiresAt = out.ExpiresAt
		return cached, nil
	}
}

func (p *Publisher) Beat(ctx context.Context, value string) error {
	token, err := p.opts.TokenFunc(ctx)
	if err != nil {
		return fmt.Errorf("get auth token: %w", err)
	}

	if p.opts.Mode == ModeRelease {
		return p.beatRelease(ctx, token, value)
	}
	return p.beatVariable(ctx, token, value)
}

func (p *Publisher) beatVariable(ctx context.Context, token, value string) error {
	payload, err := json.Marshal(map[string]string{
		"name":  p.opts.VariableName,
		"value": value,
	})
	if err != nil {
		return err
	}

	patchURL := fmt.Sprintf("%s/repos/%s/%s/actions/variables/%s", p.opts.APIBaseURL, p.opts.Owner, p.opts.Repo, p.opts.VariableName)
	status, body, err := p.doJSON(ctx, http.MethodPatch, patchURL, token, payload)
	if err != nil {
		return err
	}
	if status == http.StatusNoContent || status == http.StatusOK {
		return nil
	}
	if status == http.StatusNotFound {
		postURL := fmt.Sprintf("%s/repos/%s/%s/actions/variables", p.opts.APIBaseURL, p.opts.Owner, p.opts.Repo)
		status, body, err = p.doJSON(ctx, http.MethodPost, postURL, token, payload)
		if err != nil {
			return err
		}
		if status == http.StatusCreated || status == http.StatusNoContent || status == http.StatusOK {
			return nil
		}
	}
	return fmt.Errorf("update variable %s failed (%d): %s", p.opts.VariableName, status, body)
}

func (p *Publisher) beatRelease(ctx context.Context, token, value string) error {
	for attempt := 0; attempt < 2; attempt++ {
		id := p.getCachedReleaseID()
		if id == 0 {
			var created bool
			var err error
			id, created, err = p.lookupOrCreateRelease(ctx, token, value)
			if err != nil {
				return err
			}
			p.setCachedReleaseID(id)
			if created {
				return nil
			}
		}

		payload, err := json.Marshal(map[string]string{"body": value})
		if err != nil {
			return err
		}
		patchURL := fmt.Sprintf("%s/repos/%s/%s/releases/%d", p.opts.APIBaseURL, p.opts.Owner, p.opts.Repo, id)
		status, body, err := p.doJSON(ctx, http.MethodPatch, patchURL, token, payload)
		if err != nil {
			return err
		}
		if status == http.StatusOK {
			return nil
		}
		if status == http.StatusNotFound {
			p.setCachedReleaseID(0)
			continue
		}
		return fmt.Errorf("update release %s (%d) failed (%d): %s", p.opts.ReleaseTag, id, status, body)
	}
	return fmt.Errorf("update release %s failed after retry", p.opts.ReleaseTag)
}

func (p *Publisher) lookupOrCreateRelease(ctx context.Context, token, value string) (id int64, created bool, err error) {
	getURL := fmt.Sprintf("%s/repos/%s/%s/releases/tags/%s", p.opts.APIBaseURL, p.opts.Owner, p.opts.Repo, url.PathEscape(p.opts.ReleaseTag))
	status, body, err := p.doJSON(ctx, http.MethodGet, getURL, token, nil)
	if err != nil {
		return 0, false, err
	}
	if status == http.StatusOK {
		var rel struct {
			ID int64 `json:"id"`
		}
		if err := json.Unmarshal([]byte(body), &rel); err != nil {
			return 0, false, fmt.Errorf("parse release response: %w", err)
		}
		if rel.ID == 0 {
			return 0, false, errors.New("empty release id in response")
		}
		return rel.ID, false, nil
	}
	if status != http.StatusNotFound {
		return 0, false, fmt.Errorf("lookup release %s failed (%d): %s", p.opts.ReleaseTag, status, body)
	}

	// Mark prerelease with make_latest="false" so the heartbeat release never becomes the repository's latest release.
	payload, err := json.Marshal(map[string]any{
		"tag_name":    p.opts.ReleaseTag,
		"name":        "Runner Heartbeat",
		"body":        value,
		"draft":       false,
		"prerelease":  true,
		"make_latest": "false",
	})
	if err != nil {
		return 0, false, err
	}
	postURL := fmt.Sprintf("%s/repos/%s/%s/releases", p.opts.APIBaseURL, p.opts.Owner, p.opts.Repo)
	status, body, err = p.doJSON(ctx, http.MethodPost, postURL, token, payload)
	if err != nil {
		return 0, false, err
	}
	if status != http.StatusCreated && status != http.StatusOK {
		return 0, false, fmt.Errorf("create release %s failed (%d): %s", p.opts.ReleaseTag, status, body)
	}
	var rel struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &rel); err != nil {
		return 0, false, fmt.Errorf("parse created release response: %w", err)
	}
	return rel.ID, true, nil
}

func (p *Publisher) getCachedReleaseID() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.releaseID
}

func (p *Publisher) setCachedReleaseID(id int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.releaseID = id
}

func (p *Publisher) doJSON(ctx context.Context, method, endpoint, token string, payload []byte) (int, string, error) {
	var bodyReader io.Reader
	if payload != nil {
		bodyReader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := p.opts.HTTPClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()

	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, strings.TrimSpace(string(b)), nil
}

func (p *Publisher) targetLabel() string {
	if p.opts.Mode == ModeRelease {
		return fmt.Sprintf("%s/%s@%s", p.opts.Owner, p.opts.Repo, p.opts.ReleaseTag)
	}
	return p.opts.VariableName
}

// Run publishes the current Unix timestamp immediately and every Interval until ctx is canceled,
// then writes "0" so workflows fall back to GitHub-hosted runners immediately on clean shutdown.
func (p *Publisher) Run(ctx context.Context) {
	target := p.targetLabel()
	beatNow := func() {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		if err := p.Beat(ctx, ts); err != nil {
			p.opts.Logger.Warn("heartbeat update failed", "mode", p.opts.Mode, "target", target, "err", err)
			return
		}
		p.opts.Logger.Debug("heartbeat updated", "mode", p.opts.Mode, "target", target, "value", ts)
	}

	beatNow()

	ticker := time.NewTicker(p.opts.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			clearCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := p.Beat(clearCtx, "0"); err != nil {
				p.opts.Logger.Warn("failed to clear heartbeat on shutdown", "mode", p.opts.Mode, "target", target, "err", err)
			}
			return
		case <-ticker.C:
			beatNow()
		}
	}
}
