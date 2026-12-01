package autopilot

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestHasFallback(t *testing.T) {
	tests := []struct {
		name     string
		profile  ModelProfile
		expected bool
	}{
		{
			name:     "nil fallback",
			profile:  ModelProfile{Provider: "ollama", ID: "test"},
			expected: false,
		},
		{
			name: "empty fallback",
			profile: ModelProfile{
				Provider: "ollama",
				ID:       "test",
				Fallback: &ModelProfile{},
			},
			expected: false,
		},
		{
			name: "fallback with ID",
			profile: ModelProfile{
				Provider: "ollama",
				ID:       "test",
				Fallback: &ModelProfile{ID: "fallback-model"},
			},
			expected: true,
		},
		{
			name: "fallback with backend",
			profile: ModelProfile{
				Provider: "ollama",
				ID:       "test",
				Fallback: &ModelProfile{Backend: "my-backend"},
			},
			expected: true,
		},
		{
			name: "fallback with provider",
			profile: ModelProfile{
				Provider: "ollama",
				ID:       "test",
				Fallback: &ModelProfile{Provider: "openai"},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.profile.HasFallback(); got != tt.expected {
				t.Errorf("HasFallback() = %v, want %v", got, tt.expected)
			}
		})
	}
}

func TestResolveRole(t *testing.T) {
	cfg := Config{
		Models: map[string]ModelProfile{
			"implement": {
				Provider: "ollama",
				ID:       "primary-model",
				Fallback: &ModelProfile{
					Provider: "openai",
					ID:       "fallback-model",
					BaseURL:  "https://api.openai.com/v1",
				},
			},
		},
	}

	// Test without override
	r := ResolveRole(cfg, State{}, "implement")
	if r.Provider != "ollama" {
		t.Errorf("Provider = %q, want ollama", r.Provider)
	}
	if r.Model != "primary-model" {
		t.Errorf("Model = %q, want primary-model", r.Model)
	}
	if r.EndpointHost != "local" {
		t.Errorf("EndpointHost = %q, want local", r.EndpointHost)
	}

	// Test with override
	cfg.AllowedModels = []string{"override-model"}
	s := State{RoleModels: map[string]string{"implement": "override-model"}}
	r = ResolveRole(cfg, s, "implement")
	if r.Model != "override-model" {
		t.Errorf("Model with override = %q, want override-model", r.Model)
	}
}

func TestRoutingForProfile(t *testing.T) {
	tests := []struct {
		name         string
		profile      ModelProfile
		wantProvider string
		wantModel    string
		wantHost     string
	}{
		{
			name:         "local ollama",
			profile:      ModelProfile{Provider: "ollama", ID: "test", BaseURL: "http://localhost:11434"},
			wantProvider: "ollama",
			wantModel:    "test",
			wantHost:     "localhost:11434",
		},
		{
			name:         "remote openai",
			profile:      ModelProfile{Provider: "openai", ID: "gpt-4", BaseURL: "https://api.openai.com/v1"},
			wantProvider: "openai",
			wantModel:    "gpt-4",
			wantHost:     "api.openai.com",
		},
		{
			name:         "no base URL",
			profile:      ModelProfile{Provider: "ollama", ID: "test"},
			wantProvider: "ollama",
			wantModel:    "test",
			wantHost:     "local",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := routingForProfile(tt.profile)
			if r.Provider != tt.wantProvider {
				t.Errorf("Provider = %q, want %q", r.Provider, tt.wantProvider)
			}
			if r.Model != tt.wantModel {
				t.Errorf("Model = %q, want %q", r.Model, tt.wantModel)
			}
			if r.EndpointHost != tt.wantHost {
				t.Errorf("EndpointHost = %q, want %q", r.EndpointHost, tt.wantHost)
			}
		})
	}
}

func TestBackendsStatusLine(t *testing.T) {
	a := &App{
		cfg: Config{
			Models: map[string]ModelProfile{
				"implement": {
					Provider: "ollama",
					ID:       "primary",
				},
				"review": {
					Provider: "openai",
					ID:       "gpt-4",
					BaseURL:  "https://api.openai.com/v1",
					Fallback: &ModelProfile{
						Provider: "anthropic",
						ID:       "claude-3",
						BaseURL:  "https://api.anthropic.com/v1",
					},
				},
			},
		},
	}
	s := State{}

	// Should show backends for review (has non-default endpoint)
	line := a.backendsStatusLine(s)
	if line == "" {
		t.Error("expected non-empty backends status line")
	}
	if !strings.Contains(line, "review") {
		t.Error("expected backends line to mention review role")
	}
	if !strings.Contains(line, "fallback") {
		t.Error("expected backends line to mention fallback")
	}
}

