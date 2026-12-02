package mailapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"mexporter/internal/fsutil"
)

const (
	// DefaultBaseURL is the production mail API endpoint.
	DefaultBaseURL   = "https://e.mail.ru/api/v1/"
	defaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0.0.0 Safari/537.36"
	defaultReferer   = "https://e.mail.ru/"
	listTimeout      = 90 * time.Second
	threadTimeout    = 90 * time.Second
	probeTimeout     = 10 * time.Second
	maxRetryPause    = 5 * time.Minute
	maxDownloadTotal = 30 * time.Minute
	maxJSONBytes     = 32 << 20
	maxMessageBytes  = 128 << 20
	maxUIBytes       = 8 << 20
	maxRetries       = 3
	retryFactor      = 3
	errorBodyBytes   = 4 << 10
	// emlHeadBytes is how much of a download is inspected before it is streamed
	// to disk. LooksLikeEml caps its own scan at the same size.
	emlHeadBytes = 16 << 10
)

const defaultRetryBackoff = time.Second

var (
	// ErrAuth means the session expired or was rejected.
	ErrAuth = errors.New("authorization failed (session expired)")
	// ErrRateLimited means the server asked the client to slow down.
	ErrRateLimited = errors.New("rate limited")
	// ErrNotEML means the download response was not an RFC 5322 message, for
	// example an HTML login page. The exporter retries these.
	ErrNotEML = errors.New("response is not an eml message")
	// ErrTooLarge means the message exceeds maxMessageBytes.
	ErrTooLarge = errors.New("message exceeds the download limit")
)

// APIError is a non-authorization error returned by the mail API.
type APIError struct {
	Status int
	Body   string
}

// Error implements error.
func (e *APIError) Error() string {
	return fmt.Sprintf("api status %d: %s", e.Status, e.Body)
}

// RateLimitError carries the server's Retry-After hint while still matching
// ErrRateLimited through errors.Is.
type RateLimitError struct {
	RetryAfter time.Duration
}

// Error implements error.
func (e *RateLimitError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("rate limited (retry after %s)", e.RetryAfter)
	}
	return "rate limited"
}

// Is lets callers keep using errors.Is(err, ErrRateLimited).
func (e *RateLimitError) Is(target error) bool { return target == ErrRateLimited }

// Options configures a Client. BaseURL, Transport and RetryFirstBackoff exist
// for tests and alternate deployments.
type Options struct {
	Email             string
	LegacyToken       string
	Token             string
	CookieHeader      string
	UserAgent         string
	BaseURL           string
	Transport         http.RoundTripper
	RetryFirstBackoff time.Duration
}

// Client talks to the Mail.ru web API used by the VK WorkSpace UI.
type Client struct {
	http              *http.Client
	email             string
	legacyToken       string
	token             string
	cookies           string
	userAgent         string
	baseURL           string
	retryFirstBackoff time.Duration
}

// sharedTransport pools connections for every client. Cloning the default
// transport per client would leak idle pools and repeat TLS handshakes during
// the capture loop, which builds a client per probe.
var sharedTransport = func() http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConns = 100
	t.MaxIdleConnsPerHost = 16
	t.IdleConnTimeout = 90 * time.Second
	return t
}()

// New builds a client. The client retries transient transport failures and
// rate limits internally; callers only handle the final error.
func New(o Options) *Client {
	base := strings.TrimRight(o.BaseURL, "/")
	if base == "" {
		base = strings.TrimRight(DefaultBaseURL, "/")
	}
	ua := o.UserAgent
	if ua == "" {
		ua = defaultUserAgent
	}
	transport := o.Transport
	if transport == nil {
		transport = sharedTransport
	}
	backoff := o.RetryFirstBackoff
	if backoff <= 0 {
		backoff = defaultRetryBackoff
	}
	return &Client{
		http:              &http.Client{Transport: transport},
		email:             o.Email,
		legacyToken:       o.LegacyToken,
		token:             o.Token,
		cookies:           o.CookieHeader,
		userAgent:         ua,
		baseURL:           base,
		retryFirstBackoff: backoff,
	}
}

// buildURL appends credentials and cache busting to an API path.
func (c *Client) buildURL(path string, params url.Values) string {
	q := url.Values{}
	for k, v := range params {
		q[k] = v
	}
	q.Set("email", c.email)
	if c.token != "" {
		q.Set("token", c.token)
	} else {
		q.Set("access_token", c.legacyToken)
	}
	q.Set("htmlencoded", "false")
	q.Set("_", fmt.Sprintf("%d", time.Now().UnixMilli()))
	return c.baseURL + "/" + strings.TrimLeft(path, "/") + "?" + q.Encode()
}

