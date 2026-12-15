package api

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/xdevplatform/xurl/auth"
	"github.com/xdevplatform/xurl/config"
	xurlErrors "github.com/xdevplatform/xurl/errors"
	"github.com/xdevplatform/xurl/version"
)

// RequestOptions contains common options for API requests
type RequestOptions struct {
	Method         string
	Endpoint       string
	Headers        []string
	Data           string
	AuthType       string
	Username       string
	Verbose        bool
	Trace          bool
	MaxRetries     int
	IdempotencyKey string
}

const (
	idempotencyKeyHeader       = "Idempotency-Key"
	idempotencyConflictProblem = "https://api.x.com/2/problems/idempotency-conflict"
	maxIdempotencyKeyLen       = 255
)

// ValidateIdempotencyKey checks that key is 1-255 visible ASCII characters
// (0x21..0x7E), matching the X API gateway contract.
func ValidateIdempotencyKey(key string) error {
	if len(key) == 0 || len(key) > maxIdempotencyKeyLen {
		return xurlErrors.NewError(
			xurlErrors.ErrTypeHTTP,
			fmt.Sprintf("invalid idempotency key: must be 1-%d visible ASCII characters", maxIdempotencyKeyLen),
			nil,
		)
	}
	for i := 0; i < len(key); i++ {
		b := key[i]
		if b < 0x21 || b > 0x7E {
			return xurlErrors.NewError(
				xurlErrors.ErrTypeHTTP,
				fmt.Sprintf("invalid idempotency key: must be 1-%d visible ASCII characters", maxIdempotencyKeyLen),
				nil,
			)
		}
	}
	return nil
}

// GenerateIdempotencyKey generates a random RFC 4122 UUIDv4 suitable for use as
// an Idempotency-Key header value.
func GenerateIdempotencyKey() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func hasHeader(headers []string, name string) bool {
	for _, h := range headers {
		parts := strings.SplitN(h, ":", 2)
		if len(parts) == 2 && strings.EqualFold(strings.TrimSpace(parts[0]), name) {
			return true
		}
	}
	return false
}

// MultipartOptions contains options specific to multipart requests
type MultipartOptions struct {
	RequestOptions
	FormFields map[string]string
	FileField  string
	FilePath   string
	FileName   string
	FileData   []byte
}

// Client is an interface for API clients
type Client interface {
	BuildRequest(requestOptions RequestOptions) (*http.Request, error)
	BuildMultipartRequest(options MultipartOptions) (*http.Request, error)
	SendRequest(options RequestOptions) (json.RawMessage, error)
	StreamRequest(options RequestOptions) error
	SendMultipartRequest(options MultipartOptions) (json.RawMessage, error)
}

// ApiClient handles API requests
type ApiClient struct {
	url    string
	client *http.Client
	auth   *auth.Auth
	// allowUnauthenticated lets a request proceed with no Authorization header
	// when no credentials can be resolved. It is meant for library/test usage
	// that deliberately talks to an endpoint requiring no auth; production
	// clients leave it false so a missing credential surfaces as a clear auth
	// error instead of a confusing server-side 401.
	allowUnauthenticated bool
	sleep                func(time.Duration)
	now                  func() time.Time
}

// NewApiClient creates a new ApiClient
func NewApiClient(config *config.Config, auth *auth.Auth) *ApiClient {
	return &ApiClient{
		url:    config.APIBaseURL,
		client: &http.Client{Timeout: 30 * time.Second},
		auth:   auth,
	}
}

// BuildRequest builds an HTTP request
func (c *ApiClient) BuildRequest(requestOptions RequestOptions) (*http.Request, error) {
	httpMethod := strings.ToUpper(requestOptions.Method)

	var body io.Reader
	contentType := ""

	if requestOptions.Data != "" && (httpMethod == "POST" || httpMethod == "PUT" || httpMethod == "PATCH") {
		body = bytes.NewBufferString(requestOptions.Data)

		var js json.RawMessage
		if json.Unmarshal([]byte(requestOptions.Data), &js) == nil {
			contentType = "application/json"
		} else {
			contentType = "application/x-www-form-urlencoded"
		}
	}

	req, err := c.buildBaseRequest(
		requestOptions.Method,
		requestOptions.Endpoint,
		body,
		contentType,
		requestOptions.Headers,
		requestOptions.AuthType,
		requestOptions.Username,
		requestOptions.Trace,
	)
	if err != nil {
		return nil, err
	}
	if requestOptions.IdempotencyKey != "" {
		if err := ValidateIdempotencyKey(requestOptions.IdempotencyKey); err != nil {
			return nil, err
		}
		if req.Header.Get(idempotencyKeyHeader) == "" {
			req.Header.Set(idempotencyKeyHeader, requestOptions.IdempotencyKey)
		}
	}
	return req, nil
}