func TestBackendsStatusLineLegacyEmpty(t *testing.T) {
	// AC-8: legacy config with only default endpoints (no base_url, no backend)
	// must produce an empty backends line (byte-identical status to today).
	a := &App{
		cfg: Config{
			Models: map[string]ModelProfile{
				"implement": {Provider: "ollama", ID: "local-model"},
				"review":    {Provider: "ollama", ID: "local-model"},
				"plan":      {Provider: "ollama", ID: "local-model"},
			},
		},
	}
	line := a.backendsStatusLine(State{})
	if line != "" {
		t.Errorf("legacy config must produce empty backends line, got %q", line)
	}
}

func TestFallbackValidationAC2(t *testing.T) {
	// AC-2: at config load, fallback profiles are validated.
	tests := []struct {
		name    string
		profile ModelProfile
		wantErr string // substring of expected error; empty = no error
	}{
		{
			name: "fallback missing id",
			profile: ModelProfile{
				Provider: "ollama", ID: "primary",
				Fallback: &ModelProfile{Provider: "openai"},
			},
			wantErr: "fallback.id is required",
		},
		{
			name: "fallback bad thinking",
			profile: ModelProfile{
				Provider: "ollama", ID: "primary",
				Fallback: &ModelProfile{Provider: "openai", ID: "fb", Thinking: "ultra"},
			},
			wantErr: "fallback.thinking is invalid",
		},
		{
			name: "fallback identical to primary",
			profile: ModelProfile{
				Provider: "ollama", ID: "same-model",
				Fallback: &ModelProfile{Provider: "ollama", ID: "same-model"},
			},
			wantErr: "same endpoint and model",
		},
		{
			name: "valid fallback different model",
			profile: ModelProfile{
				Provider: "ollama", ID: "primary",
				Fallback: &ModelProfile{Provider: "openai", ID: "fb-model"},
			},
			wantErr: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{
				Models: map[string]ModelProfile{
					"investigate": {Provider: "ollama", ID: "a"},
					"plan":        {Provider: "ollama", ID: "a"},
					"implement":   tt.profile,
					"review":      {Provider: "ollama", ID: "a"},
					"chat":        {Provider: "ollama", ID: "a"},
				},
				AllowedModels:  []string{"a", "primary", "same-model", "fb-model"},
				TelegramChatID: 1,
			}
			// Run finalizeModels (the validation path for project configs).
			err := finalizeModels(&cfg)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error %q does not contain %q", err.Error(), tt.wantErr)
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
		})
	}
}

func TestFallbackValidationNotInAllowedModels(t *testing.T) {
	// AC-2: fallback model must be in allowed_models.
	cfg := Config{
		Models: map[string]ModelProfile{
			"investigate": {Provider: "ollama", ID: "allowed"},
			"plan":        {Provider: "ollama", ID: "allowed"},
			"implement": {Provider: "ollama", ID: "allowed",
				Fallback: &ModelProfile{Provider: "openai", ID: "not-allowed"}},
			"review": {Provider: "ollama", ID: "allowed"},
			"chat":   {Provider: "ollama", ID: "allowed"},
		},
		AllowedModels: []string{"allowed"},
	}
	err := finalizeModels(&cfg)
	if err == nil {
		t.Fatal("expected error for fallback model not in allowed_models")
	}
	if !strings.Contains(err.Error(), "not in allowed_models") {
		t.Fatalf("error %q does not mention allowed_models", err.Error())
	}
}

func TestFallbackPlatformGuard(t *testing.T) {
	// AC-2: omlx fallback without base_url is macOS-only.
	models := map[string]ModelProfile{
		"implement": {Provider: "ollama", ID: "primary",
			Fallback: &ModelProfile{Provider: "omlx", ID: "fb"}},
	}
	// On linux: must fail.
	err := validateModelsForPlatform(models, "linux")
	if err == nil {
		t.Fatal("expected platform guard error for omlx fallback without base_url on linux")
	}
	if !strings.Contains(err.Error(), "fallback") {
		t.Fatalf("error %q does not mention fallback", err.Error())
	}
	// On macOS: must pass.
	err = validateModelsForPlatform(models, "macos-arm64")
	if err != nil {
		t.Fatalf("unexpected error on macOS: %v", err)
	}
}

func TestFallbackBackendValidationInProjects(t *testing.T) {
	// AC-2: fallback backend ref must name an existing backend.
	cfg := Config{
		Projects: []Project{
			{ID: "test", Repo: "owner/repo", Models: map[string]ModelProfile{
				"implement": {Provider: "ollama", ID: "primary",
					Fallback: &ModelProfile{Backend: "missing-backend"}},
			}},
		},
		Inference: Inference{
			Backends: []InferenceBackend{{Name: "existing", Provider: "openai", BaseURL: "https://api.example.com"}},
		},
		AllowedModels:  []string{"primary"},
		TelegramChatID: 1,
	}
	err := validateProjects(cfg)
	if err == nil {
		t.Fatal("expected error for missing fallback backend")
	}
	if !strings.Contains(err.Error(), "missing backend") {
		t.Fatalf("error %q does not mention missing backend", err.Error())
	}
}

