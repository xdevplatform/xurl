package auth

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/xdevplatform/xurl/config"
	"github.com/xdevplatform/xurl/store"
)

// Helper function to create a temporary token store for testing
func createTempTokenStore(t *testing.T) (*store.TokenStore, string) {
	// Create a temporary directory for testing
	tempDir, err := os.MkdirTemp("", "xurl_test")
	if err != nil {
		t.Fatalf("Failed to create temp directory: %v", err)
	}

	// Create a token store with a file in the temp directory
	tempFile := filepath.Join(tempDir, ".xurl")
	ts := &store.TokenStore{
		Apps:       make(map[string]*store.App),
		DefaultApp: "default",
		FilePath:   tempFile,
	}
	ts.Apps["default"] = &store.App{
		OAuth2Tokens: make(map[string]store.Token),
	}

	return ts, tempDir
}

func TestNewAuth(t *testing.T) {
	cfg := &config.Config{
		ClientID:     "test-client-id",
		ClientSecret: "test-client-secret",
		RedirectURI:  "http://localhost:8080/callback",
		AuthURL:      "https://x.com/i/oauth2/authorize",
		TokenURL:     "https://api.x.com/2/oauth2/token",
		APIBaseURL:   "https://api.x.com",
		InfoURL:      "https://api.x.com/2/users/me",
	}

	auth := NewAuth(cfg)

	require.NotNil(t, auth, "Expected non-nil Auth")
	assert.NotNil(t, auth.TokenStore, "Expected non-nil TokenStore")
}

func TestWithTokenStore(t *testing.T) {
	cfg := &config.Config{
		ClientID:     "test-client-id",
		ClientSecret: "test-client-secret",
		RedirectURI:  "http://localhost:8080/callback",
		AuthURL:      "https://x.com/i/oauth2/authorize",
		TokenURL:     "https://api.x.com/2/oauth2/token",
		APIBaseURL:   "https://api.x.com",
		InfoURL:      "https://api.x.com/2/users/me",
	}

	auth := NewAuth(cfg)

	tokenStore, tempDir := createTempTokenStore(t)
	defer os.RemoveAll(tempDir)

	newAuth := auth.WithTokenStore(tokenStore)

	require.NotNil(t, newAuth, "Expected non-nil Auth")
	assert.Equal(t, tokenStore, newAuth.TokenStore, "Expected TokenStore to be set to the provided TokenStore")
}

func TestBearerToken(t *testing.T) {
	cfg := &config.Config{}

	auth := NewAuth(cfg)
	tokenStore, tempDir := createTempTokenStore(t)
	defer os.RemoveAll(tempDir)

	auth = auth.WithTokenStore(tokenStore)

	// Test with no bearer token
	_, err := auth.GetBearerTokenHeader()
	assert.Error(t, err, "Expected error when no bearer token is set")

	// Test with bearer token
	err = tokenStore.SaveBearerToken("test-bearer-token")
	require.NoError(t, err, "Failed to save bearer token")

	token, err := auth.GetBearerTokenHeader()
	require.NoError(t, err, "Failed to get bearer token")
	assert.Equal(t, "Bearer test-bearer-token", token, "Expected correct bearer token format")
}

func TestGenerateNonce(t *testing.T) {
	nonce1 := generateNonce()
	nonce2 := generateNonce()

	assert.NotEmpty(t, nonce1, "Expected non-empty nonce")
	assert.NotEqual(t, nonce1, nonce2, "Expected different nonces")
}

func TestGenerateTimestamp(t *testing.T) {
	timestamp := generateTimestamp()

	assert.NotEmpty(t, timestamp, "Expected non-empty timestamp")

	for _, c := range timestamp {
		assert.True(t, c >= '0' && c <= '9', "Expected timestamp to contain only digits, got %s", timestamp)
	}
}

func TestEncode(t *testing.T) {
	testCases := []struct {
		input    string
		expected string
	}{
		{"abc", "abc"},
		{"a b c", "a+b+c"},
		{"a+b+c", "a%2Bb%2Bc"},
		{"a/b/c", "a%2Fb%2Fc"},
		{"a?b=c", "a%3Fb%3Dc"},
		{"a&b=c", "a%26b%3Dc"},
	}

	for _, tc := range testCases {
		t.Run(tc.input, func(t *testing.T) {
			result := encode(tc.input)
			assert.Equal(t, tc.expected, result, "encode(%q) should return %q", tc.input, result)
		})
	}
}