// BuildMultipartRequest builds an HTTP request with multipart form data
func (c *ApiClient) BuildMultipartRequest(options MultipartOptions) (*http.Request, error) {
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	// Handle file from path
	if options.FileField != "" && options.FilePath != "" {
		file, err := os.Open(options.FilePath)
		if err != nil {
			return nil, xurlErrors.NewIOError(fmt.Errorf("error opening file: %v", err))
		}
		defer file.Close()

		part, err := writer.CreateFormFile(options.FileField, filepath.Base(options.FilePath))
		if err != nil {
			return nil, xurlErrors.NewIOError(fmt.Errorf("error creating form file: %v", err))
		}

		if _, err := io.Copy(part, file); err != nil {
			return nil, xurlErrors.NewIOError(fmt.Errorf("error copying file content: %v", err))
		}
	} else if options.FileField != "" && len(options.FileData) > 0 { // Handle file from buffer
		part, err := writer.CreateFormFile(options.FileField, options.FileName)
		if err != nil {
			return nil, xurlErrors.NewIOError(fmt.Errorf("error creating form file: %v", err))
		}

		if _, err := part.Write(options.FileData); err != nil {
			return nil, xurlErrors.NewIOError(fmt.Errorf("error writing file data: %v", err))
		}
	}

	for key, value := range options.FormFields {
		if err := writer.WriteField(key, value); err != nil {
			return nil, xurlErrors.NewIOError(fmt.Errorf("error writing form field: %v", err))
		}
	}

	if err := writer.Close(); err != nil {
		return nil, xurlErrors.NewIOError(fmt.Errorf("error closing multipart writer: %v", err))
	}

	// Use the common base request builder with the multipart content type
	return c.buildBaseRequest(
		options.Method,
		options.Endpoint,
		body,
		writer.FormDataContentType(),
		options.Headers,
		options.AuthType,
		options.Username,
		options.Trace,
	)
}

// SendRequest sends an HTTP request, optionally retrying 429, 503, and
// in-flight 409 idempotency-conflict responses when options.MaxRetries > 0.
// When MaxRetries > 0 on a POST request and no Idempotency-Key was provided, a
// single UUIDv4 key is generated and reused across all retry attempts.
func (c *ApiClient) SendRequest(options RequestOptions) (json.RawMessage, error) {
	if options.IdempotencyKey != "" {
		if err := ValidateIdempotencyKey(options.IdempotencyKey); err != nil {
			return nil, err
		}
	} else if options.MaxRetries > 0 &&
		strings.EqualFold(options.Method, "POST") &&
		!hasHeader(options.Headers, idempotencyKeyHeader) {
		key, err := GenerateIdempotencyKey()
		if err != nil {
			return nil, xurlErrors.NewHTTPError(fmt.Errorf("failed to generate idempotency key: %w", err))
		}
		options.IdempotencyKey = key
	}

	resp, err := c.doWithRetry(
		c.client,
		options.MaxRetries,
		func() (*http.Request, error) { return c.BuildRequest(options) },
		func(req *http.Request) { c.logRequest(req, options.Verbose) },
	)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	return c.processResponse(resp, options.Verbose)
}

func (c *ApiClient) doWithRetry(
	httpClient *http.Client,
	maxRetries int,
	build func() (*http.Request, error),
	logReq func(*http.Request),
) (*http.Response, error) {
	if maxRetries < 0 {
		maxRetries = 0
	}

	for attempt := 0; ; attempt++ {
		req, err := build()
		if err != nil {
			return nil, err
		}

		if logReq != nil {
			logReq(req)
		}

		resp, err := httpClient.Do(req)
		if err != nil {
			return nil, xurlErrors.NewHTTPError(err)
		}

		if attempt < maxRetries && isRetryableResponse(resp) {
			delay := retryDelay(resp, attempt, c.currentTime())
			reqID := responseRequestID(resp)
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()

			if reqID != "" {
				fmt.Fprintf(
					os.Stderr,
					"Retrying in %s (attempt %d/%d, status %d, request-id: %s)\n",
					delay.Round(time.Second),
					attempt+1,
					maxRetries,
					resp.StatusCode,
					reqID,
				)
			} else {
				fmt.Fprintf(
					os.Stderr,
					"Retrying in %s (attempt %d/%d, status %d)\n",
					delay.Round(time.Second),
					attempt+1,
					maxRetries,
					resp.StatusCode,
				)
			}
			c.sleepFor(delay)
			continue
		}

		return resp, nil
	}
}