// getBytes performs one bounded GET and classifies HTTP errors.
func (c *Client) getBytes(ctx context.Context, path string, params url.Values, timeout time.Duration, limit int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := c.newGet(ctx, path, params)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http get %s: %w", path, sanitizeTransportError(err))
	}
	// NOERR: the body is read below; a close error cannot change the result.
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, errorBodyBytes))
		// Drain a little more so the connection can be reused; never block on
		// an unbounded error body.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil, classifyHTTP(resp.StatusCode, string(body), retryAfter(resp))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("%s: response exceeds %d bytes", path, limit)
	}
	return raw, nil
}

// newGet builds an authenticated API GET. It never wraps the error with the
// URL: the query carries the session token.
func (c *Client) newGet(ctx context.Context, path string, params url.Values) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.buildURL(path, params), nil)
	if err != nil {
		return nil, errors.New("build request failed")
	}
	req.Header.Set("Cookie", c.cookies)
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Referer", defaultReferer)
	req.Header.Set("Accept", "application/json, text/plain, */*")
	return req, nil
}

// retryAfter parses the Retry-After header in seconds or HTTP-date form.
func retryAfter(resp *http.Response) time.Duration {
	value := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds > 0 {
			return time.Duration(seconds) * time.Second
		}
		return 0
	}
	if when, err := http.ParseTime(value); err == nil {
		if d := time.Until(when); d > 0 {
			return d
		}
	}
	return 0
}

// classifyHTTP maps HTTP status codes to sentinel errors. A 403 is only an
// auth failure when its body is an envelope that says so; otherwise it is a
// plain API error, because the API also uses 403 for CSRF and permission
// problems that a session refresh cannot fix.
func classifyHTTP(code int, body string, wait time.Duration) error {
	switch {
	case code == http.StatusUnauthorized:
		return ErrAuth
	case code == http.StatusForbidden:
		if envelopeSaysAuth(body) {
			return ErrAuth
		}
		return &APIError{Status: code, Body: strings.TrimSpace(body)}
	case code == http.StatusTooManyRequests || code == http.StatusServiceUnavailable:
		return &RateLimitError{RetryAfter: wait}
	case code >= 400:
		return &APIError{Status: code, Body: strings.TrimSpace(body)}
	}
	return nil
}

// envelopeSaysAuth reports whether a 403 body is an envelope-level auth error.
func envelopeSaysAuth(body string) bool {
	var env envelope
	if json.Unmarshal([]byte(body), &env) != nil {
		return false
	}
	return errors.Is(classifyEnvelope(env.Status), ErrAuth)
}

// sanitizeTransportError strips the request URL from transport errors. The
// wrapped *url.Error carries the full URL including token query parameters,
// and these errors end up in logs (REQ-EXPORT-010).
func sanitizeTransportError(err error) error {
	var uerr *url.Error
	if !errors.As(err, &uerr) {
		return err
	}
	if uerr.Err == nil {
		return errors.New(uerr.Op + " request failed")
	}
	return fmt.Errorf("%s: %w", uerr.Op, uerr.Err)
}

// classifyEnvelope maps the API-level status to sentinel errors.
func classifyEnvelope(status flexString) error {
	s := strings.TrimSpace(string(status))
	switch s {
	case "", "ok", "200":
		return nil
	case "401", "403":
		return ErrAuth
	case "429", "503":
		return &RateLimitError{}
	default:
		code, err := strconv.Atoi(s)
		if err != nil || code < 400 {
			code = http.StatusBadRequest
		}
		return &APIError{Status: code, Body: s}
	}
}

type envelope struct {
	Status flexString      `json:"status"`
	Email  string          `json:"email"`
	Body   json.RawMessage `json:"body"`
}

// getJSON performs a GET and decodes the envelope and its body. Transient
// transport and API errors are retried by the client.
func (c *Client) getJSON(ctx context.Context, path string, params url.Values, out any) error {
	var body json.RawMessage
	err := c.retry(ctx, func() error {
		raw, err := c.getBytes(ctx, path, params, listTimeout, maxJSONBytes)
		if err != nil {
			return err
		}
		var env envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			return fmt.Errorf("decode envelope: %w", err)
		}
		if err := classifyEnvelope(env.Status); err != nil {
			return err
		}
		body = env.Body
		return nil
	})
	if err != nil {
		return err
	}
	if out == nil || len(body) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode body: %w", err)
	}
	return nil
}

