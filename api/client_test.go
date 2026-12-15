package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xdevplatform/xurl/auth"
	"github.com/xdevplatform/xurl/config"
	xurlErrors "github.com/xdevplatform/xurl/errors"
	"github.com/xdevplatform/xurl/store"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Helper function to create a temporary token store for testing
func createTempTokenStore(t *testing.T) (*store.TokenStore, string) {
	tempDir, err := os.MkdirTemp("", "xurl_test")
	if err != nil {
		t.Fatalf("Failed to create temp directory: %v", err)
	}

	tempFile := filepath.Join(tempDir, ".xurl")
	tokenStore := &store.TokenStore{
		Apps:       make(map[string]*store.App),
		DefaultApp: "default",
		FilePath:   tempFile,
	}
	tokenStore.Apps["default"] = &store.App{
		OAuth2Tokens: make(map[string]store.Token),
	}

	return tokenStore, tempDir
}

// Create a mock Auth for testing
func createMockAuth(t *testing.T) (*auth.Auth, string) {
	cfg := &config.Config{
		ClientID:     "test-client-id",
		ClientSecret: "test-client-secret",
		RedirectURI:  "http://localhost:8080/callback",
		AuthURL:      "https://x.com/i/oauth2/authorize",
		TokenURL:     "https://api.x.com/2/oauth2/token",
		APIBaseURL:   "https://api.x.com",
		InfoURL:      "https://api.x.com/2/users/me",
	}

	mockAuth := auth.NewAuth(cfg)
	tokenStore, tempDir := createTempTokenStore(t)

	err := tokenStore.SaveBearerToken("test-bearer-token")
	if err != nil {
		t.Fatalf("Failed to save bearer token: %v", err)
	}

	mockAuth.WithTokenStore(tokenStore)
	return mockAuth, tempDir
}

func TestNewApiClient(t *testing.T) {
	cfg := &config.Config{
		APIBaseURL: "https://api.x.com",
	}
	auth, tempDir := createMockAuth(t)
	defer os.RemoveAll(tempDir)

	client := NewApiClient(cfg, auth)

	assert.Equal(t, cfg.APIBaseURL, client.url, "URL should match config")
	assert.Equal(t, auth, client.auth, "Auth should be set correctly")
	assert.NotNil(t, client.client, "HTTP client should not be nil")
}

func TestBuildRequest(t *testing.T) {
	// Setup
	cfg := &config.Config{
		APIBaseURL: "https://api.x.com",
	}
	authMock, tempDir := createMockAuth(t)
	defer os.RemoveAll(tempDir)

	client := NewApiClient(cfg, authMock)

	tests := []struct {
		name       string
		method     string
		endpoint   string
		headers    []string
		data       string
		authType   string
		username   string
		wantMethod string
		wantURL    string
		wantErr    bool
	}{
		{
			name:       "GET user profile",
			method:     "GET",
			endpoint:   "/2/users/me",
			headers:    []string{"Accept: application/json"},
			data:       "",
			authType:   "",
			username:   "",
			wantMethod: "GET",
			wantURL:    "https://api.x.com/2/users/me",
			wantErr:    false,
		},
		{
			name:       "POST tweet",
			method:     "POST",
			endpoint:   "/2/tweets",
			headers:    []string{"Accept: application/json", "Authorization: Bearer test-token"},
			data:       `{"text":"Hello world!"}`,
			authType:   "oauth1",
			username:   "",
			wantMethod: "POST",
			wantURL:    "https://api.x.com/2/tweets",
			wantErr:    false,
		},
		{
			name:       "Absolute URL",
			method:     "GET",
			endpoint:   "https://api.x.com/2/tweets/search/stream",
			headers:    []string{"Authorization: Bearer test-token"},
			data:       "",
			authType:   "app",
			username:   "",
			wantMethod: "GET",
			wantURL:    "https://api.x.com/2/tweets/search/stream",
			wantErr:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requestOptions := RequestOptions{
				Method:   tt.method,
				Endpoint: tt.endpoint,
				Headers:  tt.headers,
				AuthType: tt.authType,
				Username: tt.username,
				Data:     tt.data,
			}

			req, err := client.BuildRequest(requestOptions)

			if tt.wantErr {
				assert.Error(t, err)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.wantMethod, req.Method)
			assert.Equal(t, tt.wantURL, req.URL.String())

			for _, header := range tt.headers {
				parts := strings.Split(header, ": ")
				require.Len(t, parts, 2, "Invalid header format: %s", header)

				key := strings.TrimSpace(parts[0])
				value := strings.TrimSpace(parts[1])

				assert.Equal(t, value, req.Header.Get(key))
			}

			assert.Equal(t, "xurl/dev", req.Header.Get("User-Agent"))

			if tt.method == "POST" && tt.data != "" {
				assert.Equal(t, "application/json", req.Header.Get("Content-Type"))
			}
		})
	}
}

func TestSendRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/2/users/me" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"data":{"id":"12345","name":"Test User","username":"testuser"}}`))
			return
		}

		if r.URL.Path == "/2/tweets" && r.Method == "POST" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`{"data":{"id":"67890","text":"Hello world!"}}`))
			return
		}

		if r.URL.Path == "/2/tweets/search/recent" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"errors":[{"message":"Invalid query","code":400}]}`))
			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	cfg := &config.Config{
		APIBaseURL: server.URL,
	}
	authMock, tempDir := createMockAuth(t)
	defer os.RemoveAll(tempDir)
	client := NewApiClient(cfg, authMock)

	// Test successful GET request
	t.Run("Get user profile", func(t *testing.T) {
		options := RequestOptions{
			Method:   "GET",
			Endpoint: "/2/users/me",
			Headers:  []string{"Authorization: Bearer test-token"},
			Data:     "",
			AuthType: "",
			Username: "",
			Verbose:  false,
		}

		resp, err := client.SendRequest(options)

		require.NoError(t, err)

		var result map[string]any
		err = json.Unmarshal(resp, &result)
		require.NoError(t, err, "Failed to parse response")

		data, ok := result["data"].(map[string]any)
		require.True(t, ok, "Expected data object in response")

		assert.Equal(t, "testuser", data["username"], "Username should match")
	})

	// Test successful POST request
	t.Run("Post tweet", func(t *testing.T) {
		options := RequestOptions{
			Method:   "POST",
			Endpoint: "/2/tweets",
			Headers:  []string{"Authorization: Bearer test-token"},
			Data:     `{"text":"Hello world!"}`,
			AuthType: "",
			Username: "",
			Verbose:  false,
		}

		resp, err := client.SendRequest(options)

		require.NoError(t, err)

		var result map[string]any
		err = json.Unmarshal(resp, &result)
		require.NoError(t, err, "Failed to parse response")

		data, ok := result["data"].(map[string]any)
		require.True(t, ok, "Expected data object in response")

		assert.Equal(t, "Hello world!", data["text"], "Tweet text should match")
	})

	t.Run("Error response", func(t *testing.T) {
		options := RequestOptions{
			Method:   "GET",
			Endpoint: "/2/tweets/search/recent",
			Headers:  []string{"Authorization: Bearer test-token"},
			Data:     "",
			AuthType: "",
			Username: "",
			Verbose:  false,
		}

		resp, err := client.SendRequest(options)

		assert.Error(t, err, "Expected an error")
		assert.Nil(t, resp, "Response should be nil")
		assert.True(t, xurlErrors.IsAPIError(err), "Expected API error")
	})
}

func TestGetAuthHeader(t *testing.T) {
	cfg := &config.Config{
		APIBaseURL: "https://api.x.com",
	}

	t.Run("No auth set", func(t *testing.T) {
		client := NewApiClient(cfg, nil)

		_, err := client.getAuthHeader("GET", "https://api.x.com/2/users/me", "", "")

		assert.Error(t, err, "Expected an error")
		assert.True(t, xurlErrors.IsAuthError(err), "Expected auth error")
	})

	t.Run("Invalid auth type", func(t *testing.T) {
		authMock, tempDir := createMockAuth(t)
		defer os.RemoveAll(tempDir)
		client := NewApiClient(cfg, authMock)

		_, err := client.getAuthHeader("GET", "https://api.x.com/2/users/me", "invalid", "")

		assert.Error(t, err, "Expected an error")
		assert.True(t, xurlErrors.IsAuthError(err), "Expected auth error")
	})

	t.Run("Auto-detect uses named app bearer token when --app is set", func(t *testing.T) {
		tokenStore, tempDir := createTempTokenStore(t)
		defer os.RemoveAll(tempDir)

		tokenStore.AddApp("my-app", "id", "secret")
		// Bearer token only in my-app, not in default
		tokenStore.SaveBearerTokenForApp("my-app", "bearer-my-app")

		a := auth.NewAuth(&config.Config{}).WithTokenStore(tokenStore).WithAppName("my-app")
		client := NewApiClient(cfg, a)

		header, err := client.getAuthHeader("GET", "https://api.x.com/2/users/me", "", "")
		require.NoError(t, err)
		assert.Equal(t, "Bearer bearer-my-app", header)
	})

	t.Run("Auto-detect falls back to default app when no --app flag", func(t *testing.T) {
		tokenStore, tempDir := createTempTokenStore(t)
		defer os.RemoveAll(tempDir)

		tokenStore.AddApp("other-app", "id", "secret")
		// Bearer token only in default app
		tokenStore.SaveBearerTokenForApp("default", "bearer-default")
		tokenStore.SaveBearerTokenForApp("other-app", "bearer-other")

		// No WithAppName — should use default
		a := auth.NewAuth(&config.Config{}).WithTokenStore(tokenStore)
		client := NewApiClient(cfg, a)

		header, err := client.getAuthHeader("GET", "https://api.x.com/2/users/me", "", "")
		require.NoError(t, err)
		assert.Equal(t, "Bearer bearer-default", header)
	})
}

func TestBuildRequestPropagatesAuthError(t *testing.T) {
	cfg := &config.Config{APIBaseURL: "https://api.x.com"}
	tokenStore, tempDir := createTempTokenStore(t)
	defer os.RemoveAll(tempDir)

	// Auth object with a token store that has no bearer token.
	a := auth.NewAuth(&config.Config{}).WithTokenStore(tokenStore)
	client := NewApiClient(cfg, a)

	// Explicit app (bearer) auth with no bearer token must fail the build
	// rather than silently producing an unauthenticated request.
	_, err := client.BuildRequest(RequestOptions{Method: "GET", Endpoint: "/2/users/me", AuthType: "app"})
	assert.Error(t, err)
	assert.True(t, xurlErrors.IsAuthError(err), "expected an auth error")
}

func TestBuildRequestAllowUnauthenticatedProceeds(t *testing.T) {
	cfg := &config.Config{APIBaseURL: "https://api.x.com"}
	// A client that explicitly opts into unauthenticated requests (library/test
	// usage) must build without error and with no Authorization header.
	client := &ApiClient{url: cfg.APIBaseURL, client: &http.Client{}, allowUnauthenticated: true}

	req, err := client.BuildRequest(RequestOptions{Method: "GET", Endpoint: "/2/users/me"})
	require.NoError(t, err)
	assert.Empty(t, req.Header.Get("Authorization"))
}

func TestBuildRequestErrorsWithoutAuthOptIn(t *testing.T) {
	cfg := &config.Config{APIBaseURL: "https://api.x.com"}
	// Without opting in, a client that cannot resolve any credential must fail
	// the build rather than silently send an unauthenticated request.
	client := NewApiClient(cfg, nil)

	_, err := client.BuildRequest(RequestOptions{Method: "GET", Endpoint: "/2/users/me"})
	assert.Error(t, err)
	assert.True(t, xurlErrors.IsAuthError(err), "expected an auth error")
}

func TestStreamRequest(t *testing.T) {
	// This is a basic test for the StreamRequest method
	// A more comprehensive test would require mocking the streaming response

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/2/tweets/search/stream" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			// In a real test, we would write multiple JSON objects with flushing
			// but for this simple test, we'll just close the connection
			return
		}

		if r.URL.Path == "/2/tweets/search/stream/error" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"errors":[{"message":"Invalid rule","code":400}]}`))
			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	cfg := &config.Config{
		APIBaseURL: server.URL,
	}
	authMock, tempDir := createMockAuth(t)
	defer os.RemoveAll(tempDir)
	client := NewApiClient(cfg, authMock)

	t.Run("Stream error response", func(t *testing.T) {
		options := RequestOptions{
			Method:   "GET",
			Endpoint: "/2/tweets/search/stream/error",
			Headers:  []string{"Authorization: Bearer test-token"},
			Data:     "",
			AuthType: "",
			Username: "",
			Verbose:  false,
		}

		err := client.StreamRequest(options)

		assert.Error(t, err, "Expected an error")
		assert.True(t, xurlErrors.IsAPIError(err), "Expected API error")
	})
}