func (c *ApiClient) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *ApiClient) sleepFor(d time.Duration) {
	if c.sleep != nil {
		c.sleep(d)
		return
	}
	time.Sleep(d)
}

func isRetryableStatus(statusCode int) bool {
	return statusCode == http.StatusTooManyRequests || statusCode == http.StatusServiceUnavailable
}

// isRetryableResponse returns true for 429, 503, and 409 responses whose
// RFC 7807 Problem `type` is `idempotency-conflict` (concurrent duplicate still
// in flight). For non-retryable 409s, the response body is restored intact.
func isRetryableResponse(resp *http.Response) bool {
	if isRetryableStatus(resp.StatusCode) {
		return true
	}
	if resp.StatusCode != http.StatusConflict || resp.Body == nil {
		return false
	}
	const maxInspectBytes = 64 * 1024
	prefix, err := io.ReadAll(io.LimitReader(resp.Body, maxInspectBytes))
	origBody := resp.Body
	resp.Body = struct {
		io.Reader
		io.Closer
	}{
		Reader: io.MultiReader(bytes.NewReader(prefix), origBody),
		Closer: origBody,
	}
	if err != nil {
		return false
	}
	var problem struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(prefix, &problem) != nil {
		return false
	}
	return problem.Type == idempotencyConflictProblem
}

// retryDelay computes how long to wait before retrying a 429/503 response:
// 1. Standard RFC 9110 Retry-After header (delta-seconds or HTTP-date).
// 2. X API rate-limit reset headers on 429: prefers the latest reset among
//    exhausted windows (`*-Remaining: 0`), falling back to the latest valid
//    reset header across 15m and 24h windows.
// 3. Exponential backoff (1s, 2s, 4s, ...) capped at 60s.
func retryDelay(resp *http.Response, attempt int, now time.Time) time.Duration {
	if raw := strings.TrimSpace(resp.Header.Get("Retry-After")); raw != "" {
		if secs, err := strconv.ParseInt(raw, 10, 64); err == nil {
			if secs < 1 {
				secs = 1
			}
			return time.Duration(secs) * time.Second
		}
		if t, err := http.ParseTime(raw); err == nil {
			return ceilSeconds(t.Sub(now))
		}
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		type windowHeaders struct {
			remaining string
			reset     string
		}
		windows := []windowHeaders{
			{remaining: "X-Rate-Limit-Remaining", reset: "X-Rate-Limit-Reset"},
			{remaining: "X-User-Limit-24hour-Remaining", reset: "X-User-Limit-24hour-Reset"},
			{remaining: "X-App-Limit-24hour-Remaining", reset: "X-App-Limit-24hour-Reset"},
		}

		var exhaustedReset int64
		var fallbackReset int64
		for _, w := range windows {
			rawReset := strings.TrimSpace(resp.Header.Get(w.reset))
			if rawReset == "" {
				continue
			}
			epoch, err := strconv.ParseInt(rawReset, 10, 64)
			if err != nil || epoch <= 0 {
				continue
			}
			if epoch > fallbackReset {
				fallbackReset = epoch
			}
			if rawRem := strings.TrimSpace(resp.Header.Get(w.remaining)); rawRem != "" {
				if rem, err := strconv.ParseInt(rawRem, 10, 64); err == nil && rem <= 0 {
					if epoch > exhaustedReset {
						exhaustedReset = epoch
					}
				}
			}
		}

		chosenReset := exhaustedReset
		if chosenReset == 0 {
			chosenReset = fallbackReset
		}
		if chosenReset > 0 {
			return ceilSeconds(time.Unix(chosenReset, 0).Sub(now))
		}
	}

	backoff := time.Second << min(attempt, 6)
	if backoff > 60*time.Second {
		return 60 * time.Second
	}
	return backoff
}

// ceilSeconds rounds d up to the next whole second (minimum 1s) so retries
// never fire before a rate-limit reset boundary.
func ceilSeconds(d time.Duration) time.Duration {
	if d <= time.Second {
		return time.Second
	}
	if rem := d % time.Second; rem > 0 {
		return d - rem + time.Second
	}
	return d
}