// retry runs fn with bounded exponential backoff. Authentication errors,
// permanent 4xx responses and caller cancellation are not retried, and the
// final failure is not followed by an unnecessary sleep.
func (c *Client) retry(ctx context.Context, fn func() error) error {
	backoff := c.retryFirstBackoff
	var last error
	for attempt := 1; attempt <= maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := fn()
		if err == nil {
			return nil
		}
		last = err
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if terminalError(err) {
			return err
		}
		if attempt == maxRetries {
			break
		}
		if err := fsutil.SleepCtx(ctx, jitter(retryPause(err, backoff))); err != nil {
			return err
		}
		backoff *= retryFactor
	}
	return last
}

// retryPause chooses the delay before the next attempt: the server-supplied
// Retry-After wins, but both it and the exponential backoff are capped so a
// hostile or broken server cannot stall the run for hours.
func retryPause(err error, backoff time.Duration) time.Duration {
	pause := backoff
	var limited *RateLimitError
	if errors.As(err, &limited) && limited.RetryAfter > 0 {
		pause = limited.RetryAfter
	}
	if pause > maxRetryPause {
		pause = maxRetryPause
	}
	return pause
}

func terminalError(err error) bool {
	if errors.Is(err, ErrAuth) || errors.Is(err, context.Canceled) {
		return true
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status >= 400 && apiErr.Status < 500 && apiErr.Status != http.StatusRequestTimeout && apiErr.Status != http.StatusTooManyRequests
	}
	return false
}

// jitter spreads a retry pause by +/-20% so parallel workers do not retry in
// lockstep.
func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	delta := int64(d) / 5
	if delta <= 0 {
		return d
	}
	return d - time.Duration(delta) + time.Duration(rand.Int64N(delta*2+1)) // #nosec G404 -- retry jitter needs no cryptographic randomness.
}

// listParams builds the shared threads/status/smart query.
func listParams(folderID string, offset, limit int, order Order) url.Values {
	if order != OrderAsc {
		order = OrderDesc
	}
	return url.Values{
		"folder":                       {folderID},
		"limit":                        {fmt.Sprintf("%d", limit)},
		"offset":                       {fmt.Sprintf("%d", offset)},
		"filters":                      {"{}"},
		"sort":                         {fmt.Sprintf(`{"type":"date","order":%q}`, order)},
		"last_modified":                {"1"},
		"force_custom_thread":          {"true"},
		"with_thread_representations":  {"false"},
		"supported_custom_metathreads": {`["tomyself"]`},
		"pinned_limit":                 {"50"},
		"remove_emoji_opts":            {`{"remove_from_sender_name":true,"remove_from_snippet":true,"remove_from_subject":true}`},
	}
}

// webBootstrap is the part of the mail UI bootstrap that this client reads.
type webBootstrap struct {
	UserConfig struct {
		CSRFToken string `json:"authCSRFToken"`
		API       []struct {
			Method string `json:"method"`
			Data   struct {
				Status flexString      `json:"status"`
				Email  string          `json:"email"`
				Body   json.RawMessage `json:"body"`
			} `json:"data"`
		} `json:"api"`
	} `json:"userConfig"`
}

var webBootstrapScript = regexp.MustCompile(`(?s)<script[^>]*id=["']sota\.config["'][^>]*>(.*?)</script>`)

// FetchWebToken reads the web-session token from the mailbox web UI bootstrap.
//
// The current mail UI authorizes API calls with a "token" query parameter that
// the server embeds into the inbox page as a prefetched /api/v1/user/short
// response. Fetching that page needs only the session cookies, so a session
// whose token expired can be refreshed without signing in again.
func (c *Client) FetchWebToken(ctx context.Context) (string, string, error) {
	var token, email string
	err := c.retry(ctx, func() error {
		var err error
		token, email, err = c.fetchWebTokenOnce(ctx)
		return err
	})
	if err != nil {
		return "", "", err
	}
	return token, email, nil
}

