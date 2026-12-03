package autopilot

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Secure retrieval (issue #49, issue #51).
//
// The supervisor fetches pages itself (the model never performs raw network
// I/O). The security envelope, enforced here:
//
//   - https-only unless the host is explicitly allowlisted over http
//     (web_research.http_exceptions) — applied to the initial URL;
//   - bounded redirect budget (default 5);
//   - no scheme downgrade below the initial scheme (https -> http blocked);
//   - Authorization headers are stripped on redirect to a different host
//     (no credential leakage);
//   - body capped (default 1 MiB; FetchPolicy.MaxBytes) with truncation flag;
//   - TLS verification always on (InsecureSkipVerify is never set);
//   - per-request context timeout (web_research.timeout_seconds).
//
// Failures are bounded (ResearchFailureClass + capped message).

const webFetchDefaultMaxRedirects = 5

// FetchPolicy is the security envelope for fetch.
type FetchPolicy struct {
	// MaxBytes caps response bodies (default 1 MiB).
	MaxBytes int
	// MaxRedirects caps redirect hops (default 5).
	MaxRedirects int
	// Timeout bounds a single request (DNS + TLS + body).
	Timeout time.Duration
	// HTTPAllowlist holds hosts explicitly allowed over plain http
	// (exact host or host:port, lowercase).
	HTTPAllowlist map[string]struct{}
	// RootCAs optionally overrides the TLS root pool (test seam for
	// httptest servers). Nil (the production default) uses the system
	// roots: TLS verification is always on, never skipped.
	RootCAs *x509.CertPool
}

// defaultFetchPolicy returns the documented defaults.
func defaultFetchPolicy() FetchPolicy {
	return FetchPolicy{
		MaxBytes:      webResearchDefaultFetchMaxBytes,
		MaxRedirects:  webFetchDefaultMaxRedirects,
		Timeout:       webResearchDefaultTimeout * time.Second,
		HTTPAllowlist: map[string]struct{}{},
	}
}

// webResearchPolicy builds the fetch policy from config (defaults applied
// for zero values so a hand-built Config still gets the envelope).
func (c Config) webResearchPolicy() FetchPolicy {
	p := defaultFetchPolicy()
	if c.WebResearch.FetchMaxBytes > 0 {
		p.MaxBytes = c.WebResearch.FetchMaxBytes
	}
	p.Timeout = c.WebResearchTimeout()
	p.HTTPAllowlist = make(map[string]struct{}, len(c.WebResearch.HTTPExceptions))
	for _, exc := range c.WebResearch.HTTPExceptions {
		h := strings.ToLower(strings.TrimSpace(exc))
		if h != "" {
			p.HTTPAllowlist[h] = struct{}{}
		}
	}
	return p
}

// secureFetcher performs GETs under a FetchPolicy. It implements Fetcher.
type secureFetcher struct {
	client *http.Client
	policy FetchPolicy
}

func newSecureFetcher(policy FetchPolicy) *secureFetcher {
	if policy.MaxBytes <= 0 {
		policy.MaxBytes = defaultFetchPolicy().MaxBytes
	}
	if policy.MaxRedirects <= 0 {
		policy.MaxRedirects = webFetchDefaultMaxRedirects
	}
	if policy.Timeout <= 0 {
		policy.Timeout = defaultFetchPolicy().Timeout
	}
	if policy.HTTPAllowlist == nil {
		policy.HTTPAllowlist = map[string]struct{}{}
	}
	client := &http.Client{
		Timeout: policy.Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= policy.MaxRedirects {
				return newFailure(FailureFetchBlocked, "redirect budget exhausted (%d redirects)", policy.MaxRedirects)
			}
			if len(via) > 0 {
				// No scheme downgrade below the initial scheme.
				if via[0].URL.Scheme == "https" && req.URL.Scheme == "http" {
					return newFailure(FailureFetchBlocked, "scheme downgrade blocked (https -> http) at %s", req.URL.Host)
				}
				// Never leak credentials to a different host.
				if req.URL.Host != via[0].URL.Host {
					req.Header.Del("Authorization")
				}
			}
			return nil
		},
	}
	if policy.RootCAs != nil {
		client.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: policy.RootCAs}}
	}
	return &secureFetcher{client: client, policy: policy}
}

