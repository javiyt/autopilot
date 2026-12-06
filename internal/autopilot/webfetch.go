package autopilot

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Secure retrieval (issue #49, issue #51, issue #52).
//
// The supervisor fetches pages itself (the model never performs raw network
// I/O). The security envelope, enforced here:
//
//   - https-only unless the host is explicitly allowlisted over http
//     (web_research.http_exceptions) — applied to the initial URL and to
//     every redirect hop;
//   - bounded redirect budget (default 5);
//   - no scheme downgrade below the initial scheme (https -> http blocked);
//   - Authorization headers are stripped on redirect to a different host
//     (no credential leakage);
//   - SSRF gate: unspecified, loopback, RFC1918 private, link-local
//     (including the cloud metadata endpoint 169.254.169.254), ULA and
//     CGNAT ranges are blocked. Loopback is the only operator-exception
//     family: reachable over https, or over http for exact allowlist
//     entries. Metadata endpoints are never exceptionable. The gate is
//     enforced on the initial URL, on every redirect hop, and again at
//     connection time — the validated address is what gets dialed, so
//     DNS rebinding between check and connect cannot slip through
//     (issue #52, AC-1..AC-3);
//   - body capped (default 1 MiB; FetchPolicy.MaxBytes) with truncation
//     flag; non-2xx responses are never decoded, extracted or echoed
//     (issue #52, AC-5/AC-6);
//   - TLS verification always on (InsecureSkipVerify is never set);
//   - per-request context timeout (web_research.timeout_seconds), with
//     deadline and cancellation reported as distinct failure classes
//     (issue #52, AC-4).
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
	// ResolveIP resolves a non-literal host to its addresses (test seam;
	// issue #52, AC-2). Nil (the production default) uses
	// net.DefaultResolver.LookupIP. The connection-time gate dials the
	// exact validated address, so a rebinding answer that arrives after
	// the check is never used.
	ResolveIP func(ctx context.Context, host, port string) ([]net.IP, error)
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
	if policy.ResolveIP == nil {
		policy.ResolveIP = defaultResolveIP
	}
	// Issue #52: the transport dials only addresses that pass the SSRF
	// gate at connection time (DNS rebinding safe). TLS verification is
	// always on; RootCAs (when set) overrides the pool for tests.
	guard := &ssrfGuard{policy: &policy, dialer: &net.Dialer{}}
	transport := &http.Transport{DialContext: guard.DialContext}
	if policy.RootCAs != nil {
		transport.TLSClientConfig = &tls.Config{RootCAs: policy.RootCAs}
	}
	client := &http.Client{
		Timeout:   policy.Timeout,
		Transport: transport,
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
			// Issue #52, AC-1: every hop is re-validated under the same
			// envelope — plain http only for allowlisted hosts, and no hop
			// may land in a blocked range (loopback only via the documented
			// exceptions, never metadata).
			if !httpAllowed(policy, req.URL) {
				return newFailure(FailureFetchBlocked, "http not allowed for host %q (https-only unless listed in web_research.http_exceptions)", req.URL.Host)
			}
			return ssrfCheckURL(req.Context(), policy, req.URL)
		},
	}
	return &secureFetcher{client: client, policy: policy}
}

// httpAllowed reports whether u may be fetched over plain http under p.
// https URLs are always allowed.
func httpAllowed(p FetchPolicy, u *url.URL) bool {
	if u.Scheme != "http" {
		return true
	}
	_, ok := p.HTTPAllowlist[strings.ToLower(u.Host)]
	return ok
}