// fetchWebTokenOnce performs one bootstrap fetch; FetchWebToken adds retries.
func (c *Client) fetchWebTokenOnce(ctx context.Context) (token, email string, err error) {
	ui, err := c.webUIURL()
	if err != nil {
		return "", "", err
	}
	ctx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ui, nil)
	if err != nil {
		return "", "", fmt.Errorf("build web UI request: %w", err)
	}
	req.Header.Set("Cookie", c.cookies)
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Referer", defaultReferer)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("open web UI: %w", sanitizeTransportError(err))
	}
	// NOERR: the body is read below; a close error cannot change the result.
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, errorBodyBytes))
		return "", "", classifyHTTP(resp.StatusCode, string(body), retryAfter(resp))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxUIBytes+1))
	if err != nil {
		return "", "", fmt.Errorf("read web UI: %w", err)
	}
	if len(raw) > maxUIBytes {
		return "", "", fmt.Errorf("web UI response exceeds %d bytes", maxUIBytes)
	}
	return parseWebBootstrap(raw)
}

// webUIURL turns the API base into the inbox URL that bootstraps the web app.
func (c *Client) webUIURL() (string, error) {
	u, err := url.Parse(c.baseURL)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("web UI url: invalid base %q", c.baseURL)
	}
	u.Path = "/inbox/"
	u.RawQuery = "wv=1"
	u.Fragment = ""
	return u.String(), nil
}

// parseWebBootstrap extracts the user/short token and address from the page.
func parseWebBootstrap(html []byte) (token, email string, err error) {
	m := webBootstrapScript.FindSubmatch(html)
	if len(m) < 2 {
		return "", "", errors.New("web UI bootstrap not found")
	}
	var cfg webBootstrap
	if err := json.Unmarshal(m[1], &cfg); err != nil {
		return "", "", fmt.Errorf("decode web UI bootstrap: %w", err)
	}
	for _, entry := range cfg.UserConfig.API {
		if entry.Method != "/api/v1/user/short" {
			continue
		}
		var body struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(entry.Data.Body, &body); err != nil {
			return "", "", fmt.Errorf("decode user/short body: %w", err)
		}
		token = strings.TrimSpace(body.Token)
		email = strings.TrimSpace(entry.Data.Email)
		if token == "" {
			return "", "", errors.New("web UI bootstrap has no token")
		}
		return token, email, nil
	}
	return "", "", errors.New("web UI bootstrap has no user/short response")
}

// getEnvelope performs a retried GET and returns the decoded envelope.
func (c *Client) getEnvelope(ctx context.Context, path string, params url.Values, timeout time.Duration, limit int64) (envelope, error) {
	var env envelope
	err := c.retry(ctx, func() error {
		raw, err := c.getBytes(ctx, path, params, timeout, limit)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return fmt.Errorf("decode envelope: %w", err)
		}
		return classifyEnvelope(env.Status)
	})
	if err != nil {
		return envelope{}, err
	}
	return env, nil
}

// Probe checks the credentials with the cheapest list call and returns the
// canonical mailbox address the API resolved them to. The address is empty
// when the response does not report one.
func (c *Client) Probe(ctx context.Context) (string, error) {
	env, err := c.getEnvelope(ctx, "threads/status/smart", listParams("0", 0, 1, OrderDesc), probeTimeout, maxJSONBytes)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(env.Email), nil
}

// Folders returns the complete folder tree.
func (c *Client) Folders(ctx context.Context) ([]Folder, error) {
	var body ListBody
	if err := c.getJSON(ctx, "threads/status/smart", listParams("0", 0, 1, OrderDesc), &body); err != nil {
		return nil, fmt.Errorf("list folders: %w", err)
	}
	if len(body.Folders) == 0 {
		return nil, fmt.Errorf("list folders: empty response")
	}
	return body.Folders, nil
}

// ListPage returns one page of threads for a folder.
//
// REQ-EXPORT-001: OrderAsc is used for exports so new mail does not shift offsets.
func (c *Client) ListPage(ctx context.Context, folderID string, offset, limit int, order Order) (*ListBody, error) {
	var body ListBody
	params := listParams(folderID, offset, limit, order)
	if err := c.getJSON(ctx, "threads/status/smart", params, &body); err != nil {
		return nil, fmt.Errorf("list folder %s offset %d: %w", folderID, offset, err)
	}
	return &body, nil
}

