package autopilot

// QwenCloud and cloud provider integration (issue #107).
//
// Issue #106 defined and validated the provider catalog, the double cloud
// gate and the per-role candidate lists. This file wires a catalog cloud
// provider (QwenCloud is the first commercial one) into the managed Pi
// integration WITHOUT a second agent framework:
//
//   - every catalog provider referenced by a role's candidate list is
//     registered in the managed models.json under its catalog name, so a
//     managed Pi session can run `--provider <catalog-name> --model <id>`
//     against an isolated provider definition (its own endpoint, its own
//     env-backed credential);
//   - cloud endpoints are transport-guarded: https is required, loopback is
//     the only plaintext exception (mocked/local test endpoints);
//   - ProbeCloudProvider verifies one provider end-to-end without spending
//     inference tokens (TLS policy, credential presence, endpoint
//     reachability, credential acceptance via GET /models, catalog coverage
//     and declared capabilities) and classifies every failure as an
//     actionable typed CloudProviderError. Doctor surfaces these; the
//     runtime failover dispatch lands with #112.
//
// QwenCloud facts verified against the official docs (docs.qwencloud.com,
// fetched for this ticket):
//   - pay-as-you-go OpenAI-compatible base URL:
//     https://{region}.maas.qwencloudapi.com/compatible-mode/v1
//     (Anthropic-compatible: .../apps/anthropic);
//   - regions: ap-southeast-1 (Singapore), cn-beijing, eu-central-1
//     (Frankfurt), cn-hongkong, ap-northeast-1 (Tokyo), us-east-1 (Virginia);
//   - API keys are region-specific: a key from one region cannot call another
//     region's endpoint — a mismatch returns HTTP 401;
//   - model IDs include qwen4-max (complex reasoning/coding), qwen3.7-plus
//     (balanced) and qwen3.8-flash (fast, cost-effective);
//   - OpenAI-compatible function calling (tool calls) is supported in both
//     streaming and non-streaming mode; streaming usage arrives in the last
//     chunk with stream_options.include_usage.
//
// Secret hygiene (repo invariant): no credential value is ever logged,
// written to models.json (env references only), passed in argv or embedded
// in a URL. Cloud credentials are ${VAR} env references (issue #106 load
// validation), interpolated by Pi at request time or read from the process
// environment by the probe.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
)

// CloudErrorKind classifies a cloud provider failure so callers (doctor,
// stage pre-flight, alerts) can react to the class without string matching.
type CloudErrorKind string

const (
	// CloudErrMissingCredential: the referenced environment variable is not
	// set — the operator must export it before any cloud route is usable.
	CloudErrMissingCredential CloudErrorKind = "missing-credential"
	// CloudErrAuth: the endpoint rejected the credential (HTTP 401/403).
	// For region-scoped providers (QwenCloud) this usually means the key and
	// the base_url are from different regions.
	CloudErrAuth CloudErrorKind = "auth"
	// CloudErrModel: a model routed through the provider is not offered by
	// the endpoint (wrong region or workspace scope).
	CloudErrModel CloudErrorKind = "model"
	// CloudErrRegion: the endpoint is not reachable in the configured region
	// (connection failure to the regional domain).
	CloudErrRegion CloudErrorKind = "region"
	// CloudErrCapability: the provider does not declare a capability the
	// routes need (e.g. tools — every managed Pi session passes a tool
	// allowlist, so a cloud provider must declare "tools").
	CloudErrCapability CloudErrorKind = "capability"
	// CloudErrTLS: the endpoint would carry credentials in clear text.
	CloudErrTLS CloudErrorKind = "tls"
	// CloudErrUnreachable: the endpoint answered with an unexpected error.
	CloudErrUnreachable CloudErrorKind = "unreachable"
)

// CloudProviderError is a typed, actionable cloud provider failure. The
// message never contains a credential value — only the environment variable
// name the operator must fix.
type CloudProviderError struct {
	Kind     CloudErrorKind
	Provider string // catalog provider name
	Message  string
}

func (e *CloudProviderError) Error() string {
	return fmt.Sprintf("cloud provider %q [%s]: %s", e.Provider, e.Kind, e.Message)
}

func cloudErr(kind CloudErrorKind, provider, format string, args ...any) *CloudProviderError {
	return &CloudProviderError{Kind: kind, Provider: provider, Message: fmt.Sprintf(format, args...)}
}