func responseRequestID(resp *http.Response) string {
	if resp == nil {
		return ""
	}
	if id := strings.TrimSpace(resp.Header.Get("X-Request-Id")); id != "" {
		return id
	}
	return strings.TrimSpace(resp.Header.Get("X-Transaction-Id"))
}

// SendMultipartRequest sends an HTTP request with multipart form data,
// optionally retrying 429 and 503 responses when options.MaxRetries > 0.
func (c *ApiClient) SendMultipartRequest(options MultipartOptions) (json.RawMessage, error) {
	resp, err := c.doWithRetry(
		c.client,
		options.MaxRetries,
		func() (*http.Request, error) { return c.BuildMultipartRequest(options) },
		func(req *http.Request) { c.logRequest(req, options.Verbose) },
	)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	return c.processResponse(resp, options.Verbose)
}

// StreamRequest sends an HTTP request and streams the response, optionally
// retrying initial connection 429 and 503 responses when options.MaxRetries > 0.
func (c *ApiClient) StreamRequest(options RequestOptions) error {
	streamClient := &http.Client{
		Timeout:   0,
		Transport: c.client.Transport,
	}

	fmt.Printf("\033[1;32mConnecting to streaming endpoint: %s\033[0m\n", options.Endpoint)

	resp, err := c.doWithRetry(
		streamClient,
		options.MaxRetries,
		func() (*http.Request, error) { return c.BuildRequest(options) },
		func(req *http.Request) {
			if options.Verbose {
				fmt.Printf("\033[1;34m> %s\033[0m %s\n", req.Method, req.URL)
				for key, values := range req.Header {
					for _, value := range values {
						fmt.Printf("\033[1;36m> %s\033[0m: %s\n", key, value)
					}
				}
				fmt.Println()
			}
		},
	)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if options.Verbose {
		fmt.Printf("\033[1;31m< %s\033[0m\n", resp.Status)
		for key, values := range resp.Header {
			for _, value := range values {
				fmt.Printf("\033[1;32m< %s\033[0m: %s\n", key, value)
			}
		}
		fmt.Println()
	}

	if resp.StatusCode >= 400 {
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return xurlErrors.NewIOError(err)
		}

		var js json.RawMessage
		if err := json.Unmarshal(body, &js); err != nil {
			return xurlErrors.NewJSONError(err)
		}

		return xurlErrors.NewAPIErrorWithMetadata(js, resp.StatusCode, responseRequestID(resp))
	}

	scanner := bufio.NewScanner(resp.Body)

	const maxScanTokenSize = 1024 * 1024
	buf := make([]byte, maxScanTokenSize)
	scanner.Buffer(buf, maxScanTokenSize)

	fmt.Println("\033[1;32m--- Streaming response started ---\033[0m")
	fmt.Println("\033[1;32m--- Press Ctrl+C to stop ---\033[0m")

	for scanner.Scan() {
		line := scanner.Text()

		if line == "" {
			continue
		}
		// We can't pretty-print streaming responses
		fmt.Println(line)
	}

	if err := scanner.Err(); err != nil {
		if err == bufio.ErrTooLong {
			return xurlErrors.NewIOError(fmt.Errorf("line too long: increase buffer size"))
		}
		return xurlErrors.NewIOError(err)
	}

	fmt.Println("\033[1;32m--- End of stream ---\033[0m")
	return nil
}

// buildBaseRequest creates the base HTTP request with common headers and settings
func (c *ApiClient) buildBaseRequest(method, endpoint string, body io.Reader, contentType string, headers []string, authType, username string, trace bool) (*http.Request, error) {
	httpMethod := strings.ToUpper(method)

	// Build the full URL
	url := endpoint
	if !strings.HasPrefix(strings.ToLower(endpoint), "http") {
		url = c.url
		if !strings.HasSuffix(url, "/") {
			url += "/"
		}
		if strings.HasPrefix(endpoint, "/") {
			url += endpoint[1:]
		} else {
			url += endpoint
		}
	}

	// Create the request
	req, err := http.NewRequest(httpMethod, url, body)
	if err != nil {
		return nil, xurlErrors.NewHTTPError(err)
	}

	// Add headers
	for _, header := range headers {
		parts := strings.SplitN(header, ":", 2)
		if len(parts) == 2 {
			req.Header.Add(strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]))
		}
	}

	// Set content type if provided
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	// Add authorization header if not already set. A failure here is fatal: a
	// request with no usable credentials would only produce a confusing API 401,
	// so surface the real auth error instead. The sole exception is a client that
	// opts into unauthenticated requests (allowUnauthenticated, set only by
	// library/test constructors), where we proceed and let the server decide.
	if req.Header.Get("Authorization") == "" {
		authHeader, err := c.getAuthHeader(httpMethod, url, authType, username)
		if err != nil {
			if !c.allowUnauthenticated {
				return nil, err
			}
		} else {
			req.Header.Add("Authorization", authHeader)
		}
	}

	// Add common headers
	req.Header.Add("User-Agent", "xurl/"+version.Version)

	if trace {
		req.Header.Add("X-B3-Flags", "1")
	}

	return req, nil
}

