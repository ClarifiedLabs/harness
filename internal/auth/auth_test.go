package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseCommandTokenPlainAndJSON(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	plain, err := parseCommandToken([]byte(" tok \n"), now)
	if err != nil {
		t.Fatalf("plain token: %v", err)
	}
	if plain.AccessToken != "tok" || plain.TokenType != "Bearer" {
		t.Fatalf("plain token = %+v", plain)
	}

	js, err := parseCommandToken([]byte(`{"access_token":"json-token","expires_in":60}`), now)
	if err != nil {
		t.Fatalf("json token: %v", err)
	}
	if js.AccessToken != "json-token" || !js.Expiry.Equal(now.Add(time.Minute)) {
		t.Fatalf("json token = %+v", js)
	}
}

func TestCodexOAuthDeviceLoginStoresToken(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	access := testJWT(t, map[string]any{"exp": now.Add(time.Hour).Unix()})
	idToken := testJWT(t, map[string]any{
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id":         "account-123",
			"chatgpt_account_is_fedramp": true,
		},
	})
	var paths []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/accounts/deviceauth/usercode":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode usercode body: %v", err)
			}
			if body["client_id"] != "client" {
				t.Fatalf("client_id = %q, want client", body["client_id"])
			}
			_, _ = w.Write([]byte(`{"device_auth_id":"device-1","user_code":"ABCD-EFGH","interval":"1"}`))
		case "/api/accounts/deviceauth/token":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode token body: %v", err)
			}
			if body["device_auth_id"] != "device-1" || body["user_code"] != "ABCD-EFGH" {
				t.Fatalf("unexpected poll body: %v", body)
			}
			_, _ = w.Write([]byte(`{"authorization_code":"code-1","code_challenge":"challenge","code_verifier":"verifier"}`))
		case "/oauth/token":
			if err := r.ParseForm(); err != nil {
				t.Fatalf("ParseForm: %v", err)
			}
			if r.Form.Get("grant_type") != "authorization_code" ||
				r.Form.Get("code") != "code-1" ||
				r.Form.Get("client_id") != "client" ||
				r.Form.Get("code_verifier") != "verifier" ||
				r.Form.Get("redirect_uri") != srv.URL+"/deviceauth/callback" {
				t.Fatalf("unexpected exchange form: %v", r.Form)
			}
			_, _ = fmt.Fprintf(w, `{"access_token":%q,"id_token":%q,"refresh_token":"refresh-1"}`, access, idToken)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	var out strings.Builder
	cfg := Config{Type: TypeCodexOAuth, Issuer: srv.URL, ClientID: "client", TokenFile: "codex.json"}
	if err := Login(context.Background(), cfg, LoginOptions{
		Name:      "openai-codex",
		ConfigDir: dir,
		Client:    srv.Client(),
		Stdout:    &out,
		Now:       func() time.Time { return now },
	}); err != nil {
		t.Fatalf("Login: %v", err)
	}
	if got := out.String(); !strings.Contains(got, srv.URL+"/codex/device") || !strings.Contains(got, "ABCD-EFGH") {
		t.Fatalf("login prompt = %q", got)
	}
	if got, want := strings.Join(paths, ","), "/api/accounts/deviceauth/usercode,/api/accounts/deviceauth/token,/oauth/token"; got != want {
		t.Fatalf("paths = %s, want %s", got, want)
	}
	stored, err := readTokenFile(filepath.Join(dir, "codex.json"))
	if err != nil {
		t.Fatalf("read stored token: %v", err)
	}
	if stored.AccessToken != access || stored.IDToken != idToken || stored.RefreshToken != "refresh-1" {
		t.Fatalf("stored token = %+v", stored)
	}
	if stored.AccountID != "account-123" || !stored.FedRAMP {
		t.Fatalf("stored account claims = account %q fedramp %v", stored.AccountID, stored.FedRAMP)
	}
	if !stored.Expiry.Equal(now.Add(time.Hour)) {
		t.Fatalf("stored expiry = %s, want %s", stored.Expiry, now.Add(time.Hour))
	}
}