// ThreadMessages expands a multi-message thread.
func (c *Client) ThreadMessages(ctx context.Context, threadID string) ([]Message, error) {
	params := url.Values{
		"id":                  {threadID},
		"force_custom_thread": {"true"},
		"use_color_scheme":    {"1"},
	}
	var body struct {
		Messages []Message `json:"messages"`
	}
	ctx, cancel := context.WithTimeout(ctx, threadTimeout)
	defer cancel()
	if err := c.getJSON(ctx, "threads/thread", params, &body); err != nil {
		return nil, fmt.Errorf("expand thread %s: %w", threadID, err)
	}
	return body.Messages, nil
}

// DownloadTo streams the original .eml bytes of one message into w and returns
// its size and SHA-256.
//
// REQ-EXPORT-002: the response is written byte-for-byte; no transcoding. The
// head of the body is inspected first, so a JSON envelope or an HTML page is
// rejected before it reaches the destination: ErrNotEML asks the caller to
// retry, ErrAuth and ErrTooLarge are terminal.
func (c *Client) DownloadTo(ctx context.Context, messageID, folderID string, w io.Writer) (int64, string, error) {
	ctx, cancel := context.WithTimeout(ctx, maxDownloadTotal)
	defer cancel()
	params := url.Values{
		"id":        {messageID},
		"folder_id": {folderID},
	}

	var resp *http.Response
	err := c.retry(ctx, func() error {
		r, err := c.downloadResponse(ctx, params)
		if err != nil {
			return err
		}
		resp = r
		return nil
	})
	if err != nil {
		return 0, "", fmt.Errorf("download %s: %w", messageID, err)
	}
	defer func() { _ = resp.Body.Close() }()

	buf := make([]byte, 64<<10)
	head := make([]byte, 0, emlHeadBytes)
	for len(head) < emlHeadBytes {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			head = append(head, buf[:n]...)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return 0, "", fmt.Errorf("download %s: read: %w", messageID, rerr)
		}
	}
	if len(head) > 0 && head[0] == '{' {
		var env envelope
		if json.Unmarshal(head, &env) == nil {
			if err := classifyEnvelope(env.Status); err != nil {
				return 0, "", fmt.Errorf("download %s: %w", messageID, err)
			}
		}
	}
	if !LooksLikeEml(head) {
		return 0, "", ErrNotEML
	}

	h := sha256.New()
	total := int64(0)
	write := func(p []byte) error {
		total += int64(len(p))
		if total > maxMessageBytes {
			return ErrTooLarge
		}
		if _, err := w.Write(p); err != nil {
			return fmt.Errorf("download %s: write: %w", messageID, err)
		}
		_, _ = h.Write(p)
		return nil
	}
	if err := write(head); err != nil {
		return 0, "", err
	}
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if err := write(buf[:n]); err != nil {
				return 0, "", err
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return 0, "", fmt.Errorf("download %s: read: %w", messageID, rerr)
		}
	}
	return total, hex.EncodeToString(h.Sum(nil)), nil
}

// downloadResponse performs one download request. Status errors are classified
// and their bodies closed, so c.retry can start a fresh attempt.
func (c *Client) downloadResponse(ctx context.Context, params url.Values) (*http.Response, error) {
	req, err := c.newGet(ctx, "messages/message/download", params)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http get download: %w", sanitizeTransportError(err))
	}
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, errorBodyBytes))
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
		return nil, classifyHTTP(resp.StatusCode, string(body), retryAfter(resp))
	}
	return resp, nil
}

// LooksLikeEml checks that the payload starts with a plausible RFC 5322
// header block (one or more `Name: value` lines followed by a blank line).
// It deliberately does not require a particular header or a minimum size:
// valid short messages exist.
func LooksLikeEml(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	head := data
	if len(head) > 16<<10 {
		head = head[:16<<10]
	}
	sep := bytes.Index(head, []byte("\r\n\r\n"))
	if sep < 0 {
		sep = bytes.Index(head, []byte("\n\n"))
	}
	if sep <= 0 {
		return false
	}
	lines := bytes.Split(head[:sep], []byte("\n"))
	headers := 0
	for i, line := range lines {
		line = bytes.TrimSuffix(line, []byte("\r"))
		if len(line) == 0 {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			if i == 0 {
				return false
			}
			continue // folded continuation
		}
		colon := bytes.IndexByte(line, ':')
		if colon <= 0 || !validHeaderName(line[:colon]) {
			return false
		}
		headers++
	}
	return headers > 0
}

func validHeaderName(name []byte) bool {
	for _, c := range name {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0:
		default:
			return false
		}
	}
	return len(name) > 0
}