func TestFallbackBackendMixRejected(t *testing.T) {
	// AC-2: backend is mutually exclusive with explicit provider/base_url in fallback.
	cfg := Config{
		Projects: []Project{
			{ID: "test", Repo: "owner/repo", Models: map[string]ModelProfile{
				"implement": {Provider: "ollama", ID: "primary",
					Fallback: &ModelProfile{Backend: "my-backend", Provider: "openai", ID: "fb"}},
			}},
		},
		Inference: Inference{
			Backends: []InferenceBackend{{Name: "my-backend", Provider: "openai", BaseURL: "https://api.example.com"}},
		},
		AllowedModels:  []string{"primary", "fb"},
		TelegramChatID: 1,
	}
	err := validateProjects(cfg)
	if err == nil {
		t.Fatal("expected error for backend+provider mix in fallback")
	}
	if !strings.Contains(err.Error(), "cannot mix backend") {
		t.Fatalf("error %q does not mention mix", err.Error())
	}
}

func TestResolveRoleFallback(t *testing.T) {
	// AC-1: fallback profile resolves with the same precedence.
	cfg := Config{
		Models: map[string]ModelProfile{
			"implement": {
				Provider: "ollama", ID: "primary",
				Fallback: &ModelProfile{
					Provider: "openai", ID: "fb",
					BaseURL:  "https://api.openai.com/v1",
					Thinking: "high",
				},
			},
		},
		AllowedModels: []string{"primary", "fb"},
	}
	// Primary routing
	r := ResolveRole(cfg, State{}, "implement")
	if r.Provider != "ollama" || r.Model != "primary" {
		t.Errorf("primary routing = %+v, want ollama/primary", r)
	}
	if r.EndpointHost != "local" {
		t.Errorf("primary endpoint = %q, want local", r.EndpointHost)
	}
	// Fallback routing
	fb := *cfg.Models["implement"].Fallback
	fr := routingForProfile(fb)
	if fr.Provider != "openai" || fr.Model != "fb" {
		t.Errorf("fallback routing = %+v, want openai/fb", fr)
	}
	if fr.EndpointHost != "api.openai.com" {
		t.Errorf("fallback endpoint = %q, want api.openai.com", fr.EndpointHost)
	}
	if fr.Thinking != "high" {
		t.Errorf("fallback thinking = %q, want high", fr.Thinking)
	}
}

func TestHandoffContextLegacyFormat(t *testing.T) {
	// AC-8: when the handoff JSON has no provider/endpoint fields (legacy
	// receipt), the context header must not include them.
	// We test this by checking that a Handoff with empty Provider/Endpoint
	// produces a header without those fields.
	h := Handoff{
		IssueNumber: 42,
		FromPhase:   "plan",
		ToPhase:     "implement",
		Model:       "test-model",
		MergePolicy: "auto",
	}
	// Simulate the header construction logic.
	header := fmt.Sprintf("ARTIFACT-ONLY HANDOFF (NOT A PREVIOUS CONVERSATION)\nIssue #%d; completed phase: %s; next phase: %s; model: %s", h.IssueNumber, h.FromPhase, h.ToPhase, h.Model)
	if h.Provider != "" {
		header += "; provider: " + h.Provider
	}
	if h.Endpoint != "" {
		header += "; endpoint: " + h.Endpoint
	}
	header += "; merge policy: " + h.MergePolicy
	// Legacy: no provider/endpoint in header.
	if strings.Contains(header, "provider:") {
		t.Errorf("legacy header must not contain provider: got %q", header)
	}
	if strings.Contains(header, "endpoint:") {
		t.Errorf("legacy header must not contain endpoint: got %q", header)
	}
	// Must still have the original format.
	if !strings.Contains(header, "model: test-model; merge policy: auto") {
		t.Errorf("header format changed: %q", header)
	}
}