func TestCodexOAuthRefreshReturnsChatGPTHeaders(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	access := testJWT(t, map[string]any{"exp": now.Add(2 * time.Hour).Unix()})
	idToken := testJWT(t, map[string]any{
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id":         "account-new",
			"chatgpt_account_is_fedramp": true,
		},
	})
	var sawRefresh bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/token" {
			http.NotFound(w, r)
			return
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode refresh body: %v", err)
		}
		if body["grant_type"] != "refresh_token" || body["refresh_token"] != "rt-old" || body["client_id"] != "client" {
			t.Fatalf("unexpected refresh body: %v", body)
		}
		sawRefresh = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":%q,"id_token":%q,"refresh_token":"rt-new"}`, access, idToken)
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfg := Config{Type: TypeCodexOAuth, Issuer: srv.URL, ClientID: "client", TokenFile: "codex.json"}
	old := token{AccessToken: "expired", RefreshToken: "rt-old", IDToken: idToken, AccountID: "account-old", Expiry: now.Add(-time.Hour)}
	body, _ := json.Marshal(old)
	if err := os.WriteFile(filepath.Join(dir, "codex.json"), body, 0o600); err != nil {
		t.Fatalf("write token: %v", err)
	}
	src, err := NewSource(cfg, Options{Name: "openai-codex", ConfigDir: dir, Now: func() time.Time { return now }, Client: srv.Client()})
	if err != nil {
		t.Fatalf("NewSource: %v", err)
	}
	headers, err := src.Headers(context.Background())
	if err != nil {
		t.Fatalf("Headers: %v", err)
	}
	if headers["Authorization"] != "Bearer "+access ||
		headers["ChatGPT-Account-ID"] != "account-new" ||
		headers["X-OpenAI-Fedramp"] != "true" ||
		!sawRefresh {
		t.Fatalf("headers=%v sawRefresh=%v", headers, sawRefresh)
	}
	stored, err := readTokenFile(filepath.Join(dir, "codex.json"))
	if err != nil {
		t.Fatalf("read stored token: %v", err)
	}
	if stored.RefreshToken != "rt-new" || stored.AccountID != "account-new" {
		t.Fatalf("stored token after refresh = %+v", stored)
	}
}

func TestCodexOAuthRetriesTransientRefreshFailure(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusBadRequest} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					w.WriteHeader(status)
					return
				}
				fmt.Fprint(w, `{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600}`)
			}))
			defer srv.Close()

			path := filepath.Join(t.TempDir(), "codex.json")
			old := token{AccountID: "account", AccessToken: "expired", RefreshToken: "refresh", Expiry: time.Unix(1, 0)}
			if err := writeTokenFile(path, old); err != nil {
				t.Fatal(err)
			}
			src, err := NewSource(Config{Type: TypeCodexOAuth, Issuer: srv.URL, TokenFile: path}, Options{Client: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := src.Headers(t.Context()); err == nil {
				t.Fatal("first refresh unexpectedly succeeded")
			}
			headers, err := src.Headers(t.Context())
			if err != nil {
				t.Fatalf("refresh after transient HTTP %d: %v", status, err)
			}
			if headers["Authorization"] != "Bearer new-access" || calls.Load() != 2 {
				t.Fatalf("headers=%v refresh calls=%d", headers, calls.Load())
			}
		})
	}
}

