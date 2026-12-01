package autopilot

// RoleRouting is the resolved routing for one LLM role: the effective
// provider, backend name, Pi provider key, endpoint host, model and thinking.
// It is a value type: callers receive a copy they cannot mutate. The
// EndpointHost is "host:port" or "local" — never a full URL (no credentials).
type RoleRouting struct {
	Provider     string
	BackendName  string
	ProviderKey  string
	EndpointHost string
	Model        string
	Thinking     string
}

// HasFallback reports whether the profile carries a non-empty fallback
// (issue #21, AC-3). A zero-value fallback means "no fallback configured".
func (p ModelProfile) HasFallback() bool {
	return p.Fallback != nil && (p.Fallback.ID != "" || p.Fallback.Backend != "" || p.Fallback.Provider != "")
}

// ResolveRole resolves the effective routing for a role (issue #21, AC-1):
// global models[role] → project models[role] override → runtime /use model-id
// override. The fallback profile resolves with the same precedence.
func ResolveRole(cfg Config, s State, role string) RoleRouting {
	profile := cfg.Models[role]
	// /use override: model-id override last (existing behavior).
	if s.RoleModels != nil {
		if modelID, ok := s.RoleModels[role]; ok && modelID != "" {
			for _, allowed := range cfg.AllowedModels {
				if allowed == modelID {
					profile.ID = modelID
					break
				}
			}
		}
	}
	return routingForProfile(profile)
}

// routingForProfile derives a RoleRouting from a ModelProfile.
func routingForProfile(p ModelProfile) RoleRouting {
	host := "local"
	if p.BaseURL != "" {
		host = hostPortOf(p.BaseURL)
	}
	return RoleRouting{
		Provider:     p.Provider,
		BackendName:  p.Backend,
		ProviderKey:  PiProviderKey(p),
		EndpointHost: host,
		Model:        p.ID,
		Thinking:     p.Thinking,
	}
}
