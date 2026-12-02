package capture

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
)

type capturedAuth struct {
	mu        sync.Mutex
	log       *slog.Logger
	base      *url.URL
	observed  []string
	onAPI     map[string]bool
	hosts     map[string]string
	email     string
	csrfToken string
}

// newCapturedAuth builds a collector that recognizes requests to baseURL.
func newCapturedAuth(baseURL string, log *slog.Logger) *capturedAuth {
	base := strings.TrimSpace(baseURL)
	if base == "" {
		base = defaultAPIBase
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		u = nil
	}
	return &capturedAuth{log: log, base: u, onAPI: map[string]bool{}, hosts: map[string]string{}}
}

// logf writes a capture diagnostic through the configured logger.
func (a *capturedAuth) logf(format string, args ...any) {
	if a.log != nil {
		a.log.Info(fmt.Sprintf(format, args...))
	}
}

func (a *capturedAuth) handle(method string, params json.RawMessage) {
	if method != "Network.requestWillBeSent" {
		return
	}
	var ev struct {
		Request struct {
			URL      string `json:"url"`
			PostData string `json:"postData"`
		} `json:"request"`
	}
	if err := json.Unmarshal(params, &ev); err != nil {
		return
	}
	a.observe(ev.Request.URL)
	a.observe(ev.Request.PostData)
}

// observe reads credentials from a URL or from an encoded request body.
func (a *capturedAuth) observe(raw string) {
	if raw == "" {
		return
	}
	q := captureParams(raw)
	if q == nil {
		return
	}
	token := strings.TrimSpace(q.Get("access_token"))
	mailbox := strings.TrimSpace(q.Get("email"))
	csrf := strings.TrimSpace(q.Get("csrf_token"))
	onAPI := a.apiRequest(raw)
	host := requestHost(raw)

	a.mu.Lock()
	added := false
	if token != "" {
		if a.onAPI == nil {
			a.onAPI = map[string]bool{}
		}
		if a.hosts == nil {
			a.hosts = map[string]string{}
		}
		if !a.seen(token) {
			a.observed = append(a.observed, token)
			a.hosts[token] = host
			added = true
		}
		if onAPI {
			a.onAPI[token] = true
		}
	}
	if a.email == "" && mailbox != "" {
		a.email = mailbox
	}
	if a.csrfToken == "" && csrf != "" {
		a.csrfToken = csrf
	}
	a.mu.Unlock()
	if added {
		a.logf("capture: access token candidate from %s (%d chars)", host, len(token))
	}
}

// requestHost names where a candidate token was observed, for diagnostics.
func requestHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "a request body"
	}
	return u.Host + u.Path
}

// hostSummary describes the distinct sources of the collected tokens.
func (a *capturedAuth) hostSummary() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	seen := make(map[string]bool, len(a.hosts))
	hosts := make([]string, 0, len(a.hosts))
	for _, host := range a.hosts {
		if host == "" || seen[host] {
			continue
		}
		seen[host] = true
		hosts = append(hosts, host)
	}
	if len(hosts) == 0 {
		return "none"
	}
	return strings.Join(hosts, ", ")
}

// hostSource names where a token was observed, for the success log.
func (a *capturedAuth) hostSource(token string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if host := a.hosts[token]; host != "" {
		return host
	}
	return "unknown source"
}

// seen reports whether token is already collected. Callers hold a.mu.
func (a *capturedAuth) seen(token string) bool {
	for _, existing := range a.observed {
		if existing == token {
			return true
		}
	}
	return false
}

// apiRequest reports whether raw is a call to the configured mail API.
func (a *capturedAuth) apiRequest(raw string) bool {
	if a.base == nil {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	if !strings.EqualFold(u.Host, a.base.Host) {
		return false
	}
	basePath := strings.TrimRight(a.base.Path, "/")
	if basePath == "" {
		return true
	}
	return u.Path == basePath || strings.HasPrefix(u.Path, basePath+"/")
}

// guestToken reports whether a token belongs to a signed-out visitor.
func guestToken(token string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(token)), "anonym.")
}

// tokens returns the observed tokens in the order they are worth trying: the
// newest signed-in token seen on the mail API first, then other signed-in
// tokens, then guest tokens as a last resort.
func (a *capturedAuth) tokens() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var realAPI, realOther, guestAPI, guestOther []string
	seen := make(map[string]bool, len(a.observed))
	for i := len(a.observed) - 1; i >= 0; i-- {
		token := a.observed[i]
		if seen[token] {
			continue
		}
		seen[token] = true
		switch {
		case guestToken(token) && a.onAPI[token]:
			guestAPI = append(guestAPI, token)
		case guestToken(token):
			guestOther = append(guestOther, token)
		case a.onAPI[token]:
			realAPI = append(realAPI, token)
		default:
			realOther = append(realOther, token)
		}
	}
	out := make([]string, 0, len(a.observed))
	out = append(out, realAPI...)
	out = append(out, realOther...)
	out = append(out, guestAPI...)
	out = append(out, guestOther...)
	return out
}

// token is the most promising collected token, or "" before any arrives.
func (a *capturedAuth) token() string {
	tokens := a.tokens()
	if len(tokens) == 0 {
		return ""
	}
	return tokens[0]
}

func (a *capturedAuth) mailbox() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.email
}

func (a *capturedAuth) csrf() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.csrfToken
}

// captureParams parses credentials out of a URL query or a form body.
func captureParams(raw string) url.Values {
	if u, err := url.Parse(raw); err == nil && u.Scheme != "" {
		return u.Query()
	}
	if q, err := url.ParseQuery(raw); err == nil && len(q) > 0 {
		return q
	}
	return nil
}

// Capture opens a debuggable browser, waits for the user to sign in, and reads
// the session out of the browser's own traffic. opts.In is shared with the
// caller so that a fallback import never loses buffered input.
//
// It returns an error wrapping ErrUnavailable when the session could not be
// captured; the caller then falls back to manual JSON import.