func TestGenerateCodeVerifierAndChallenge(t *testing.T) {
	verifier, challenge, err := generateCodeVerifierAndChallenge()

	require.NoError(t, err, "Expected no error generating verifier/challenge")
	assert.NotEmpty(t, verifier, "Expected non-empty verifier")
	assert.NotEmpty(t, challenge, "Expected non-empty challenge")
	assert.NotEqual(t, verifier, challenge, "Expected verifier and challenge to be different")
}

func TestGetOAuth2Scopes(t *testing.T) {
	scopes := getOAuth2Scopes()

	assert.NotEmpty(t, scopes, "Expected non-empty scopes")

	// Check for some common scopes
	assert.Contains(t, scopes, "tweet.read", "Expected 'tweet.read' scope")
	assert.Contains(t, scopes, "users.read", "Expected 'users.read' scope")
	assert.Contains(t, scopes, "broadcast.read", "Expected 'broadcast.read' scope")
	assert.Contains(t, scopes, "broadcast.write", "Expected 'broadcast.write' scope")
}

func TestCredentialResolutionPriority(t *testing.T) {
	tokenStore, tempDir := createTempTokenStore(t)
	defer os.RemoveAll(tempDir)

	// Store has credentials in the default app
	tokenStore.Apps["default"].ClientID = "store-id"
	tokenStore.Apps["default"].ClientSecret = "store-secret"
	tokenStore.SaveBearerToken("x") // force save

	t.Run("Env vars take priority over store", func(t *testing.T) {
		cfg := &config.Config{
			ClientID:     "env-id",
			ClientSecret: "env-secret",
		}
		a := NewAuth(cfg).WithTokenStore(tokenStore)
		assert.Equal(t, "env-id", a.clientID)
		assert.Equal(t, "env-secret", a.clientSecret)
	})

	t.Run("Store used when env vars empty", func(t *testing.T) {
		// Simulate what NewAuth does when env vars are empty:
		// it should fall back to the store's app credentials.
		a := &Auth{
			TokenStore: tokenStore,
		}
		app := tokenStore.ResolveApp("")
		a.clientID = app.ClientID
		a.clientSecret = app.ClientSecret
		assert.Equal(t, "store-id", a.clientID)
		assert.Equal(t, "store-secret", a.clientSecret)
	})
}

func TestWithAppName(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "xurl_auth_test")
	require.NoError(t, err)
	defer os.RemoveAll(tempDir)
	t.Setenv("HOME", tempDir)

	tokenStore, tsDir := createTempTokenStore(t)
	defer os.RemoveAll(tsDir)

	// Add a second app with different credentials
	tokenStore.AddApp("other", "other-id", "other-secret")
	err = tokenStore.SetAppRedirectURI("other", "http://localhost:9090/callback")
	require.NoError(t, err)

	cfg := &config.Config{}
	a := NewAuth(cfg).WithTokenStore(tokenStore)

	// Initially no app override — clientID/secret are empty (no env vars, default app has none)
	assert.Empty(t, a.clientID)

	// Set app name — should pick up other app's credentials
	a.WithAppName("other")
	assert.Equal(t, "other-id", a.clientID)
	assert.Equal(t, "other-secret", a.clientSecret)
	assert.Equal(t, "http://localhost:9090/callback", a.redirectURI)
}

func TestWithAppNameOverridesEnvCredentials(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "xurl_auth_test")
	require.NoError(t, err)
	defer os.RemoveAll(tempDir)
	t.Setenv("HOME", tempDir)

	tokenStore, tsDir := createTempTokenStore(t)
	defer os.RemoveAll(tsDir)
	tokenStore.AddApp("my-app", "app-id", "app-secret")
	err = tokenStore.SetAppRedirectURI("my-app", "http://localhost:9090/callback")
	require.NoError(t, err)

	// Simulate env vars being set at startup
	cfg := &config.Config{
		ClientID:           "env-id",
		ClientSecret:       "env-secret",
		RedirectURI:        "http://127.0.0.1:7777/callback",
		RedirectURIFromEnv: true,
	}
	a := NewAuth(cfg).WithTokenStore(tokenStore)
	assert.Equal(t, "env-id", a.clientID)

	// --app override should replace env-var credentials with the named app's
	a.WithAppName("my-app")
	assert.Equal(t, "app-id", a.clientID)
	assert.Equal(t, "app-secret", a.clientSecret)
	assert.Equal(t, "http://127.0.0.1:7777/callback", a.redirectURI)
}

