package mcpaudit

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/CaliLuke/loom-mcp/v2/runtime/mcp/sdkbridge"
	loom "github.com/CaliLuke/loom/pkg"

	mcpargo "github.com/CaliLuke/go-argo-mcp/gen/mcp_argo"
)

func TestInterceptor(t *testing.T) {
	toolError := errors.New("sensitive error")
	message := `{"count":0,"logs":"private"}`
	for _, tc := range []struct {
		name            string
		result          *mcpargo.ToolsCallResult
		err             error
		status, summary string
	}{
		{"denied", &mcpargo.ToolsCallResult{StructuredContent: loom.JSONValue(`{"status":"denied"}`)}, nil, "DENIED", `{"status":"denied"}`},
		{"preview", &mcpargo.ToolsCallResult{StructuredContent: loom.JSONValue(`{"status":"dry_run","confirmation_token":"secret","preview":"private"}`)}, nil, "SUCCESS", `{"status":"dry_run"}`},
		{"text fallback", &mcpargo.ToolsCallResult{Content: []*mcpargo.ContentItem{{Text: &message}}}, nil, "SUCCESS", `{"count":0}`},
		{"diagnostics", &mcpargo.ToolsCallResult{StructuredContent: loom.JSONValue(`{"name":"build","namespace":"ci","count":1,"text":"private-artifact","logs":"private-log","spec_json":"private-spec","input_parameters":{"a":"private-input"},"output_parameters":{"b":"private-output"},"pods":[{"events":[{"message":"private-event"}]}]}`)}, nil, "SUCCESS", `{"count":1,"name":"build","namespace":"ci"}`},
		{"lint", &mcpargo.ToolsCallResult{StructuredContent: loom.JSONValue(`{"name":"build","namespace":"ci","status":"valid","manifest_json":"secret"}`)}, nil, "SUCCESS", `{"name":"build","namespace":"ci","status":"valid"}`},
		{"submission failure", &mcpargo.ToolsCallResult{IsError: new(true), StructuredContent: loom.JSONValue(`{"status":"ERROR","parameters":{"region":"secret"}}`)}, nil, "ERROR", `{"status":"ERROR"}`},
		{"nested sensitive data", &mcpargo.ToolsCallResult{StructuredContent: loom.JSONValue(`{"status":{"token":"private"}}`)}, nil, "SUCCESS", ""},
		{"tool error", &mcpargo.ToolsCallResult{IsError: new(true)}, nil, "ERROR", "tool call failed"},
		{"handler error", nil, toolError, "ERROR", "tool call failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "audit.jsonl")
			audit, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			payload := &mcpargo.ToolsCallPayload{Name: "terminate_workflow", Arguments: loom.JSONValue(`{"confirmation_token":"secret","nested":[{"Password":"a","SecretValue":"b"}]}`)}
			info := sdkbridge.NewToolCallInfo("argo", payload.Name, payload, payload.Arguments)
			result, err := audit.Interceptor()(t.Context(), info, payload,
				func(context.Context, *mcpargo.ToolsCallPayload) (*mcpargo.ToolsCallResult, error) {
					return tc.result, tc.err
				})
			if closeErr := audit.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			if result != tc.result || !errors.Is(err, tc.err) {
				t.Fatal("audit changed tool result or error")
			}

			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var record Record
			if err := json.Unmarshal(data, &record); err != nil {
				t.Fatal(err)
			}
			if record.Tool != payload.Name || record.Status != tc.status || record.Summary != tc.summary {
				t.Fatalf("unexpected audit record: %+v", record)
			}
			if string(record.Arguments) != `{"confirmation_token":"[REDACTED]","nested":[{"Password":"[REDACTED]","SecretValue":"[REDACTED]"}]}` {
				t.Fatalf("unexpected arguments: %s", record.Arguments)
			}
		})
	}
}

func TestAuditSensitiveInputs(t *testing.T) {
	for _, tc := range []struct {
		tool, args, want string
	}{
		{"lint_workflow", `{"namespace":"ci","manifest_json":"{\"kind\":\"Workflow\",\"private\":\"secret\"}"}`, `{"manifest_json":"[REDACTED]","namespace":"ci"}`},
		{"lint_workflow_template", `{"cluster_scope":true,"manifest_json":"secret"}`, `{"cluster_scope":true,"manifest_json":"[REDACTED]"}`},
		{"submit_workflow_template", `{"template_name":"release","parameters":{"region":"private","image":"private"}}`, `{"parameters":{"count":2,"names":["image","region"]},"template_name":"release"}`},
		{"resubmit_workflow", `{"name":"build","parameters":{"image":"secret"}}`, `{"name":"build","parameters":{"count":1,"names":["image"]}}`},
		{"trigger_cron_workflow", `{"parameters":{"region":"private"},"namespace":"ci"}`, `{"namespace":"ci","parameters":{"count":1,"names":["region"]}}`},
		{"list_workflows", `{"continue":"private"}`, `{"continue":"[REDACTED]"}`},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			if got := string(redactArguments([]byte(tc.args))); got != tc.want {
				t.Fatalf("redacted arguments = %s, want %s", got, tc.want)
			}
		})
	}
}
