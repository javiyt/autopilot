package live

// OPTIONAL operator-driven smoke test for the QwenCloud pay-as-you-go
// integration (issue #107). It is skipped unless the operator explicitly
// enables it and provides real credentials — the standard CI gates
// (test.yml) never reach the network through this package, satisfying the
// hermetic requirement.
//
// Enabling (all off by default):
//
//	AUTOPILOT_LIVE_QWENCLOUD=1                  master switch
//	AUTOPILOT_LIVE_QWENCLOUD_KEY=sk-...         pay-as-you-go API key
//	AUTOPILOT_LIVE_QWENCLOUD_REGION=ap-southeast-1   (default ap-southeast-1)
//	AUTOPILOT_LIVE_QWENCLOUD_MODEL=qwen3.8-flash     (default, the low-cost model)
//
// What it runs (bounded, spend-capped):
//   - ONE ProbeCloudProvider pass: TLS policy, declared capabilities,
//     credential acceptance (GET /models) and catalog coverage — no
//     inference tokens are spent by the probe itself;
//   - ONE minimal chat completion through the real catalog provider
//     definition with a short prompt and a hard max_tokens cap of 64:
//     the smoke test proves the endpoint serves the model, nothing more.
//
// It never asserts answer quality and never retries against the paid
// endpoint beyond the single bounded request.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/javimartin/pi-autopilot/internal/autopilot"
)

func TestQwenCloudLiveSmoke(t *testing.T) {
	if os.Getenv("AUTOPILOT_LIVE_QWENCLOUD") != "1" {
		t.Skip("set AUTOPILOT_LIVE_QWENCLOUD=1 to run the QwenCloud smoke test")
	}
	key := os.Getenv("AUTOPILOT_LIVE_QWENCLOUD_KEY")
	if key == "" {
		t.Skip("set AUTOPILOT_LIVE_QWENCLOUD_KEY to a pay-as-you-go API key")
	}
	region := os.Getenv("AUTOPILOT_LIVE_QWENCLOUD_REGION")
	if region == "" {
		region = "ap-southeast-1"
	}
	model := os.Getenv("AUTOPILOT_LIVE_QWENCLOUD_MODEL")
	if model == "" {
		model = "qwen3.8-flash"
	}
	baseURL := fmt.Sprintf("https://%s.maas.qwencloudapi.com/compatible-mode/v1", region)

	prov := autopilot.InferenceProvider{
		Name:           "qwencloud",
		Kind:           "cloud",
		Protocol:       "openai-compatible",
		BaseURL:        baseURL,
		Region:         region,
		APIKey:         "${AUTOPILOT_LIVE_QWENCLOUD_KEY}",
		CredentialType: "paid_api",
		Capabilities:   []string{"chat", "tools"},
		Models:         []autopilot.ProviderModel{{ID: model, MaxOutputTokens: 8192}},
	}
	t.Setenv("AUTOPILOT_LIVE_QWENCLOUD_KEY", key)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// Phase 1: capability/credential/catalog probe (no tokens spent).
	if err := autopilot.ProbeCloudProvider(ctx, nil, prov, []string{model}); err != nil {
		t.Fatalf("probe failed [%s]: %v", err.Kind, err)
	}
	t.Logf("probe ok: credential accepted, %s offered in %s", model, region)

	// Phase 2: ONE bounded chat completion, capped at 64 output tokens.
	body, _ := json.Marshal(chatCompletionReq{
		Model:     model,
		Messages:  []map[string]string{{"role": "user", "content": "Reply with OK."}},
		MaxTokens: 64,
	})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("chat completion request failed: %v", err)
	}
	defer resp.Body.Close()
	var out chatCompletionResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("undecodable response (HTTP %d): %v", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK {
		msg := ""
		if out.Error != nil {
			msg = out.Error.Message
		}
		t.Fatalf("chat completion rejected (HTTP %d): %s", resp.StatusCode, msg)
	}
	if len(out.Choices) == 0 || !strings.Contains(strings.TrimSpace(out.Choices[0].Message.Content), "OK") {
		content := ""
		if len(out.Choices) > 0 {
			content = out.Choices[0].Message.Content
		}
		t.Errorf("endpoint did not serve %s as expected (content=%q)", model, content)
	}
	t.Logf("smoke ok: %s answered the bounded request", model)
}

// chatCompletionReq / chatCompletionResp are the OpenAI-compatible shapes
// the smoke test uses. The request is a fixed "Reply with OK." prompt, so
// the tiny answer is safe to log for diagnostics.
type chatCompletionReq struct {
	Model     string              `json:"model"`
	Messages  []map[string]string `json:"messages"`
	MaxTokens int                 `json:"max_tokens"`
}

type chatCompletionResp struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}