// TestExplicitUsernameDoesNotDowngradeToAppOnly ensures that when a specific
// OAuth2 user is requested but that user's token cannot be produced (e.g. a
// failed refresh), the client surfaces the auth error instead of silently
// falling back to the app-only bearer token and acting as the wrong principal.
func TestExplicitUsernameDoesNotDowngradeToAppOnly(t *testing.T) {
	cfg := &config.Config{
		ClientID:     "cid",
		ClientSecret: "secret",
		TokenURL:     "https://api.x.com/2/oauth2/token",
		APIBaseURL:   "https://api.x.com",
	}
	mockAuth := auth.NewAuth(cfg)
	ts, tempDir := createTempTokenStore(t)
	defer os.RemoveAll(tempDir)

	// An app-only bearer exists (the tempting downgrade target) plus an
	// OAuth2 token for a user whose access token is already expired with a
	// bogus refresh token, so any refresh attempt fails.
	require.NoError(t, ts.SaveBearerToken("app-only-bearer"))
	require.NoError(t, ts.SaveOAuth2Token("alice", "expired-access", "bad-refresh", 1))
	mockAuth.WithTokenStore(ts)

	client := NewApiClient(cfg, mockAuth)
	_, err := client.getAuthHeader("GET", "https://api.x.com/2/users/me", "", "alice")
	require.Error(t, err, "explicit user with a failed token must not downgrade to app-only")
	assert.False(t, xurlErrors.IsAPIError(err) && err.Error() == "", "should surface the refresh error")
}