func TestAppFlagTokenIsolation(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "xurl_auth_test")
	require.NoError(t, err)
	defer os.RemoveAll(tempDir)
	t.Setenv("HOME", tempDir)

	tokenStore, tsDir := createTempTokenStore(t)
	defer os.RemoveAll(tsDir)

	tokenStore.AddApp("app-a", "id-a", "secret-a")
	tokenStore.AddApp("app-b", "id-b", "secret-b")

	// Save a bearer token only in app-a
	tokenStore.SaveBearerTokenForApp("app-a", "bearer-for-a")

	// Save OAuth1 tokens only in app-b
	tokenStore.SaveOAuth1TokensForApp("app-b", "at-b", "ts-b", "ck-b", "cs-b")

	// Save OAuth2 token only in app-a
	tokenStore.SaveOAuth2TokenForApp("app-a", "alice", "oauth2-for-a", "refresh-a", 9999999999)

	t.Run("Bearer token from named app", func(t *testing.T) {
		cfg := &config.Config{}
		a := NewAuth(cfg).WithTokenStore(tokenStore).WithAppName("app-a")
		header, err := a.GetBearerTokenHeader()
		require.NoError(t, err)
		assert.Equal(t, "Bearer bearer-for-a", header)
	})

	t.Run("Bearer token not found in other app", func(t *testing.T) {
		cfg := &config.Config{}
		a := NewAuth(cfg).WithTokenStore(tokenStore).WithAppName("app-b")
		_, err := a.GetBearerTokenHeader()
		assert.Error(t, err, "app-b has no bearer token, expected error")
	})

	t.Run("OAuth1 header from named app", func(t *testing.T) {
		cfg := &config.Config{}
		a := NewAuth(cfg).WithTokenStore(tokenStore).WithAppName("app-b")
		header, err := a.GetOAuth1Header("GET", "https://api.x.com/2/users/me", nil)
		require.NoError(t, err)
		assert.Contains(t, header, "OAuth ")
	})

	t.Run("OAuth1 not found in other app", func(t *testing.T) {
		cfg := &config.Config{}
		a := NewAuth(cfg).WithTokenStore(tokenStore).WithAppName("app-a")
		_, err := a.GetOAuth1Header("GET", "https://api.x.com/2/users/me", nil)
		assert.Error(t, err, "app-a has no OAuth1 token, expected error")
	})

	t.Run("Default app used when no --app flag", func(t *testing.T) {
		tokenStore.SetDefaultApp("app-a")
		cfg := &config.Config{}
		// No WithAppName call — appName stays ""
		a := NewAuth(cfg).WithTokenStore(tokenStore)
		header, err := a.GetBearerTokenHeader()
		require.NoError(t, err)
		assert.Equal(t, "Bearer bearer-for-a", header)
	})
}

func TestWithAppNameNonexistent(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "xurl_auth_test")
	require.NoError(t, err)
	defer os.RemoveAll(tempDir)
	t.Setenv("HOME", tempDir)

	tokenStore, tsDir := createTempTokenStore(t)
	defer os.RemoveAll(tsDir)

	cfg := &config.Config{}
	a := NewAuth(cfg).WithTokenStore(tokenStore)

	// Setting a nonexistent app name should not panic
	a.WithAppName("doesnt-exist")
	// Should fall through to default app (which has empty creds)
	assert.Empty(t, a.clientID)
}

func TestOAuth1HeaderWithTokenStore(t *testing.T) {
	tokenStore, tempDir := createTempTokenStore(t)
	defer os.RemoveAll(tempDir)

	cfg := &config.Config{}
	a := NewAuth(cfg).WithTokenStore(tokenStore)

	// No OAuth1 token — should fail
	_, err := a.GetOAuth1Header("GET", "https://api.x.com/2/users/me", nil)
	assert.Error(t, err)

	// Save OAuth1 token and try again
	tokenStore.SaveOAuth1Tokens("at", "ts", "ck", "cs")
	header, err := a.GetOAuth1Header("GET", "https://api.x.com/2/users/me", nil)
	require.NoError(t, err)
	assert.Contains(t, header, "OAuth ")
	assert.Contains(t, header, "oauth_consumer_key")
}