// httpAllowedFor reports whether an http URL may be fetched over plain http
// under the policy. https URLs are always allowed.
func (f *secureFetcher) httpAllowedFor(u *url.URL) bool { return httpAllowed(f.policy, u) }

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
	// Issue #52, AC-1/AC-3: SSRF preflight — the destination is validated
	// before any connection. The connection-time gate remains the
	// authority (AC-2); this check fails early with a clear class.
	if err := ssrfCheckURL(reqCtx, f.policy, u); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, newFailure(FailureFetchBlocked, "invalid request URL: %s", boundedError(err))
	}

	res, err := f.client.Do(req)
	if err != nil {
		return nil, classifyFetchError(err)
	}
	defer res.Body.Close()

	// Issue #52, AC-6: non-2xx responses carry no decoded content — the
	// body is not read, extracted or echoed into the (bounded) failure.
	if res.StatusCode == http.StatusTooManyRequests {
		// Issue #60: mark the 429 (retryable fetch-status) and carry the
		// server's bounded Retry-After hint (the guard clamps it).
		return nil, newRateLimitedFailure(FailureFetchStatus, parseRetryAfter(res.Header.Get("Retry-After"), time.Now()), "HTTP 429 from %s", res.Request.URL.Host)
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, newFailure(FailureFetchStatus, "HTTP %d from %s", res.StatusCode, res.Request.URL.Host)
	}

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
	// Issue #52, AC-7: MIME-aware processing on the capped buffer (2xx
	// only). HTML gets dependency-free readable-text extraction; other
	// types pass through unchanged.
	processFetchedContent(doc)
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
	// Issue #52, AC-4: deadline and cancellation are distinct, bounded,
	// classified failures.
	if errors.Is(err, context.DeadlineExceeded) {
		return newFailure(FailureFetchTimeout, "fetch timed out")
	}
	if errors.Is(err, context.Canceled) {
		return newFailure(FailureFetchCanceled, "fetch canceled")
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

// --- SSRF gate (issue #52) ---

// defaultResolveIP is the production resolver: the standard DNS lookup
// (port is part of the seam signature but DNS resolution does not use it).
func defaultResolveIP(ctx context.Context, host, port string) ([]net.IP, error) {
	return net.DefaultResolver.LookupIP(ctx, "ip", host)
}

// isBlockedIP reports whether ip falls in a range that must never be
// dialed directly or via redirect: unspecified (0.0.0.0/8, ::), loopback
// (127.0.0.0/8, ::1), RFC1918 private (10.0.0.0/8, 172.16.0.0/12,
// 192.168.0.0/16), link-local (169.254.0.0/16, fe80::/10) with the cloud
// metadata endpoint (169.254.169.254) called out, ULA (fc00::/7) and CGNAT
// (100.64.0.0/10). IPv4-mapped (::ffff:a.b.c.d) and deprecated v4-
// compatible IPv6 addresses are unwrapped to their IPv4 form first, so a
// mapped address cannot evade the IPv4 table. The second value names the
// category for bounded diagnostics.
func isBlockedIP(ip net.IP) (bool, string) {
	if ip == nil {
		return true, "invalid"
	}
	if v4 := ip.To4(); v4 != nil {
		return blockedV4Range(v4)
	}
	v6 := ip.To16()
	if v6 == nil {
		return true, "invalid"
	}
	switch {
	case isAllZero(v6):
		return true, "unspecified" // ::
	case isAllZero(v6[:15]) && v6[15] == 1:
		return true, "loopback" // ::1 (checked before the v4-compatible unwrap below)
	case v6[0] == 0xfe && v6[1]&0xc0 == 0x80:
		return true, "link-local" // fe80::/10
	case v6[0]&0xfe == 0xfc:
		return true, "unique-local" // fc00::/7
	}
	// Deprecated IPv4-compatible form (::a.b.c.d): unwrap and classify as IPv4.
	// (Reaches here only if none of the pure-v6 ranges matched.)
	if isAllZero(v6[:12]) {
		return blockedV4Range(v6[12:])
	}
	return false, ""
}

func blockedV4Range(v4 net.IP) (bool, string) {
	a, b := v4[0], v4[1]
	switch {
	case a == 0:
		return true, "unspecified" // 0.0.0.0/8
	case a == 127:
		return true, "loopback" // 127.0.0.0/8
	case a == 10:
		return true, "private" // 10.0.0.0/8
	case a == 172 && b >= 16 && b <= 31:
		return true, "private" // 172.16.0.0/12
	case a == 192 && b == 168:
		return true, "private" // 192.168.0.0/16
	case a == 169 && b == 254:
		if v4[2] == 169 && v4[3] == 254 {
			return true, "metadata" // 169.254.169.254
		}
		return true, "link-local" // 169.254.0.0/16
	case a == 100 && b&0xc0 == 64:
		return true, "cgnat" // 100.64.0.0/10
	}
	return false, ""
}

func isAllZero(b []byte) bool {
	for _, x := range b {
		if x != 0 {
			return false
		}
	}
	return true
}

// ssrfAllowed reports whether destination ip may be reached for URL u.
// Public addresses are always allowed. Non-loopback blocked ranges are
// never allowed — no operator exception. Loopback is the single exception
// family (issue #52, AC-3): reachable over https (TLS still verifies the
// identity) or over http for exact allowlist entries. Metadata and all
// other blocked ranges are never exceptionable.
func ssrfAllowed(p FetchPolicy, ip net.IP, u *url.URL) bool {
	blocked, _ := isBlockedIP(ip)
	if !blocked {
		return true
	}
	if !ip.IsLoopback() {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	return httpAllowed(p, u)
}

// ssrfCheckURL validates a URL's destination under the SSRF policy before
// any connection: IP literals are classified directly; non-literal hosts
// must have ALL resolved addresses pass (a mixed answer is rejected).
// An allowlist entry never overrides a blocked range — it only enables
// the loopback exception for plain http.
func ssrfCheckURL(ctx context.Context, p FetchPolicy, u *url.URL) error {
	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil {
		if !ssrfAllowed(p, ip, u) {
			_, cat := isBlockedIP(ip)
			return newFailure(FailureFetchBlocked, "ssrf: destination %s blocked (%s)", ip.String(), cat)
		}
		return nil
	}
	ips, err := p.ResolveIP(ctx, host, u.Port())
	if err != nil {
		return newFailure(FailureProviderError, "dns lookup for %s: %s", host, boundedError(err))
	}
	if len(ips) == 0 {
		return newFailure(FailureProviderError, "dns lookup for %s: no addresses", host)
	}
	for _, ip := range ips {
		if !ssrfAllowed(p, ip, u) {
			_, cat := isBlockedIP(ip)
			return newFailure(FailureFetchBlocked, "ssrf: %s resolves to blocked address %s (%s)", host, ip.String(), cat)
		}
	}
	return nil
}

// ssrfGuard dials only addresses that pass the SSRF gate at connection
// time (issue #52, AC-2). Non-literal hosts are resolved through the
// policy seam and the exact validated address is dialed — a rebinding
// answer that arrives after the check is never used.
type ssrfGuard struct {
	policy *FetchPolicy
	dialer *net.Dialer
}

// DialContext implements http.Transport.DialContext. The transport keeps
// the URL host for TLS (SNI + certificate verification); only the dial
// target is replaced with the validated IP literal.
func (g *ssrfGuard) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ip := net.ParseIP(host)
	if ip == nil {
		ips, err := g.policy.ResolveIP(ctx, host, port)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, errors.New("no addresses found for " + host)
		}
		for _, candidate := range ips {
			if blocked, cat := isBlockedIP(candidate); blocked && !candidate.IsLoopback() {
				return nil, newFailure(FailureFetchBlocked, "ssrf: destination %s blocked (%s)", candidate.String(), cat)
			}
		}
		// Dial the exact validated address (TOCTOU-safe).
		addr = net.JoinHostPort(ips[0].String(), port)
	} else if blocked, cat := isBlockedIP(ip); blocked && !ip.IsLoopback() {
		return nil, newFailure(FailureFetchBlocked, "ssrf: destination %s blocked (%s)", ip.String(), cat)
	}
	return g.dialer.DialContext(ctx, network, addr)
}