// cloudCredentialVar returns the environment variable a catalog provider's
// credential references (${VAR} or ${VAR:-default}), or "" when the key is
// not an env reference. Only the variable NAME is ever returned.
func cloudCredentialVar(p InferenceProvider) string {
	raw := p.rawAPIKey
	if raw == "" {
		raw = p.APIKey
	}
	if m := piEnvRefPattern.FindStringSubmatch(raw); m != nil {
		return m[1]
	}
	if m := envRefPattern.FindStringSubmatch(raw); m != nil {
		return strings.TrimSuffix(strings.TrimPrefix(m[1], "${"), "}")
	}
	return ""
}

// ensureCloudTransport enforces TLS for cloud endpoints: base_url must be
// https. Loopback hosts are the only plaintext exception — they serve
// mocked/local test endpoints and never leave the machine.
func ensureCloudTransport(p InferenceProvider) *CloudProviderError {
	u, err := url.Parse(p.BaseURL)
	if err != nil || u.Host == "" {
		return cloudErr(CloudErrTLS, p.Name, "base_url %q is not a valid URL", p.BaseURL)
	}
	if u.Scheme == "https" {
		return nil
	}
	host := u.Hostname()
	if u.Scheme == "http" && (host == "localhost" || host == "127.0.0.1" || host == "::1") {
		return nil // loopback: mocked/local endpoints only, never a real route
	}
	return cloudErr(CloudErrTLS, p.Name,
		"cloud endpoint %s must use https — credentials would otherwise travel in clear text; set base_url to the TLS endpoint of your region",
		hostPortOf(p.BaseURL))
}