func TestGetOAuth2HeaderNoToken(t *testing.T) {
	tokenStore, tempDir := createTempTokenStore(t)
	defer os.RemoveAll(tempDir)

	cfg := &config.Config{
		ClientID:     "test-id",
		ClientSecret: "test-secret",
		AuthURL:      "https://x.com/i/oauth2/authorize",
		TokenURL:     "https://api.x.com/2/oauth2/token",
		RedirectURI:  "http://localhost:8080/callback",
		InfoURL:      "https://api.x.com/2/users/me",
	}
	_ = NewAuth(cfg).WithTokenStore(tokenStore)

	// Verify that looking up a nonexistent user returns nil
	token := tokenStore.GetOAuth2Token("nobody")
	assert.Nil(t, token)
}

// mockTokenServer returns an httptest.Server that responds to token refresh
// requests with a new access token.
func mockTokenServer(t *testing.T, accessToken, refreshToken string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token":  accessToken,
			"token_type":    "Bearer",
			"expires_in":    3600,
			"refresh_token": refreshToken,
		})
	}))
}

func TestRefreshOAuth2TokenSavesToNamedApp(t *testing.T) {
	server := mockTokenServer(t, "new-access-token", "new-refresh-token")
	defer server.Close()

	tokenStore, tempDir := createTempTokenStore(t)
	defer os.RemoveAll(tempDir)

	tokenStore.AddApp("my-app", "client-id", "client-secret")

	// Save an already-expired token to "my-app"
	expiredTime := uint64(time.Now().Add(-1 * time.Hour).Unix())
	tokenStore.SaveOAuth2TokenForApp("my-app", "alice", "old-access", "old-refresh", expiredTime)

	cfg := &config.Config{TokenURL: server.URL + "/token"}
	a := NewAuth(cfg).WithTokenStore(tokenStore).WithAppName("my-app")

	newToken, err := a.RefreshOAuth2Token("alice")
	require.NoError(t, err)
	assert.Equal(t, "new-access-token", newToken)

	// Refreshed token must be saved to "my-app", not the default app
	tok := tokenStore.GetOAuth2TokenForApp("my-app", "alice")
	require.NotNil(t, tok)
	assert.Equal(t, "new-access-token", tok.OAuth2.AccessToken)

	// Default app must not have received the token
	assert.Nil(t, tokenStore.GetOAuth2TokenForApp("default", "alice"))
}

func TestRefreshOAuth2TokenSavesToDefaultAppWhenNoOverride(t *testing.T) {
	server := mockTokenServer(t, "new-access-token", "new-refresh-token")
	defer server.Close()

	tokenStore, tempDir := createTempTokenStore(t)
	defer os.RemoveAll(tempDir)

	tokenStore.Apps["default"].ClientID = "client-id"
	tokenStore.Apps["default"].ClientSecret = "client-secret"

	// Save an expired token to the default app
	expiredTime := uint64(time.Now().Add(-1 * time.Hour).Unix())
	tokenStore.SaveOAuth2TokenForApp("default", "bob", "old-access", "old-refresh", expiredTime)

	cfg := &config.Config{TokenURL: server.URL + "/token"}
	// No WithAppName — appName stays ""
	a := NewAuth(cfg).WithTokenStore(tokenStore)

	newToken, err := a.RefreshOAuth2Token("bob")
	require.NoError(t, err)
	assert.Equal(t, "new-access-token", newToken)

	// Token must be saved back to the default app
	tok := tokenStore.GetOAuth2TokenForApp("default", "bob")
	require.NotNil(t, tok)
	assert.Equal(t, "new-access-token", tok.OAuth2.AccessToken)
}

func TestBrowserLaunchCommand(t *testing.T) {
	url := "https://x.com/i/oauth2/authorize?client_id=abc&redirect_uri=http%3A%2F%2Flocalhost%3A8080%2Fcallback&response_type=code&scope=tweet.read+users.read&state=123&code_challenge=xyz&code_challenge_method=S256"

	t.Run("windows keeps the full oauth url as a single argument", func(t *testing.T) {
		cmd, args := browserLaunchCommand("windows", url)

		assert.Equal(t, "rundll32", cmd)
		assert.Equal(t, []string{"url.dll,FileProtocolHandler", url}, args)
	})

	t.Run("darwin uses open", func(t *testing.T) {
		cmd, args := browserLaunchCommand("darwin", url)

		assert.Equal(t, "open", cmd)
		assert.Equal(t, []string{url}, args)
	})

	t.Run("linux uses xdg-open", func(t *testing.T) {
		cmd, args := browserLaunchCommand("linux", url)

		assert.Equal(t, "xdg-open", cmd)
		assert.Equal(t, []string{url}, args)
	})
}