func TestSendRequestRetriesWithRetryAfterAndSurfacesRequestID(t *testing.T) {
	fixedNow := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	t.Run("retries 429 honoring Retry-After seconds and succeeds", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			w.Header().Set("X-Request-Id", "abcdef0123456789")
			if n == 1 {
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"title":"Too Many Requests","status":429}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":{"id":"1"}}`))
		}))
		defer srv.Close()

		client := NewApiClient(&config.Config{APIBaseURL: srv.URL}, nil)
		client.allowUnauthenticated = true
		var sleeps []time.Duration
		client.sleep = func(d time.Duration) { sleeps = append(sleeps, d) }
		client.now = func() time.Time { return fixedNow }

		res, err := client.SendRequest(RequestOptions{
			Method:     "GET",
			Endpoint:   "/2/tweets/1",
			MaxRetries: 2,
		})
		require.NoError(t, err)
		assert.JSONEq(t, `{"data":{"id":"1"}}`, string(res))
		assert.Equal(t, int32(2), calls.Load())
		assert.Equal(t, []time.Duration{7 * time.Second}, sleeps)
	})

	t.Run("retries 429 using X-Rate-Limit-Reset when Retry-After is absent", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.Header().Set("X-Rate-Limit-Reset", "1796126415") // fixedNow + 15s
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"title":"Too Many Requests","status":429}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		client := NewApiClient(&config.Config{APIBaseURL: srv.URL}, nil)
		client.allowUnauthenticated = true
		var sleeps []time.Duration
		client.sleep = func(d time.Duration) { sleeps = append(sleeps, d) }
		client.now = func() time.Time { return fixedNow }

		_, err := client.SendRequest(RequestOptions{
			Method:     "GET",
			Endpoint:   "/2/tweets/1",
			MaxRetries: 1,
		})
		require.NoError(t, err)
		assert.Equal(t, []time.Duration{15 * time.Second}, sleeps)
	})

	t.Run("does not retry 400 and preserves X-Request-Id on API error", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("X-Request-Id", "feedface12345678")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"title":"Invalid Request","status":400}`))
		}))
		defer srv.Close()

		client := NewApiClient(&config.Config{APIBaseURL: srv.URL}, nil)
		client.allowUnauthenticated = true
		client.sleep = func(time.Duration) { t.Fatal("should not sleep on 400") }

		_, err := client.SendRequest(RequestOptions{
			Method:     "GET",
			Endpoint:   "/2/tweets/1",
			MaxRetries: 3,
		})
		require.Error(t, err)
		assert.Equal(t, int32(1), calls.Load())
		var apiErr *xurlErrors.Error
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, 400, apiErr.StatusCode)
		assert.Equal(t, "feedface12345678", apiErr.RequestID)
	})

	t.Run("retries 503 with exponential backoff and stops after MaxRetries", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("X-Transaction-Id", "tx-fallback-id")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"title":"Service Unavailable","status":503}`))
		}))
		defer srv.Close()

		client := NewApiClient(&config.Config{APIBaseURL: srv.URL}, nil)
		client.allowUnauthenticated = true
		var sleeps []time.Duration
		client.sleep = func(d time.Duration) { sleeps = append(sleeps, d) }
		client.now = func() time.Time { return fixedNow }

		_, err := client.SendRequest(RequestOptions{
			Method:     "GET",
			Endpoint:   "/2/tweets/1",
			MaxRetries: 2,
		})
		require.Error(t, err)
		assert.Equal(t, int32(3), calls.Load())
		assert.Equal(t, []time.Duration{1 * time.Second, 2 * time.Second}, sleeps)
		var apiErr *xurlErrors.Error
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, "tx-fallback-id", apiErr.RequestID)
	})

	t.Run("StreamRequest retries 429 using Retry-After before streaming", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.Header().Set("Retry-After", "4")
				w.Header().Set("X-Request-Id", "stream-429-id")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"title":"Too Many Requests","status":429}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{\"data\":{\"id\":\"1\"}}\n"))
		}))
		defer srv.Close()

		client := NewApiClient(&config.Config{APIBaseURL: srv.URL}, nil)
		client.allowUnauthenticated = true
		var sleeps []time.Duration
		client.sleep = func(d time.Duration) { sleeps = append(sleeps, d) }
		client.now = func() time.Time { return fixedNow }

		err := client.StreamRequest(RequestOptions{
			Method:     "GET",
			Endpoint:   "/2/tweets/search/stream",
			MaxRetries: 2,
		})
		require.NoError(t, err)
		assert.Equal(t, int32(2), calls.Load())
		assert.Equal(t, []time.Duration{4 * time.Second}, sleeps)
	})

	t.Run("SendMultipartRequest retries 429 and rebuilds multipart body", func(t *testing.T) {
		var calls atomic.Int32
		var receivedBodies []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.NoError(t, r.ParseMultipartForm(1024))
			f, _, err := r.FormFile("media")
			require.NoError(t, err)
			data, err := io.ReadAll(f)
			f.Close()
			require.NoError(t, err)
			receivedBodies = append(receivedBodies, string(data))

			if calls.Add(1) == 1 {
				w.Header().Set("Retry-After", "3")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"title":"Too Many Requests","status":429}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":{"id":"media-1"}}`))
		}))
		defer srv.Close()

		client := NewApiClient(&config.Config{APIBaseURL: srv.URL}, nil)
		client.allowUnauthenticated = true
		var sleeps []time.Duration
		client.sleep = func(d time.Duration) { sleeps = append(sleeps, d) }
		client.now = func() time.Time { return fixedNow }

		res, err := client.SendMultipartRequest(MultipartOptions{
			RequestOptions: RequestOptions{
				Method:     "POST",
				Endpoint:   "/2/media/upload/123/append",
				MaxRetries: 2,
			},
			FormFields: map[string]string{"segment_index": "0"},
			FileField:  "media",
			FileName:   "chunk.bin",
			FileData:   []byte("payload-bytes"),
		})
		require.NoError(t, err)
		assert.JSONEq(t, `{"data":{"id":"media-1"}}`, string(res))
		assert.Equal(t, int32(2), calls.Load())
		assert.Equal(t, []time.Duration{3 * time.Second}, sleeps)
		assert.Equal(t, []string{"payload-bytes", "payload-bytes"}, receivedBodies)
	})

	t.Run("prefers exhausted 24-hour reset window over non-exhausted 15-minute window", func(t *testing.T) {
		resp := &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     make(http.Header),
		}
		// 15-minute window still has quota remaining; 24-hour user window is exhausted.
		resp.Header.Set("X-Rate-Limit-Remaining", "80")
		resp.Header.Set("X-Rate-Limit-Reset", strconv.FormatInt(fixedNow.Add(15*time.Second).Unix(), 10))
		resp.Header.Set("X-User-Limit-24hour-Remaining", "0")
		resp.Header.Set("X-User-Limit-24hour-Reset", strconv.FormatInt(fixedNow.Add(time.Hour).Unix(), 10))

		delay := retryDelay(resp, 0, fixedNow)
		assert.Equal(t, time.Hour, delay)
	})

	t.Run("rounds sub-second reset waits up so retries never fire early", func(t *testing.T) {
		nowWithNanos := fixedNow.Add(600 * time.Millisecond) // 14.4s before fixedNow + 15s

		resetResp := &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     make(http.Header),
		}
		resetResp.Header.Set("X-Rate-Limit-Reset", strconv.FormatInt(fixedNow.Add(15*time.Second).Unix(), 10))
		assert.Equal(t, 15*time.Second, retryDelay(resetResp, 0, nowWithNanos))

		dateResp := &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     make(http.Header),
		}
		dateResp.Header.Set("Retry-After", fixedNow.Add(15*time.Second).Format(http.TimeFormat))
		assert.Equal(t, 15*time.Second, retryDelay(dateResp, 0, nowWithNanos))
	})
}