// GetAuthHeader gets the authorization header for a request
func (c *ApiClient) getAuthHeader(method, url string, authType string, username string) (string, error) {
	if c.auth == nil {
		return "", xurlErrors.NewAuthError("AuthNotSet", errors.New("auth not set"))
	}

	if authType != "" {
		switch strings.ToLower(authType) {
		case "oauth1":
			return c.auth.GetOAuth1Header(method, url, nil)
		case "oauth2":
			return c.auth.GetOAuth2Header(username)
		case "app":
			return c.auth.GetBearerTokenHeader()
		default:
			return "", xurlErrors.NewAuthError("InvalidAuthType", fmt.Errorf("invalid auth type: %s", authType))
		}
	}

	// If no auth type is specified, try to use the first OAuth2 token
	appName := c.auth.AppName()
	token := c.auth.TokenStore.GetFirstOAuth2TokenForApp(appName)
	if token != nil {
		accessToken, err := c.auth.GetOAuth2Header(username)
		if err == nil {
			return accessToken, nil
		}
		// When a specific user was requested (-u/--username), do not silently
		// downgrade to OAuth1 or app-only auth: that hides the failure and
		// would act as a different principal than asked. Surface the error so
		// the caller learns to re-authenticate that account.
		if username != "" {
			return "", err
		}
	}

	// If no OAuth2 token is available, try to use the first OAuth1 token
	token = c.auth.TokenStore.GetOAuth1TokensForApp(appName)
	if token != nil {
		authHeader, err := c.auth.GetOAuth1Header(method, url, nil)
		if err == nil {
			return authHeader, nil
		}
	}

	// If no OAuth1 token is available, try to use the bearer token
	bearerToken, err := c.auth.GetBearerTokenHeader()
	if err == nil {
		return bearerToken, nil
	}

	// If no authentication method is available, return an error
	return "", xurlErrors.NewAuthError("NoAuthMethod", errors.New("no authentication method available"))
}

// logRequest logs request details if verbose mode is enabled
func (c *ApiClient) logRequest(req *http.Request, verbose bool) {
	if verbose {
		fmt.Printf("\033[1;34m> %s\033[0m %s\n", req.Method, req.URL)
		for key, values := range req.Header {
			for _, value := range values {
				fmt.Printf("\033[1;36m> %s\033[0m: %s\n", key, value)
			}
		}
		fmt.Println()
	}
}

// processResponse handles common response processing logic
func (c *ApiClient) processResponse(resp *http.Response, verbose bool) (json.RawMessage, error) {
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, xurlErrors.NewIOError(err)
	}

	if verbose {
		fmt.Printf("\033[1;31m< %s\033[0m\n", resp.Status)
		for key, values := range resp.Header {
			for _, value := range values {
				fmt.Printf("\033[1;32m< %s\033[0m: %s\n", key, value)
			}
		}
		fmt.Println()
	}

	reqID := responseRequestID(resp)

	var js json.RawMessage
	if len(responseBody) > 0 {
		if err := json.Unmarshal(responseBody, &js); err != nil {
			if resp.StatusCode >= 400 {
				if reqID != "" {
					return nil, xurlErrors.NewHTTPError(fmt.Errorf("HTTP error: %s (request-id: %s)", resp.Status, reqID))
				}
				return nil, xurlErrors.NewHTTPError(fmt.Errorf("HTTP error: %s", resp.Status))
			}
			js = json.RawMessage("{}")
		}
	} else {
		js = json.RawMessage("{}")
	}

	if resp.StatusCode >= 400 {
		return nil, xurlErrors.NewAPIErrorWithMetadata(js, resp.StatusCode, reqID)
	}

	return js, nil
}