func TestListenerConfigFromRedirectURI(t *testing.T) {
	testCases := []struct {
		name          string
		redirectURI   string
		wantAddresses []string
		wantCallback  string
	}{
		{
			name:          "localhost redirect listens on both loopback families",
			redirectURI:   "http://localhost:8080/callback",
			wantAddresses: []string{"127.0.0.1:8080", "[::1]:8080"},
			wantCallback:  "/callback",
		},
		{
			name:          "ipv4 loopback redirect uses configured host and port",
			redirectURI:   "http://127.0.0.1:9090/oauth/callback",
			wantAddresses: []string{"127.0.0.1:9090"},
			wantCallback:  "/oauth/callback",
		},
		{
			name:          "missing host and port fall back safely",
			redirectURI:   "/callback",
			wantAddresses: []string{"127.0.0.1:8080", "[::1]:8080"},
			wantCallback:  "/callback",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			config, err := listenerConfigFromRedirectURI(tc.redirectURI)
			require.NoError(t, err)
			assert.Equal(t, tc.wantAddresses, config.Addresses)
			assert.Equal(t, tc.wantCallback, config.CallbackPath)
		})
	}
}

func TestRefreshOAuth2TokenPreservesUnnamedTokenWhenUsernameLookupFails(t *testing.T) {
	tokenServer := mockTokenServer(t, "new-access-token", "new-refresh-token")
	defer tokenServer.Close()

	infoServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{},
		})
	}))
	defer infoServer.Close()

	tokenStore, tempDir := createTempTokenStore(t)
	defer os.RemoveAll(tempDir)

	expiredTime := uint64(time.Now().Add(-1 * time.Hour).Unix())
	err := tokenStore.SaveOAuth2TokenForApp("default", "", "old-access", "old-refresh", expiredTime)
	require.NoError(t, err)

	cfg := &config.Config{
		TokenURL: serverURL(tokenServer, "/token"),
		InfoURL:  infoServer.URL,
	}
	a := NewAuth(cfg).WithTokenStore(tokenStore)

	newToken, err := a.RefreshOAuth2Token("")
	require.NoError(t, err)
	assert.Equal(t, "new-access-token", newToken)

	tok := tokenStore.GetOAuth2TokenForApp("default", "")
	require.NotNil(t, tok)
	assert.Equal(t, "new-access-token", tok.OAuth2.AccessToken)
	assert.Nil(t, tokenStore.GetOAuth2TokenForApp("default", "alice"))
}

func TestRefreshOAuth2TokenMigratesUnnamedTokenWhenUsernameLookupSucceeds(t *testing.T) {
	tokenServer := mockTokenServer(t, "new-access-token", "new-refresh-token")
	defer tokenServer.Close()

	infoServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"username": "alice",
			},
		})
	}))
	defer infoServer.Close()

	tokenStore, tempDir := createTempTokenStore(t)
	defer os.RemoveAll(tempDir)

	expiredTime := uint64(time.Now().Add(-1 * time.Hour).Unix())
	err := tokenStore.SaveOAuth2TokenForApp("default", "", "old-access", "old-refresh", expiredTime)
	require.NoError(t, err)

	cfg := &config.Config{
		TokenURL: serverURL(tokenServer, "/token"),
		InfoURL:  infoServer.URL,
	}
	a := NewAuth(cfg).WithTokenStore(tokenStore)

	newToken, err := a.RefreshOAuth2Token("")
	require.NoError(t, err)
	assert.Equal(t, "new-access-token", newToken)

	assert.Nil(t, tokenStore.GetOAuth2TokenForApp("default", ""))
	tok := tokenStore.GetOAuth2TokenForApp("default", "alice")
	require.NotNil(t, tok)
	assert.Equal(t, "new-access-token", tok.OAuth2.AccessToken)
}

func serverURL(server *httptest.Server, suffix string) string {
	return server.URL + suffix
}