// checkCloudCapabilities fails closed when the provider does not declare a
// capability its routes need. Every managed Pi session passes a --tools
// allowlist, so any served route requires chat + tools.
func checkCloudCapabilities(p InferenceProvider, needs ...string) *CloudProviderError {
	have := make(map[string]bool, len(p.Capabilities))
	for _, c := range p.Capabilities {
		have[c] = true
	}
	var missing []string
	for _, n := range needs {
		if !have[n] {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return cloudErr(CloudErrCapability, p.Name,
			"provider does not declare capabilities [%s] — verify them against the endpoint, then add them to inference.providers.capabilities (fail closed until declared)",
			strings.Join(missing, ", "))
	}
	return nil
}

// ProbeCloudProvider verifies one catalog cloud provider end-to-end WITHOUT
// spending inference tokens: TLS policy, declared capabilities, credential
// presence, endpoint reachability, credential acceptance (GET /models) and
// catalog coverage of the routed model ids. Returns nil when the provider is
// usable; otherwise a typed CloudProviderError with an actionable message
// (never the key value). ids may be empty (presence/auth check only).
func ProbeCloudProvider(ctx context.Context, client *http.Client, prov InferenceProvider, ids []string) *CloudProviderError {
	if prov.Kind != "cloud" {
		return cloudErr(CloudErrUnreachable, prov.Name, "not a cloud provider (kind %q)", prov.Kind)
	}
	if err := ensureCloudTransport(prov); err != nil {
		return err
	}
	if err := checkCloudCapabilities(prov, "chat", "tools"); err != nil {
		return err
	}
	credVar := cloudCredentialVar(prov)
	if credVar == "" {
		return cloudErr(CloudErrMissingCredential, prov.Name,
			"cloud providers require an environment-backed credential (api_key: \"${VAR}\"); the configured key is not an env reference")
	}
	key := os.Getenv(credVar)
	if key == "" {
		return cloudErr(CloudErrMissingCredential, prov.Name,
			"environment variable %s is not set — export it with the API key created in the provider console for region %q before enabling cloud routes",
			credVar, prov.Region)
	}
	if client == nil {
		client = remoteClient()
	}
	probeURL := strings.TrimSuffix(prov.BaseURL, "/") + "/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
	if err != nil {
		return cloudErr(CloudErrUnreachable, prov.Name, "invalid endpoint URL: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := client.Do(req)
	if err != nil {
		return cloudErr(CloudErrRegion, prov.Name,
			"endpoint %s unreachable in region %q — check the network route and that base_url uses the region domain where the API key was created (%v)",
			hostPortOf(prov.BaseURL), prov.Region, err)
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return cloudErr(CloudErrAuth, prov.Name,
			"credential rejected by %s (HTTP %d) — API keys are region-scoped: %s must belong to the same region as base_url, and a subscription/token-plan key is rejected on a pay-as-you-go endpoint",
			hostPortOf(prov.BaseURL), resp.StatusCode, credVar)
	case resp.StatusCode == http.StatusNotFound:
		// The endpoint does not expose GET /models (some compatible servers
		// do not). Reachability + TLS + declared capabilities are verified;
		// catalog coverage cannot be checked — same degradation as remote.go.
		return nil
	case resp.StatusCode != http.StatusOK:
		return cloudErr(CloudErrUnreachable, prov.Name,
			"endpoint %s returned HTTP %d — check the endpoint configuration for region %q",
			hostPortOf(prov.BaseURL), resp.StatusCode, prov.Region)
	}

	var catalog struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&catalog); err != nil {
		return cloudErr(CloudErrUnreachable, prov.Name, "could not parse the model catalog: %v", err)
	}
	if len(ids) == 0 {
		return nil
	}
	available := make(map[string]bool, len(catalog.Data))
	for _, m := range catalog.Data {
		available[m.ID] = true
	}
	var missing []string
	for _, id := range ids {
		if !available[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		return cloudErr(CloudErrModel, prov.Name,
			"model(s) %s not offered in region %q — check the region's model list (model availability differs per region and workspace scope)",
			strings.Join(missing, ", "), prov.Region)
	}
	return nil
}

// CloudCheckResult is the probe outcome for one catalog cloud provider.
type CloudCheckResult struct {
	Provider string              // catalog provider name
	Roles    []string            // role routes referencing this provider
	Err      *CloudProviderError // nil = usable
}

// catalogCloudRoutes collects the cloud catalog providers referenced by an
// AUTHORIZED route (global role candidates and per-project overrides), with
// the roles and deduplicated model ids routed through each. Unauthorized
// cloud candidates are never probed (fail closed: the load validation
// rejects them in a validated config; in-memory configs simply skip them).
func catalogCloudRoutes(cfg Config) map[string]struct {
	provider InferenceProvider
	roles    []string
	ids      []string
} {
	out := map[string]struct {
		provider InferenceProvider
		roles    []string
		ids      []string
	}{}
	add := func(cands []ModelCandidate, role string) {
		for _, c := range cands {
			prov, ok := providerByName(cfg.Inference.Providers, c.Provider)
			if !ok || prov.Kind != "cloud" || !cfg.CloudProviderAllowed(c.Provider) {
				continue
			}
			e, seen := out[c.Provider]
			if !seen {
				e.provider = prov
			}
			e.roles = append(e.roles, role)
			dup := false
			for _, id := range e.ids {
				if id == c.Model {
					dup = true
					break
				}
			}
			if !dup {
				e.ids = append(e.ids, c.Model)
			}
			out[c.Provider] = e
		}
	}
	for role, profile := range cfg.Models {
		add(profile.Candidates, role)
	}
	for i, p := range cfg.Projects {
		for role, profile := range p.Models {
			add(profile.Candidates, fmt.Sprintf("projects[%d] (%s) models.%s", i, p.ID, role))
		}
	}
	return out
}

// CheckCloudProviders probes every cloud catalog provider that an authorized
// route references. Local providers are never probed. client may be nil.
func CheckCloudProviders(ctx context.Context, client *http.Client, cfg Config) []CloudCheckResult {
	routes := catalogCloudRoutes(cfg)
	names := make([]string, 0, len(routes))
	for name := range routes {
		names = append(names, name)
	}
	sort.Strings(names)
	results := make([]CloudCheckResult, 0, len(names))
	for _, name := range names {
		e := routes[name]
		results = append(results, CloudCheckResult{
			Provider: name,
			Roles:    e.roles,
			Err:      ProbeCloudProvider(ctx, client, e.provider, e.ids),
		})
	}
	return results
}

// catalogRef is one catalog provider referenced by at least one role
// candidate, with the candidates that reference it and a synthetic
// ModelProfile that routes through the shared endpoint/credential rules.
type catalogRef struct {
	prov       InferenceProvider
	profile    ModelProfile
	candidates []ModelCandidate
}

// catalogRefs returns the catalog providers referenced by role candidates
// (global models and per-project overrides) in deterministic order. Cloud
// providers that no cloud gate authorizes are excluded (fail closed).
func catalogRefs(cfg Config) []catalogRef {
	order := []string{}
	byName := map[string]*catalogRef{}
	add := func(cands []ModelCandidate) {
		for _, c := range cands {
			prov, ok := providerByName(cfg.Inference.Providers, c.Provider)
			if !ok {
				continue // load validation rejects unknown providers
			}
			if prov.Kind == "cloud" && !cfg.CloudProviderAllowed(c.Provider) {
				continue // fail closed: unauthorized cloud route
			}
			e, seen := byName[c.Provider]
			if !seen {
				e = &catalogRef{
					prov:    prov,
					profile: ModelProfile{Provider: prov.Protocol, BaseURL: prov.BaseURL, APIKey: prov.APIKey, rawAPIKey: prov.rawAPIKey},
				}
				byName[c.Provider] = e
				order = append(order, c.Provider)
			}
			e.candidates = append(e.candidates, c)
		}
	}
	for _, profile := range cfg.Models {
		add(profile.Candidates)
	}
	for _, p := range cfg.Projects {
		for _, profile := range p.Models {
			add(profile.Candidates)
		}
	}
	sort.Strings(order)
	out := make([]catalogRef, 0, len(order))
	for _, name := range order {
		out = append(out, *byName[name])
	}
	return out
}

// registerCatalogCredential adds one referenced catalog provider's credential
// under its catalog name (the registry key), with the same conflict rules as
// registerCredential. Literal LOCAL catalog keys are injected as
// PI_AUTOPILOT_KEY_* child-env entries; cloud keys are ${VAR} env references
// that never need injection.
func registerCatalogCredential(creds map[string]piCredential, ref catalogRef) error {
	key := ref.prov.Name
	cred := piCredentialFor(ref.profile, key)
	prev, ok := creds[key]
	if !ok {
		creds[key] = cred
		return nil
	}
	if prev.effectiveVar() != cred.effectiveVar() {
		return fmt.Errorf("provider endpoint %q has conflicting credential sources: %s vs %s (inference.providers catalog)", key, prev.Source, cred.Source)
	}
	if prev.EnvValue != "" && cred.EnvValue != "" && prev.EnvValue != cred.EnvValue {
		return fmt.Errorf("provider endpoint %q has conflicting literal api_key values (inference.providers catalog)", key)
	}
	return nil
}

// registerCatalogProviders registers every catalog provider referenced by a
// role's candidate list (global and per-project) into the managed Pi
// registry, so a managed Pi session can run against it with
// --provider <catalog-name>. The catalog name IS the registry key: each
// catalog provider stays an isolated provider definition (its own endpoint,
// its own env-backed credential) next to the legacy profile-based entries.
// Unauthorized cloud candidates are not registered (fail closed).
func registerCatalogProviders(
	cfg Config,
	providers map[string]*piProvider,
	creds map[string]piCredential,
	ensure func(string) *piProvider,
	addModel func(key, id string, maxTokens int) error,
) error {
	for _, ref := range catalogRefs(cfg) {
		prov := ref.prov
		key := prov.Name
		baseURL, api := endpointURL(prov.BaseURL, prov.Protocol)
		// Collision guard: the catalog key must not alias a DIFFERENT legacy
		// profile endpoint under the same registry key.
		if existing, ok := providers[key]; ok && existing.BaseURL != "" && baseURL != "" && baseURL != existing.BaseURL {
			return fmt.Errorf("catalog provider %q collides with an existing registry entry for provider key %q (different base_url) — rename the catalog provider", prov.Name, key)
		}
		piProv := ensure(key)
		if baseURL != "" {
			piProv.BaseURL, piProv.API = baseURL, api
		}
		// Credential: reuse the profile credential rules. Cloud providers
		// always carry ${VAR} env references (issue #106), which stay env
		// references in models.json; a literal LOCAL catalog key travels as
		// PI_AUTOPILOT_KEY_* in the child environment only.
		if err := registerCatalogCredential(creds, ref); err != nil {
			return err
		}
		if cred := creds[key]; cred.Ref != "" {
			piProv.APIKey = cred.Ref
		}
		// Candidate overrides first (the routed model gets its candidate
		// max_tokens), then the full catalog with the model-level caps.
		overrides := map[string]int{}
		for _, c := range ref.candidates {
			if c.MaxTokens > 0 {
				overrides[c.Model] = c.MaxTokens
			}
		}
		for _, m := range prov.Models {
			maxTokens := m.MaxOutputTokens
			if ov, ok := overrides[m.ID]; ok {
				maxTokens = ov
			}
			if err := addModel(key, m.ID, maxTokens); err != nil {
				return err
			}
		}
	}
	return nil
}