func TestCodexOAuthTerminalRefreshFailureIsProcessLocal(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	idToken := testJWT(t, map[string]any{
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "account-123"},
	})
	refreshCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"refresh_token_invalidated","message":"revoked"}}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfg := Config{Type: TypeCodexOAuth, Issuer: srv.URL, ClientID: "client", TokenFile: "codex.json"}
	old := token{AccessToken: "expired", RefreshToken: "rt-old", IDToken: idToken, AccountID: "account-123", Expiry: now.Add(-time.Hour)}
	body, _ := json.Marshal(old)
	if err := os.WriteFile(filepath.Join(dir, "codex.json"), body, 0o600); err != nil {
		t.Fatalf("write token: %v", err)
	}
	src, err := NewSource(cfg, Options{Name: "openai-codex", ConfigDir: dir, Now: func() time.Time { return now }, Client: srv.Client()})
	if err != nil {
		t.Fatalf("NewSource: %v", err)
	}
	if _, err := src.Headers(context.Background()); err == nil || !strings.Contains(err.Error(), "cannot be refreshed") {
		t.Fatalf("first Headers error = %v, want reauth error", err)
	}
	stored, err := readTokenFile(filepath.Join(dir, "codex.json"))
	if err != nil {
		t.Fatalf("read stored token: %v", err)
	}
	if stored.RefreshToken != "rt-old" || stored.AccessToken != "expired" {
		t.Fatalf("terminal failure changed stored token = %+v", stored)
	}
	if _, err := src.Headers(context.Background()); err == nil || !strings.Contains(err.Error(), "cannot be refreshed") {
		t.Fatalf("second Headers error = %v, want reauth error", err)
	}
	if refreshCalls != 1 {
		t.Fatalf("refresh calls = %d, want 1", refreshCalls)
	}
	replacement := old
	replacement.AccessToken = "peer-access"
	replacement.RefreshToken = "rt-peer"
	replacement.Expiry = now.Add(time.Hour)
	body, _ = json.Marshal(replacement)
	if err := os.WriteFile(filepath.Join(dir, "codex.json"), body, 0o600); err != nil {
		t.Fatalf("write peer token: %v", err)
	}
	headers, err := src.Headers(context.Background())
	if err != nil {
		t.Fatalf("Headers after peer replacement: %v", err)
	}
	if headers["Authorization"] != "Bearer peer-access" || refreshCalls != 1 {
		t.Fatalf("headers=%v refresh calls=%d, want peer token without refresh", headers, refreshCalls)
	}
}