func TestGetValidOAuth2Token(t *testing.T) {
	t.Run("returns a valid token without refreshing", func(t *testing.T) {
		ts, dir := createTempTokenStore(t)
		defer os.RemoveAll(dir)

		future := uint64(time.Now().Add(time.Hour).Unix())
		require.NoError(t, ts.SaveOAuth2TokenForApp("default", "alice", "valid-access", "refresh", future))

		a := NewAuth(&config.Config{}).WithTokenStore(ts)
		tok, err := a.GetValidOAuth2Token("alice")
		require.NoError(t, err)
		assert.Equal(t, "valid-access", tok)
	})

	t.Run("refreshes and persists an expired token", func(t *testing.T) {
		server := mockTokenServer(t, "refreshed-access", "refreshed-refresh")
		defer server.Close()

		ts, dir := createTempTokenStore(t)
		defer os.RemoveAll(dir)

		past := uint64(time.Now().Add(-time.Hour).Unix())
		require.NoError(t, ts.SaveOAuth2TokenForApp("default", "alice", "old-access", "old-refresh", past))

		a := NewAuth(&config.Config{TokenURL: serverURL(server, "/token")}).WithTokenStore(ts)
		tok, err := a.GetValidOAuth2Token("alice")
		require.NoError(t, err)
		assert.Equal(t, "refreshed-access", tok)

		stored := ts.GetOAuth2TokenForApp("default", "alice")
		require.NotNil(t, stored)
		assert.Equal(t, "refreshed-access", stored.OAuth2.AccessToken, "refreshed token must be persisted")
	})

	t.Run("errors without launching the browser when no token exists", func(t *testing.T) {
		ts, dir := createTempTokenStore(t)
		defer os.RemoveAll(dir)

		a := NewAuth(&config.Config{}).WithTokenStore(ts)

		// Must return promptly with an error rather than blocking on the
		// interactive OAuth2 browser flow.
		done := make(chan error, 1)
		go func() { _, err := a.GetValidOAuth2Token(""); done <- err }()

		select {
		case err := <-done:
			require.Error(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("GetValidOAuth2Token blocked; it must not launch the browser flow")
		}
	})

	t.Run("refreshes a token that is still valid but within the expiry skew", func(t *testing.T) {
		server := mockTokenServer(t, "skew-access", "skew-refresh")
		defer server.Close()

		ts, dir := createTempTokenStore(t)
		defer os.RemoveAll(dir)

		// Expires in 10s — still "valid" by the raw clock, but inside the 30s skew.
		soon := uint64(time.Now().Add(10 * time.Second).Unix())
		require.NoError(t, ts.SaveOAuth2TokenForApp("default", "alice", "old-access", "old-refresh", soon))

		a := NewAuth(&config.Config{TokenURL: serverURL(server, "/token")}).WithTokenStore(ts)
		tok, err := a.GetValidOAuth2Token("alice")
		require.NoError(t, err)
		assert.Equal(t, "skew-access", tok, "near-expiry token should be proactively refreshed")
	})
}

func TestForceRefreshOAuth2Token(t *testing.T) {
	server := mockTokenServer(t, "forced-access", "forced-refresh")
	defer server.Close()

	ts, dir := createTempTokenStore(t)
	defer os.RemoveAll(dir)

	// Token is NOT expired; a normal GetValidOAuth2Token would return it as-is.
	future := uint64(time.Now().Add(time.Hour).Unix())
	require.NoError(t, ts.SaveOAuth2TokenForApp("default", "alice", "old-access", "old-refresh", future))

	a := NewAuth(&config.Config{TokenURL: serverURL(server, "/token")}).WithTokenStore(ts)

	// Sanity: the non-forced path returns the cached token.
	cached, err := a.GetValidOAuth2Token("alice")
	require.NoError(t, err)
	assert.Equal(t, "old-access", cached)

	// Forced refresh ignores the local expiry and mints a new token.
	forced, err := a.ForceRefreshOAuth2Token("alice")
	require.NoError(t, err)
	assert.Equal(t, "forced-access", forced)

	stored := ts.GetOAuth2TokenForApp("default", "alice")
	require.NotNil(t, stored)
	assert.Equal(t, "forced-access", stored.OAuth2.AccessToken, "forced refresh must be persisted")
}

// mockTokenServerNoExpiry returns a refresh response WITHOUT expires_in, so the
// resulting oauth2.Token has a zero Expiry.
func mockTokenServerNoExpiry(t *testing.T, accessToken, refreshToken string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token":  accessToken,
			"token_type":    "Bearer",
			"refresh_token": refreshToken,
		})
	}))
}