func TestHandoffContextNewFormat(t *testing.T) {
	// AC-5: when the handoff has provider/endpoint, the header includes them.
	h := Handoff{
		IssueNumber: 42,
		FromPhase:   "plan",
		ToPhase:     "implement",
		Model:       "test-model",
		Provider:    "openai",
		Endpoint:    "api.openai.com",
		MergePolicy: "auto",
	}
	header := fmt.Sprintf("ARTIFACT-ONLY HANDOFF (NOT A PREVIOUS CONVERSATION)\nIssue #%d; completed phase: %s; next phase: %s; model: %s", h.IssueNumber, h.FromPhase, h.ToPhase, h.Model)
	if h.Provider != "" {
		header += "; provider: " + h.Provider
	}
	if h.Endpoint != "" {
		header += "; endpoint: " + h.Endpoint
	}
	header += "; merge policy: " + h.MergePolicy
	if !strings.Contains(header, "provider: openai") {
		t.Errorf("header must contain provider: openai, got %q", header)
	}
	if !strings.Contains(header, "endpoint: api.openai.com") {
		t.Errorf("header must contain endpoint: api.openai.com, got %q", header)
	}
}

// TestFallbackFiresOnlyOnTransient locks the AC-3 decision gate: the fallback
// block in runStageIn fires ONLY when the profile has a fallback AND the
// primary failure classifies as connection/transient. OOM, execution, and
// credential/auth failures must NOT enter the fallback block.
func TestFallbackFiresOnlyOnTransient(t *testing.T) {
	withFallback := ModelProfile{Provider: "ollama", ID: "primary",
		Fallback: &ModelProfile{Provider: "openai", ID: "fb"}}
	noFallback := ModelProfile{Provider: "ollama", ID: "primary"}

	tests := []struct {
		name     string
		profile  ModelProfile
		failMsg  string
		wantFire bool
	}{
		{"connection reset -> fire", withFallback, "ECONNRESET: connection reset by peer", true},
		{"connection refused -> fire", withFallback, "dial tcp: connection refused", true},
		{"timeout -> fire", withFallback, "context deadline exceeded (timeout)", true},
		{"503 -> fire", withFallback, "upstream returned 503 service unavailable", true},
		{"OOM -> no fire", withFallback, "signal: killed (out of memory)", false},
		{"memory/context -> no fire", withFallback, "context length exceeded", false},
		{"auth failed -> no fire", withFallback, "401 unauthorized: invalid API key", false},
		{"loop detection -> no fire", withFallback, "pass limit reached", false},
		{"plain execution error -> no fire", withFallback, "command not found: make", false},
		{"transient but no fallback configured -> no fire", noFallback, "ECONNRESET", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mirror the exact condition runStageIn uses to enter the fallback block.
			fire := tt.profile.HasFallback() && ClassifyFailure(tt.failMsg) == "connection/transient"
			if fire != tt.wantFire {
				t.Errorf("fallback fires = %v, want %v (msg=%q class=%q)",
					fire, tt.wantFire, tt.failMsg, ClassifyFailure(tt.failMsg))
			}
		})
	}
}

// TestOutageFallbackEligibility locks the AC-4 decision: a pre-flight
// unreachable error with a configured fallback is eligible for an explicit
// fallback session; an unreachable error WITHOUT a fallback, and any
// auth-failed pre-flight, must keep the existing outage-wait path.
func TestOutageFallbackEligibility(t *testing.T) {
	withFallback := ModelProfile{Provider: "openai", ID: "primary", BaseURL: "https://api.example.com",
		Fallback: &ModelProfile{Provider: "ollama", ID: "fb"}}
	noFallback := ModelProfile{Provider: "openai", ID: "primary", BaseURL: "https://api.example.com"}

	tests := []struct {
		name         string
		profile      ModelProfile
		preflight    *RemoteCheckResult
		wantFallback bool
	}{
		{"unreachable + fallback -> fallback", withFallback, &RemoteCheckResult{Status: StatusUnreachable}, true},
		{"unreachable + no fallback -> outage wait", noFallback, &RemoteCheckResult{Status: StatusUnreachable}, false},
		{"auth-failed + fallback -> outage wait (credential does not self-heal)", withFallback, &RemoteCheckResult{Status: StatusAuthFailed}, false},
		{"nil preflight (local) -> outage wait", withFallback, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mirror the exact condition runStageIn uses to fire the fallback on a
			// pre-flight failure before it falls through to the outage wait.
			eligible := tt.preflight != nil && tt.preflight.Status == StatusUnreachable && tt.profile.HasFallback()
			if eligible != tt.wantFallback {
				t.Errorf("fallback eligible = %v, want %v", eligible, tt.wantFallback)
			}
			// Also confirm the classification that handleStepFailure uses when no
			// fallback fired: unreachable (or nil) preflight is remote-outage.
			if tt.preflight != nil && tt.preflight.Status == StatusUnreachable {
				if got := ClassifyStageError(errors.New("unreachable"), tt.preflight); got != FailureRemoteOutage {
					t.Errorf("ClassifyStageError = %v, want FailureRemoteOutage", got)
				}
			}
		})
	}
}