// Notify the test when a second source reaches the cancellable lock wait.
type lockWaitContext struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (c *lockWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestCodexOAuthReplicaRefreshRaceAdoptsPeerToken(t *testing.T) {
	now := time.Date(2026, 7, 26, 12, 0, 0, 0, time.UTC)
	firstRefreshStarted := make(chan struct{})
	finishRefresh := make(chan struct{})
	var refreshCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch refreshCalls.Add(1) {
		case 1:
			close(firstRefreshStarted)
			<-finishRefresh
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"access_token":"peer-access",
				"refresh_token":"peer-refresh",
				"token_type":"Bearer",
				"expires_in":3600
			}`))
		default:
			t.Errorf("unexpected refresh request %d", refreshCalls.Load())
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	finish := sync.OnceFunc(func() { close(finishRefresh) })
	defer finish()

	dir := t.TempDir()
	path := filepath.Join(dir, "codex.json")
	old := token{
		AccessToken:  "expired",
		RefreshToken: "shared-refresh",
		AccountID:    "account-1",
		Expiry:       now.Add(-time.Hour),
	}
	data, _ := json.Marshal(old)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Type: TypeCodexOAuth, Issuer: srv.URL, ClientID: "client", TokenFile: "codex.json"}
	options := Options{Name: "openai-codex", ConfigDir: dir, Now: func() time.Time { return now }, Client: srv.Client()}
	winner, err := NewSource(cfg, options)
	if err != nil {
		t.Fatal(err)
	}
	loser, err := NewSource(cfg, options)
	if err != nil {
		t.Fatal(err)
	}

	type headerResult struct {
		headers map[string]string
		err     error
	}
	winnerResult := make(chan headerResult, 1)
	go func() {
		headers, err := winner.Headers(context.Background())
		winnerResult <- headerResult{headers: headers, err: err}
	}()
	select {
	case <-firstRefreshStarted:
	case <-time.After(time.Second):
		t.Fatal("winner refresh did not start")
	}
	startWaiter := func(ctx context.Context) <-chan headerResult {
		waiting := &lockWaitContext{Context: ctx, waiting: make(chan struct{})}
		result := make(chan headerResult, 1)
		go func() { headers, err := loser.Headers(waiting); result <- headerResult{headers, err} }()
		select {
		case <-waiting.waiting:
		case <-time.After(3 * time.Second):
			t.Fatal("second source did not wait for token rotation")
		}
		return result
	}
	ctx, cancel := context.WithCancel(t.Context())
	waiter := startWaiter(ctx)
	cancel()
	if result := <-waiter; !errors.Is(result.err, context.Canceled) {
		t.Fatalf("canceled waiter: %v", result.err)
	}
	loserResult := startWaiter(t.Context())
	finish()
	won := <-winnerResult
	if won.err != nil {
		t.Fatalf("winner Headers: %v", won.err)
	}

	lost := <-loserResult
	if lost.err != nil {
		t.Fatalf("loser did not adopt peer token: %v", lost.err)
	}
	for name, headers := range map[string]map[string]string{"winner": won.headers, "loser": lost.headers} {
		if headers["Authorization"] != "Bearer peer-access" || headers["ChatGPT-Account-ID"] != "account-1" {
			t.Fatalf("%s headers = %v", name, headers)
		}
	}
	storedData, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(storedData), "refresh_failed") || strings.Contains(string(storedData), "refresh_failure") {
		t.Fatalf("terminal failure was persisted: %s", storedData)
	}
	stored, err := readTokenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if stored.AccessToken != "peer-access" || stored.RefreshToken != "peer-refresh" || refreshCalls.Load() != 1 {
		t.Fatalf("stored=%+v refresh calls=%d", stored, refreshCalls.Load())
	}
}

func testJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	encode := func(v any) string {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal JWT part: %v", err)
		}
		return base64.RawURLEncoding.EncodeToString(data)
	}
	return encode(map[string]string{"alg": "none", "typ": "JWT"}) + "." + encode(claims) + ".sig"
}

func TestSourceTokenCommandCaches(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "token.sh")
	counter := filepath.Join(dir, "count")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nn=$(cat \"$1\" 2>/dev/null || echo 0)\nn=$((n+1))\necho \"$n\" > \"$1\"\nprintf '{\"access_token\":\"tok-%s\",\"expires_in\":120}' \"$n\"\n"), 0o700); err != nil {
		t.Fatalf("write script: %v", err)
	}
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	src, err := NewSource(Config{
		Type:    TypeTokenCommand,
		Command: script,
		Args:    []string{counter},
	}, Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("NewSource: %v", err)
	}
	h1, err := src.Headers(context.Background())
	if err != nil {
		t.Fatalf("Headers first: %v", err)
	}
	h2, err := src.Headers(context.Background())
	if err != nil {
		t.Fatalf("Headers second: %v", err)
	}
	if h1["Authorization"] != "Bearer tok-1" || h2["Authorization"] != "Bearer tok-1" {
		t.Fatalf("headers not cached: first=%v second=%v", h1, h2)
	}
	data, _ := os.ReadFile(counter)
	if strings.TrimSpace(string(data)) != "1" {
		t.Fatalf("command ran %q times, want 1", strings.TrimSpace(string(data)))
	}
}

func TestOAuthRefreshLoadsAndStoresToken(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	var sawRefresh bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm: %v", err)
		}
		if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "rt-old" {
			t.Fatalf("unexpected form: %v", r.Form)
		}
		sawRefresh = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"fresh","refresh_token":"rt-new","expires_in":3600}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfg := Config{
		Type:            TypeOAuth2,
		Flow:            FlowDeviceCode,
		ClientID:        "client",
		TokenURL:        srv.URL,
		DeviceURL:       srv.URL + "/device",
		TokenFile:       "tok.json",
		CacheTTLSeconds: 1,
	}
	old := token{AccessToken: "expired", RefreshToken: "rt-old", Expiry: now.Add(-time.Hour)}
	body, _ := json.Marshal(old)
	if err := os.WriteFile(filepath.Join(dir, "tok.json"), body, 0o600); err != nil {
		t.Fatalf("write token: %v", err)
	}
	src, err := NewSource(cfg, Options{Name: "p", ConfigDir: dir, Now: func() time.Time { return now }, Client: srv.Client()})
	if err != nil {
		t.Fatalf("NewSource: %v", err)
	}
	headers, err := src.Headers(context.Background())
	if err != nil {
		t.Fatalf("Headers: %v", err)
	}
	if headers["Authorization"] != "Bearer fresh" || !sawRefresh {
		t.Fatalf("refresh failed: headers=%v saw=%v", headers, sawRefresh)
	}
	stored, err := readTokenFile(filepath.Join(dir, "tok.json"))
	if err != nil {
		t.Fatalf("read stored token: %v", err)
	}
	if stored.AccessToken != "fresh" || stored.RefreshToken != "rt-new" {
		t.Fatalf("stored token = %+v", stored)
	}
}

func TestCodexRecoveryChecksStoredAccount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token.json")
	cfg := Config{Type: TypeCodexOAuth, TokenFile: path}
	src, err := NewSource(cfg, Options{})
	if err != nil {
		t.Fatal(err)
	}
	old := token{AccessToken: "old", AccountID: "acct"}
	if err := writeTokenFile(path, old); err != nil {
		t.Fatal(err)
	}
	rejected, err := src.Headers(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	peer := token{AccessToken: "new", AccountID: "acct"}
	if err := writeTokenFile(path, peer); err != nil {
		t.Fatal(err)
	}
	headers, err := src.RecoverCodexHeaders(t.Context(), rejected)
	if err != nil || headers["Authorization"] != "Bearer new" {
		t.Fatalf("peer: %v %v", headers, err)
	}
	peer.AccountID = "different"
	if err := writeTokenFile(path, peer); err != nil {
		t.Fatal(err)
	}
	if headers, err := src.RecoverCodexHeaders(t.Context(), rejected); err == nil || headers != nil {
		t.Fatal("accepted different account")
	}
}

func TestCodexStatusExpiredWithRefreshToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token.json")
	now := time.Now()
	if err := writeTokenFile(path, token{AccessToken: "old", RefreshToken: "secret", Expiry: now.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := Status(Config{Type: TypeCodexOAuth, TokenFile: path}, "", "p", &out, now); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "access token expired") || !strings.Contains(out.String(), "refresh token stored") || strings.Contains(out.String(), "secret") {
		t.Fatal(out.String())
	}
}

// Older replicas can still rotate the file without taking the advisory lock.
func TestCodexTerminalRefreshAdoptsConcurrentReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token.json")
	old := token{AccountID: "acct", AccessToken: "expired", RefreshToken: "grant", Expiry: time.Now().Add(-time.Hour)}
	if err := writeTokenFile(path, old); err != nil {
		t.Fatal(err)
	}
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := writeTokenFile(path, token{AccountID: "acct", AccessToken: "peer", RefreshToken: "rotated"}); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":"invalid_grant"}`)
	}))
	defer issuer.Close()
	src, err := NewSource(Config{Type: TypeCodexOAuth, TokenFile: path, Issuer: issuer.URL}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	headers, err := src.Headers(t.Context())
	if err != nil || headers["Authorization"] != "Bearer peer" {
		t.Fatalf("headers=%v err=%v", headers, err)
	}
}