func TestSaveOAuth2TokenZeroExpiryRefreshesAgain(t *testing.T) {
	server := mockTokenServerNoExpiry(t, "no-expiry-access", "no-expiry-refresh")
	defer server.Close()

	ts, dir := createTempTokenStore(t)
	defer os.RemoveAll(dir)

	past := uint64(time.Now().Add(-time.Hour).Unix())
	require.NoError(t, ts.SaveOAuth2TokenForApp("default", "alice", "old-access", "old-refresh", past))

	a := NewAuth(&config.Config{TokenURL: serverURL(server, "/token")}).WithTokenStore(ts)

	tok, err := a.GetValidOAuth2Token("alice")
	require.NoError(t, err)
	assert.Equal(t, "no-expiry-access", tok)

	// A provider that returns no expiry must be stored as 0, not a far-future
	// timestamp, so the next call refreshes again instead of serving a stale token.
	stored := ts.GetOAuth2TokenForApp("default", "alice")
	require.NotNil(t, stored)
	assert.Equal(t, uint64(0), stored.OAuth2.ExpirationTime, "zero provider expiry must persist as 0")
}

func TestOAuth2AuthStyle(t *testing.T) {
	// Confidential client (has a secret) -> HTTP Basic auth header.
	withSecret := &Auth{clientSecret: "secret"}
	assert.Equal(t, oauth2.AuthStyleInHeader, withSecret.oauth2AuthStyle())
	// Public client (no secret) -> client_id in the request body.
	noSecret := &Auth{clientSecret: ""}
	assert.Equal(t, oauth2.AuthStyleInParams, noSecret.oauth2AuthStyle())
}

func TestParseHeadlessAuthCode(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		wantState string
		wantCode  string
		wantErr   bool
	}{
		{"bare code", "abc123", "", "abc123", false},
		{"full redirect url", "http://localhost:8080/callback?state=S&code=abc123", "S", "abc123", false},
		{"query string only", "state=S&code=abc123", "S", "abc123", false},
		{"surrounding whitespace", "  http://localhost:8080/callback?code=xyz&state=S  ", "S", "xyz", false},
		{"no state in url is accepted", "http://localhost:8080/callback?code=onlycode", "S", "onlycode", false},
		{"state mismatch rejected", "http://localhost:8080/callback?state=OTHER&code=abc", "S", "", true},
		{"empty input", "   ", "", "", true},
		{"code key present but empty", "state=S&code=", "S", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseHeadlessAuthCode(tc.input, tc.wantState)
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantCode, got)
		})
	}
}

// TestHeadlessLoginExchangesPastedCode verifies the headless handle exposes the
// authorize URL, then exchanges a pasted code and persists the token -- with no
// browser and no callback listener.
func TestHeadlessLoginExchangesPastedCode(t *testing.T) {
	server := mockTokenServer(t, "headless-access", "headless-refresh")
	defer server.Close()

	tokenStore, tempDir := createTempTokenStore(t)
	defer os.RemoveAll(tempDir)
	tokenStore.AddApp("my-app", "client-id", "client-secret")

	cfg := &config.Config{
		AuthURL:     "https://x.com/i/oauth2/authorize",
		TokenURL:    server.URL + "/token",
		RedirectURI: "http://localhost:8080/callback",
	}
	a := NewAuth(cfg).WithTokenStore(tokenStore).WithAppName("my-app")

	hl, err := a.StartHeadlessLogin("alice")
	require.NoError(t, err)
	assert.Contains(t, hl.AuthURL(), "code_challenge=")
	assert.Equal(t, "http://localhost:8080/callback", hl.RedirectURI())

	tok, err := hl.Complete("test-auth-code")
	require.NoError(t, err)
	assert.Equal(t, "headless-access", tok)

	stored := tokenStore.GetOAuth2TokenForApp("my-app", "alice")
	require.NotNil(t, stored)
	assert.Equal(t, "headless-access", stored.OAuth2.AccessToken)
	assert.Equal(t, "headless-refresh", stored.OAuth2.RefreshToken)
}

// TestHeadlessLoginRejectsStateMismatch verifies a pasted redirect URL whose
// state does not match the login attempt is rejected before any token exchange.
func TestHeadlessLoginRejectsStateMismatch(t *testing.T) {
	server := mockTokenServer(t, "should-not-be-used", "nope")
	defer server.Close()

	tokenStore, tempDir := createTempTokenStore(t)
	defer os.RemoveAll(tempDir)
	tokenStore.AddApp("my-app", "client-id", "client-secret")

	cfg := &config.Config{
		AuthURL:     "https://x.com/i/oauth2/authorize",
		TokenURL:    server.URL + "/token",
		RedirectURI: "http://localhost:8080/callback",
	}
	a := NewAuth(cfg).WithTokenStore(tokenStore).WithAppName("my-app")

	hl, err := a.StartHeadlessLogin("alice")
	require.NoError(t, err)

	_, err = hl.Complete("http://localhost:8080/callback?state=bogus&code=abc")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "state mismatch")
}