// httpAllowedFor reports whether an http URL may be fetched over plain http
// under the policy. https URLs are always allowed.
func (f *secureFetcher) httpAllowedFor(u *url.URL) bool {
	if u.Scheme != "http" {
		return true
	}
	_, ok := f.policy.HTTPAllowlist[strings.ToLower(u.Host)]
	return ok
}

// Fetch performs one bounded GET of u. On error the failure is typed
// (failureError) so callers can classify it; the report stays bounded.
func (f *secureFetcher) Fetch(ctx context.Context, u *url.URL) (*FetchedDocument, error) {
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, newFailure(FailureFetchBlocked, "scheme %q not allowed (http/https only)", u.Scheme)
	}
	if u.Host == "" {
		return nil, newFailure(FailureFetchBlocked, "URL has no host")
	}
	if !f.httpAllowedFor(u) {
		return nil, newFailure(FailureFetchBlocked, "http not allowed for host %q (https-only unless listed in web_research.http_exceptions)", u.Host)
	}

	reqCtx, cancel := context.WithTimeout(ctx, f.policy.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, newFailure(FailureFetchBlocked, "invalid request URL: %s", boundedError(err))
	}

	res, err := f.client.Do(req)
	if err != nil {
		return nil, classifyFetchError(err)
	}
	defer res.Body.Close()

	limited := io.LimitReader(res.Body, int64(f.policy.MaxBytes)+1)
	raw, readErr := io.ReadAll(limited)
	if readErr != nil {
		return nil, classifyFetchError(fmt.Errorf("reading response body: %w", readErr))
	}
	truncated := len(raw) > f.policy.MaxBytes
	if truncated {
		raw = raw[:f.policy.MaxBytes]
	}

	doc := &FetchedDocument{
		URL:         u.String(),
		FinalURL:    res.Request.URL.String(),
		StatusCode:  res.StatusCode,
		ContentType: res.Header.Get("Content-Type"),
		Text:        string(raw),
		Bytes:       len(raw),
		Truncated:   truncated,
	}
	if res.StatusCode == http.StatusTooManyRequests {
		return nil, newFailure(FailureFetchStatus, "HTTP 429 from %s", res.Request.URL.Host)
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, newFailure(FailureFetchStatus, "HTTP %d from %s", res.StatusCode, res.Request.URL.Host)
	}
	return doc, nil
}

// classifyFetchError converts a transport error into a typed, bounded
// failure (class + capped message). Already-typed failures pass through.
func classifyFetchError(err error) error {
	if err == nil {
		return nil
	}
	var fe *failureError
	if errors.As(err, &fe) {
		return err // already typed (e.g. policy blocks from CheckRedirect)
	}
	var certErr *x509.UnknownAuthorityError
	if errors.As(err, &certErr) {
		return newFailure(FailureFetchTLS, "tls certificate verification failed: %s", boundedError(err))
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return newFailure(FailureFetchTimeout, "fetch timed out")
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "certificate"), strings.Contains(msg, "x509"), strings.Contains(msg, "tls"):
		return newFailure(FailureFetchTLS, "tls error: %s", boundedError(err))
	case strings.Contains(msg, "timeout"), strings.Contains(msg, "deadline"):
		return newFailure(FailureFetchTimeout, "fetch timed out: %s", boundedError(err))
	case strings.Contains(msg, "no such host"), strings.Contains(msg, "dns"):
		return newFailure(FailureProviderError, "dns error: %s", boundedError(err))
	default:
		return newFailure(FailureProviderError, "fetch error: %s", boundedError(err))
	}
}
