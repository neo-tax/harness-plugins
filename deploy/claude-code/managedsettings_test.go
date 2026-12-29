// Package managedsettings_test checks the Claude Code managed settings
// Neo.Tax ships to turn on telemetry export.
package managedsettings_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

type settings struct {
	OtelHeadersHelper string            `json:"otelHeadersHelper"`
	Env               map[string]string `json:"env"`
}

func loadSettings(t *testing.T) settings {
	t.Helper()
	b, err := os.ReadFile("managed-settings.json")
	if err != nil {
		t.Fatal(err)
	}
	var s settings
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func load(t *testing.T) map[string]string { return loadSettings(t).Env }

// The exporter is configured the way the endpoint expects: OTLP/JSON over
// HTTP, delta metrics, and repository attributes on. Claude Code's default
// protocol is protobuf from 2.1.323, and repository attributes are off by
// default.
// @spec: claude-code-telemetry-export#managed-settings-exporter
func TestManagedSettingsConfigureTheExporter(t *testing.T) {
	env := load(t)
	want := map[string]string{
		"CLAUDE_CODE_ENABLE_TELEMETRY":                      "1",
		"OTEL_LOGS_EXPORTER":                                "otlp",
		"OTEL_METRICS_EXPORTER":                             "otlp",
		"OTEL_EXPORTER_OTLP_ENDPOINT":                       "https://api.neo.tax/otlp",
		"OTEL_EXPORTER_OTLP_PROTOCOL":                       "http/json",
		"OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE": "delta",
		"OTEL_METRICS_INCLUDE_REPOSITORY":                   "true",
	}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("%s = %q, want %q", k, env[k], v)
		}
	}
	// Per-signal settings would override the ones above.
	for k := range env {
		for _, sig := range []string{"_LOGS_", "_METRICS_", "_TRACES_"} {
			if strings.HasPrefix(k, "OTEL_EXPORTER_OTLP"+sig) && k != "OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE" {
				t.Errorf("%s overrides the exporter settings", k)
			}
		}
	}
}

// Content switches stay off, so Claude Code redacts prompts, responses,
// tool details, and API bodies before they leave the machine.
// @spec: claude-code-telemetry-export#managed-settings-no-content
func TestManagedSettingsLeaveContentOff(t *testing.T) {
	env := load(t)
	for _, k := range []string{"OTEL_LOG_USER_PROMPTS", "OTEL_LOG_ASSISTANT_RESPONSES", "OTEL_LOG_TOOL_DETAILS", "OTEL_LOG_TOOL_CONTENT", "OTEL_LOG_RAW_API_BODIES"} {
		if v, ok := env[k]; ok {
			t.Errorf("%s is set to %q", k, v)
		}
	}
}

// Export authenticates through the agent's otel-headers command at the
// launcher's stable path, which survives plugin updates, and with no static
// ingest key that would let a machine export without enrolling.
// @spec: claude-code-telemetry-export#device-bound-telemetry
// @spec: claude-code-telemetry-export#stable-helper-path
func TestManagedSettingsBindTelemetryToTheDevice(t *testing.T) {
	s := loadSettings(t)
	const want = `"$HOME/.claude/plugins/data/neo-tax-neo-tax-plugins/bin/neo-tax-agent" otel-headers`
	if s.OtelHeadersHelper != want {
		t.Errorf("otelHeadersHelper = %q, want %q", s.OtelHeadersHelper, want)
	}
	if v, ok := s.Env["OTEL_EXPORTER_OTLP_HEADERS"]; ok {
		t.Errorf("OTEL_EXPORTER_OTLP_HEADERS is set to %q; the helper supplies the headers", v)
	}
}

// loadGatewaySettings reads the managed settings for an organization whose
// Managed gateway is on.
func loadGatewaySettings(t *testing.T) map[string]any {
	t.Helper()
	b, err := os.ReadFile("managed-settings.gateway.json")
	if err != nil {
		t.Fatal(err)
	}
	var s map[string]any
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// A machine takes one managed settings file, so the gateway's carries every
// telemetry setting as well, and points Claude Code at OpenRouter with the
// device's Gateway key from the agent at the launcher's stable path.
// @spec: managed-gateway-key#managed-settings-gateway
// @spec: managed-gateway-key#stable-helper-path-for-gateway-key
func TestGatewaySettingsAddTheGatewayToTheTelemetrySettings(t *testing.T) {
	gw := loadGatewaySettings(t)
	b, err := os.ReadFile("managed-settings.json")
	if err != nil {
		t.Fatal(err)
	}
	var base map[string]any
	if err := json.Unmarshal(b, &base); err != nil {
		t.Fatal(err)
	}
	gwEnv, _ := gw["env"].(map[string]any)
	for k, v := range base {
		if k == "env" {
			continue
		}
		if gw[k] != v {
			t.Errorf("%s = %v, want %v as managed-settings.json sets it", k, gw[k], v)
		}
	}
	for k, v := range base["env"].(map[string]any) {
		if gwEnv[k] != v {
			t.Errorf("env %s = %v, want %v as managed-settings.json sets it", k, gwEnv[k], v)
		}
	}

	const helper = `"$HOME/.claude/plugins/data/neo-tax-neo-tax-plugins/bin/neo-tax-agent" gateway-key`
	if gw["apiKeyHelper"] != helper {
		t.Errorf("apiKeyHelper = %v, want %q", gw["apiKeyHelper"], helper)
	}
	if gwEnv["ANTHROPIC_BASE_URL"] != "https://openrouter.ai/api" {
		t.Errorf("ANTHROPIC_BASE_URL = %v, want OpenRouter's Anthropic-compatible base URL", gwEnv["ANTHROPIC_BASE_URL"])
	}
	// Claude Code prefers either of these over apiKeyHelper, so one an
	// engineer exports would be sent to OpenRouter in place of the Gateway key.
	for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"} {
		if v, ok := gwEnv[k]; !ok || v != "" {
			t.Errorf("%s = %v, want it set empty", k, v)
		}
	}
	if len(gw) != len(base)+1 || len(gwEnv) != len(base["env"].(map[string]any))+3 {
		t.Error("the gateway settings add only apiKeyHelper, ANTHROPIC_BASE_URL, and the blanked credentials to managed-settings.json")
	}
}