// rotatingTokenServer behaves like X: each refresh token is single-use, and
// every successful refresh issues a new one.
func rotatingTokenServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var mu sync.Mutex
	valid := "rt-0"
	var refreshes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		mu.Lock()
		defer mu.Unlock()
		if r.PostForm.Get("refresh_token") != valid {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"error": "invalid_request"})
			return
		}
		n := refreshes.Add(1)
		valid = fmt.Sprintf("rt-%d", n)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token":  fmt.Sprintf("at-%d", n),
			"token_type":    "Bearer",
			"expires_in":    3600,
			"refresh_token": valid,
		})
	}))
	return server, &refreshes
}

// newProcessAuth simulates a separate xurl process: its own in-memory store
// loaded from the shared file.
func newProcessAuth(t *testing.T, filePath, tokenURL string) *Auth {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("cross-process locking is not implemented on Windows")
	}
	t.Setenv("HOME", t.TempDir())
	ts := &store.TokenStore{Apps: make(map[string]*store.App), FilePath: filePath}
	require.NoError(t, ts.Reload())
	return NewAuth(&config.Config{TokenURL: tokenURL}).WithTokenStore(ts)
}

func TestConcurrentProcessesShareOneRefresh(t *testing.T) {
	server, refreshes := rotatingTokenServer(t)
	defer server.Close()

	seed, dir := createTempTokenStore(t)
	defer os.RemoveAll(dir)
	expired := uint64(time.Now().Add(-time.Hour).Unix())
	require.NoError(t, seed.SaveOAuth2TokenForApp("default", "alice", "at-0", "rt-0", expired))

	procs := make([]*Auth, 8)
	for i := range procs {
		procs[i] = newProcessAuth(t, seed.FilePath, serverURL(server, "/token"))
	}

	var wg sync.WaitGroup
	errs := make([]error, len(procs))
	for i, a := range procs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = a.GetValidOAuth2Token("alice")
		}()
	}
	wg.Wait()

	for _, err := range errs {
		assert.NoError(t, err)
	}
	assert.Equal(t, int32(1), refreshes.Load(), "the rotated token must be reused, not refreshed again")
}

func TestForceRefreshReusesTokenRotatedByAnotherProcess(t *testing.T) {
	server, refreshes := rotatingTokenServer(t)
	defer server.Close()

	seed, dir := createTempTokenStore(t)
	defer os.RemoveAll(dir)
	future := uint64(time.Now().Add(time.Hour).Unix())
	require.NoError(t, seed.SaveOAuth2TokenForApp("default", "alice", "at-0", "rt-0", future))

	stale := newProcessAuth(t, seed.FilePath, serverURL(server, "/token"))
	other := newProcessAuth(t, seed.FilePath, serverURL(server, "/token"))

	_, err := other.ForceRefreshOAuth2Token("alice")
	require.NoError(t, err)

	// The stale process gets a 401 for at-0; its forced refresh must pick up
	// at-1 instead of spending the already-rotated rt-0.
	tok, err := stale.ForceRefreshOAuth2Token("alice")
	require.NoError(t, err)
	assert.Equal(t, "at-1", tok)
	assert.Equal(t, int32(1), refreshes.Load())
}

func TestLoginIfNeededUsesTokenFromAnotherProcess(t *testing.T) {
	seed, dir := createTempTokenStore(t)
	defer os.RemoveAll(dir)
	require.NoError(t, seed.SetDefaultApp("default"))

	waiting := newProcessAuth(t, seed.FilePath, "http://unused/token")

	// While this process waited for the lock, another one finished the login.
	future := uint64(time.Now().Add(time.Hour).Unix())
	require.NoError(t, seed.SaveOAuth2TokenForApp("default", "alice", "at-other", "rt-other", future))

	orig := openBrowserFunc
	openBrowserFunc = func(string) error { t.Fatal("browser must not open"); return nil }
	defer func() { openBrowserFunc = orig }()

	tok, err := waiting.LoginIfNeeded("")
	require.NoError(t, err)
	assert.Equal(t, "at-other", tok)
}