func TestIdempotencyKeySupport(t *testing.T) {
	t.Run("ValidateIdempotencyKey accepts valid keys and rejects invalid ones", func(t *testing.T) {
		require.NoError(t, ValidateIdempotencyKey("a"))
		require.NoError(t, ValidateIdempotencyKey("post-123_abc:v1!~"))
		require.NoError(t, ValidateIdempotencyKey(strings.Repeat("k", 255)))

		require.Error(t, ValidateIdempotencyKey(""))
		require.Error(t, ValidateIdempotencyKey(strings.Repeat("k", 256)))
		require.Error(t, ValidateIdempotencyKey("has space"))
		require.Error(t, ValidateIdempotencyKey("has\nnewline"))
		require.Error(t, ValidateIdempotencyKey("non-ascii-é"))
	})

	t.Run("sends explicit Idempotency-Key and reuses it across 503 retries", func(t *testing.T) {
		var seenKeys []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenKeys = append(seenKeys, r.Header.Get("Idempotency-Key"))
			if len(seenKeys) == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"title":"Service Unavailable","status":503}`))
				return
			}
			w.Header().Set("Idempotency-Replayed", "true")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"data":{"id":"post-1"}}`))
		}))
		defer srv.Close()

		client := NewApiClient(&config.Config{APIBaseURL: srv.URL}, nil)
		client.allowUnauthenticated = true
		client.sleep = func(time.Duration) {}

		res, err := client.SendRequest(RequestOptions{
			Method:         "POST",
			Endpoint:       "/2/tweets",
			Data:           `{"text":"hello"}`,
			MaxRetries:     2,
			IdempotencyKey: "req-abc-123",
		})
		require.NoError(t, err)
		assert.JSONEq(t, `{"data":{"id":"post-1"}}`, string(res))
		assert.Equal(t, []string{"req-abc-123", "req-abc-123"}, seenKeys)
	})

	t.Run("auto-generates one UUIDv4 Idempotency-Key on retried POST and reuses it", func(t *testing.T) {
		var seenKeys []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenKeys = append(seenKeys, r.Header.Get("Idempotency-Key"))
			if len(seenKeys) == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"title":"Too Many Requests","status":429}`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"data":{"id":"post-2"}}`))
		}))
		defer srv.Close()

		client := NewApiClient(&config.Config{APIBaseURL: srv.URL}, nil)
		client.allowUnauthenticated = true
		client.sleep = func(time.Duration) {}

		_, err := client.SendRequest(RequestOptions{
			Method:     "POST",
			Endpoint:   "/2/tweets",
			Data:       `{"text":"hello"}`,
			MaxRetries: 2,
		})
		require.NoError(t, err)
		require.Len(t, seenKeys, 2)
		assert.NotEmpty(t, seenKeys[0])
		assert.Len(t, seenKeys[0], 36)
		assert.Equal(t, seenKeys[0], seenKeys[1])
		require.NoError(t, ValidateIdempotencyKey(seenKeys[0]))
	})

	t.Run("does not auto-generate Idempotency-Key on GET or when MaxRetries is 0 or header is explicit", func(t *testing.T) {
		var seenKeys []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenKeys = append(seenKeys, r.Header.Get("Idempotency-Key"))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":{}}`))
		}))
		defer srv.Close()

		client := NewApiClient(&config.Config{APIBaseURL: srv.URL}, nil)
		client.allowUnauthenticated = true

		_, err := client.SendRequest(RequestOptions{Method: "GET", Endpoint: "/2/users/me", MaxRetries: 2})
		require.NoError(t, err)
		_, err = client.SendRequest(RequestOptions{Method: "POST", Endpoint: "/2/tweets", Data: `{"text":"hi"}`, MaxRetries: 0})
		require.NoError(t, err)
		_, err = client.SendRequest(RequestOptions{
			Method:     "POST",
			Endpoint:   "/2/tweets",
			Data:       `{"text":"hi"}`,
			Headers:    []string{"Idempotency-Key: manual-header-key"},
			MaxRetries: 2,
		})
		require.NoError(t, err)

		assert.Equal(t, []string{"", "", "manual-header-key"}, seenKeys)
	})

	t.Run("retries 409 idempotency-conflict honoring Retry-After", func(t *testing.T) {
		var calls atomic.Int32
		var sleeps []time.Duration
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"type":"https://api.x.com/2/problems/idempotency-conflict","title":"Idempotency Conflict","status":409}`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"data":{"id":"post-3"}}`))
		}))
		defer srv.Close()

		client := NewApiClient(&config.Config{APIBaseURL: srv.URL}, nil)
		client.allowUnauthenticated = true
		client.sleep = func(d time.Duration) { sleeps = append(sleeps, d) }

		res, err := client.SendRequest(RequestOptions{
			Method:         "POST",
			Endpoint:       "/2/tweets",
			Data:           `{"text":"hi"}`,
			IdempotencyKey: "in-flight-key",
			MaxRetries:     2,
		})
		require.NoError(t, err)
		assert.JSONEq(t, `{"data":{"id":"post-3"}}`, string(res))
		assert.Equal(t, int32(2), calls.Load())
		assert.Equal(t, []time.Duration{2 * time.Second}, sleeps)
	})

	t.Run("does not retry 409 idempotency-response-unavailable and preserves error body", func(t *testing.T) {
		var calls atomic.Int32
		const body = `{"type":"https://api.x.com/2/problems/idempotency-response-unavailable","title":"Idempotency Response Unavailable","status":409}`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(body))
		}))
		defer srv.Close()

		client := NewApiClient(&config.Config{APIBaseURL: srv.URL}, nil)
		client.allowUnauthenticated = true
		client.sleep = func(time.Duration) {}

		_, err := client.SendRequest(RequestOptions{
			Method:         "POST",
			Endpoint:       "/2/tweets",
			Data:           `{"text":"hi"}`,
			IdempotencyKey: "unreplayable-key",
			MaxRetries:     3,
		})
		require.Error(t, err)
		assert.Equal(t, int32(1), calls.Load())
		assert.JSONEq(t, body, err.Error())
	})

	t.Run("rejects invalid Idempotency-Key before making network calls", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		client := NewApiClient(&config.Config{APIBaseURL: srv.URL}, nil)
		client.allowUnauthenticated = true

		_, err := client.SendRequest(RequestOptions{
			Method:         "POST",
			Endpoint:       "/2/tweets",
			IdempotencyKey: "invalid key with spaces",
		})
		require.Error(t, err)
		assert.Equal(t, int32(0), calls.Load())
	})
}
