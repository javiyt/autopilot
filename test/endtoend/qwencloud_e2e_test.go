package endtoend

// QwenCloud integration fixture (issue #107): a managed Pi session completes
// a tool-call round trip against a MOCKED OpenAI-compatible QwenCloud
// endpoint — no external network, no tokens, no second agent framework.
//
// The fixture exercises the real seams:
//   - ReadConfig + BuildManagedModelsJSON register the catalog cloud
//     provider under its catalog name with an env-reference credential
//     (the literal key never reaches models.json);
//   - RunPi launches a stub `pi` with the managed environment; the stub
//     resolves the provider definition from the generated models.json,
//     interpolates the ${VAR} credential from the process environment and
//     plays the OpenAI-compatible tool-call protocol over HTTP: request with
//     tools → tool_calls response → tool result → final answer;
//   - the mock endpoint enforces the credential (401 otherwise) and records
//     the round trip for assertions.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/javimartin/pi-autopilot/internal/autopilot"
)

const qwenE2EKey = "sk-qwen-e2e-not-real"

// qwenCloudStubPiScript plays the OpenAI-compatible tool-call protocol
// against the endpoint declared in the managed models.json: request 1
// declares a tool; when the response carries tool_calls the stub appends the
// assistant tool-call turn plus a tool result and re-requests; the final
// assistant text is emitted in the JSONL stream RunPi consumes.
const qwenCloudStubPiScript = `#!/bin/sh
set -eu
provider=""
model=""
prev=""
prompt=""
after=0
for a in "$@"; do
  if [ "$prev" = "--provider" ]; then provider="$a"; fi
  if [ "$prev" = "--model" ]; then model="$a"; fi
  if [ "$a" = "--" ]; then after=1; continue; fi
  if [ "$after" = "1" ]; then prompt="$a"; break; fi
  prev="$a"
done
models_file="$PI_CODING_AGENT_DIR/models.json"
section=$(sed -n "/\"$provider\": {/,/^    }/p" "$models_file")
base=$(printf '%s\n' "$section" | grep '"baseUrl"' | sed 's/.*: *"//; s/".*$//')
ref=$(printf '%s\n' "$section" | grep '"apiKey"' | sed 's/.*: *"//; s/".*$//')
name=$(printf '%s' "$ref" | tr -d '${}')
key=$(printenv "$name")
if [ -z "$key" ]; then echo "stub: credential env $name is not set" >&2; exit 1; fi
body1="{\"model\":\"$model\",\"messages\":[{\"role\":\"user\",\"content\":\"$prompt\"}],\"tools\":[{\"type\":\"function\",\"function\":{\"name\":\"get_weather\",\"description\":\"weather now\",\"parameters\":{\"type\":\"object\",\"properties\":{\"city\":{\"type\":\"string\"}}}}}]}"
resp1=$(curl -s -H "Authorization: Bearer $key" -H 'Content-Type: application/json' -d "$body1" "$base/chat/completions")
case "$resp1" in
  *'"tool_calls"'*)
    body2="{\"model\":\"$model\",\"messages\":[{\"role\":\"user\",\"content\":\"$prompt\"},{\"role\":\"assistant\",\"content\":null,\"tool_calls\":[{\"id\":\"call_e2e_1\",\"type\":\"function\",\"function\":{\"name\":\"get_weather\",\"arguments\":\"{\\\"city\\\":\\\"Madrid\\\"}\"}}]},{\"role\":\"tool\",\"tool_call_id\":\"call_e2e_1\",\"content\":\"22 degrees and sunny\"}]}"
    resp2=$(curl -s -H "Authorization: Bearer $key" -H 'Content-Type: application/json' -d "$body2" "$base/chat/completions")
    text=$(printf '%s' "$resp2" | sed 's/.*"content":"\([^"]*\)".*/\1/')
    ;;
  *)
    text=$(printf '%s' "$resp1" | sed 's/.*"content":"\([^"]*\)".*/\1/')
    ;;
esac
printf '{"type":"message_end","message":{"id":"msg-e2e-final","role":"assistant","stopReason":"stop","usage":{"input_tokens":120,"cached_input_tokens":64,"output_tokens":35},"content":[{"type":"text","text":"%s"}]}}\n' "$text"
printf '{"type":"agent_settled","aborted":false}\n'
`

// qwenCloudMock records the chat-completion round trip and enforces the
// credential: round 1 (tools declared, no tool result yet) answers with a
// tool_calls turn; round 2 (tool result present) answers with the final text.
type qwenCloudMock struct {
	mu     sync.Mutex
	rounds []qwenRound
	authOK bool
}

type qwenRound struct {
	hadTools    bool
	sawToolResp bool
	model       string
}

func (m *qwenCloudMock) handler(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/compatible-mode/v1/models":
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":[{"id":"qwen3.8-flash"},{"id":"qwen4-max"}]}`))
		return
	case "/compatible-mode/v1/chat/completions":
	default:
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+qwenE2EKey {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":{"message":"Invalid API key","type":"invalid_request_error"}}`))
		return
	}
	var req struct {
		Model    string `json:"model"`
		Messages []struct {
			Role string `json:"role"`
		} `json:"messages"`
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	sawToolResp := false
	for _, msg := range req.Messages {
		if msg.Role == "tool" {
			sawToolResp = true
		}
	}
	m.mu.Lock()
	m.rounds = append(m.rounds, qwenRound{hadTools: len(req.Tools) > 0, sawToolResp: sawToolResp, model: req.Model})
	m.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if !sawToolResp {
		w.Write([]byte(`{"id":"chatcmpl-e2e","choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_e2e_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Madrid\"}"}}]}}]}`))
		return
	}
	w.Write([]byte(`{"id":"chatcmpl-e2e","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"TOOL_ROUNDTRIP_OK"}}]}`))
}

func TestQwenCloudMockedToolCallRoundTrip(t *testing.T) {
	t.Setenv("QWEN_E2E_KEY", qwenE2EKey)
	mock := &qwenCloudMock{authOK: true}
	srv := httptest.NewServer(http.HandlerFunc(mock.handler))
	defer srv.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := "repo: owner/repo\n" + `
state_dir: ` + filepath.Join(dir, "state") + `
inference:
  cloud:
    enabled: true
    budget:
      monthly_usd: 5
      daily_usd: 1
      per_request_usd: 0.25
  providers:
    - name: local-ollama
      kind: local
      protocol: ollama
      capabilities: [chat]
      models:
        - id: qwen2.5:7b
        - id: qwen2.5:1.5b
    - name: qwencloud
      kind: cloud
      protocol: openai-compatible
      base_url: ` + srv.URL + `/compatible-mode/v1
      region: ap-southeast-1
      api_key: ${QWEN_E2E_KEY}
      credential_type: paid_api
      capabilities: [chat, tools]
      models:
        - id: qwen3.8-flash
          max_output_tokens: 8192
        - id: qwen4-max
  tariffs:
    - provider: qwencloud
      currency: USD
      version: 2026-12-01
      models:
        - id: qwen3.8-flash
          input_per_mtok: 200000
          cached_input_read_per_mtok: 40000
          output_per_mtok: 1500000
          reasoning_included_in_output: true
models:
  investigate: {provider: ollama, id: qwen2.5:7b, thinking: low}
  plan:
    provider: ollama
    id: qwen2.5:7b
    thinking: medium
    candidates:
      - provider: local-ollama
        model: qwen2.5:7b
        thinking: medium
      - provider: qwencloud
        model: qwen3.8-flash
  implement: {provider: ollama, id: qwen2.5:7b, thinking: "off"}
  review: {provider: ollama, id: qwen2.5:1.5b, thinking: low}
  chat: {provider: ollama, id: qwen2.5:7b, thinking: low}
allowed_models:
  - qwen2.5:7b
  - qwen2.5:1.5b
  - qwen3.8-flash
telegram_chat_id: 12345
`
	if err := os.WriteFile(cfgPath, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := autopilot.ReadConfig(cfgPath)
	if err != nil {
		t.Fatalf("config must load: %v", err)
	}

	// Managed registry: the catalog cloud provider is registered under its
	// catalog name with the env-reference credential; no literal key on disk.
	data, err := autopilot.BuildManagedModelsJSON(cfg)
	if err != nil {
		t.Fatal(err)
	}
	agentDir, _ := autopilot.ManagedPiDirs(cfg)
	if err := os.MkdirAll(agentDir, 0700); err != nil {
		t.Fatal(err)
	}
	modelsPath := filepath.Join(agentDir, "models.json")
	if err := os.WriteFile(modelsPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	if jsonString := string(data); !strings.Contains(jsonString, `"qwencloud"`) || strings.Contains(jsonString, qwenE2EKey) {
		t.Fatalf("managed registry must carry the qwencloud definition without the literal key:\n%s", jsonString)
	}

	// Stub pi on PATH (hermetic: no real pi, no network beyond loopback).
	stubDir := t.TempDir()
	stubPath := filepath.Join(stubDir, "pi")
	if err := os.WriteFile(stubPath, []byte(qwenCloudStubPiScript), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	cwd := t.TempDir()
	logPath := filepath.Join(cwd, "session.log")
	res := autopilot.RunPi(context.Background(), cfg, cwd, "plan", "qwencloud", "qwen3.8-flash",
		"medium", "What is the weather in Madrid?", logPath, "", nil, true)
	if res.Err != nil {
		t.Fatalf("managed Pi session against the mocked QwenCloud endpoint failed: %v", res.Err)
	}
	if res.Text != "TOOL_ROUNDTRIP_OK" {
		t.Errorf("expected the post-tool-result answer, got %q", res.Text)
	}

	// Usage accounting (issue #108): the session's request is captured with
	// the reported usage and priced by the configured tariff. Expected:
	// uncached input 56 (120-64), cached read 64, output 35 ->
	// 56*200000 + 64*40000 + 35*1500000 = 66.26e6 micro-scaled -> 66260 nano USD.
	recs, err := autopilot.LoadUsage(autopilot.UsageLogPath(cfg))
	if err != nil {
		t.Fatalf("usage log: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("expected exactly 1 counted request, got %d: %+v", len(recs), recs)
	}
	rec := recs[0]
	if !rec.UsageKnown || rec.Provider != "qwencloud" || rec.Model != "qwen3.8-flash" || rec.Role != "plan" {
		t.Errorf("usage record context wrong: %+v", rec)
	}
	if rec.Currency != "USD" || rec.TariffVersion != "2026-12-01" || rec.CostSource != "tariff" {
		t.Errorf("usage record pricing basis wrong: %+v", rec)
	}
	if rec.Tokens.Input != 120 || rec.Tokens.CachedInputRead != 64 || rec.Tokens.Output != 35 {
		t.Errorf("usage tokens wrong: %+v", rec.Tokens)
	}
	if rec.EstimatedCostNanos != 66260 {
		t.Errorf("estimated cost: got %d nanos, want 66260", rec.EstimatedCostNanos)
	}
	if rec.EventKey != "msg-e2e-final" {
		t.Errorf("dedupe key must be the reported message ID, got %q", rec.EventKey)
	}

	// Cost ledger (issue #109): the session's reservation was settled with
	// the priced usage (66260 nano USD -> 67 micro USD, ceil) and no
	// reservation remains outstanding.
	ledger, err := autopilot.OpenCostLedger(cfg)
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	settled, outstanding, _, _, err := ledger.Spend("qwencloud", time.UTC)
	if err != nil {
		t.Fatalf("ledger spend: %v", err)
	}
	if settled != 67 || outstanding != 0 {
		t.Errorf("ledger accounting: settled=%d outstanding=%d, want 67/0", settled, outstanding)
	}
	out, _ := ledger.Outstanding()
	if len(out) != 0 {
		t.Errorf("reservation must be settled, still outstanding: %+v", out)
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.rounds) != 2 {
		t.Fatalf("expected a two-request tool-call round trip, got %d rounds: %+v", len(mock.rounds), mock.rounds)
	}
	if !mock.rounds[0].hadTools || mock.rounds[0].sawToolResp {
		t.Errorf("round 1 must declare tools and carry no tool result: %+v", mock.rounds[0])
	}
	if mock.rounds[0].model != "qwen3.8-flash" || !mock.rounds[1].sawToolResp {
		t.Errorf("round trip protocol broken: %+v", mock.rounds)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
