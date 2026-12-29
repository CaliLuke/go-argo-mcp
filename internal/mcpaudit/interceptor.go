package mcpaudit

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	mcpargo "github.com/CaliLuke/go-argo-mcp/gen/mcp_argo"
)

const maxSummaryLength = 2000

type Record struct {
	Tool       string          `json:"tool"`
	Arguments  json.RawMessage `json:"arguments"`
	Status     string          `json:"status"`
	Summary    string          `json:"summary,omitempty"`
	DurationMS int64           `json:"duration_ms"`
	ExecutedAt time.Time       `json:"executed_at"`
}

type Logger struct {
	file      *os.File
	closeFile func() error
}

func Open(path string) (*Logger, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	return &Logger{file: file, closeFile: sync.OnceValue(file.Close)}, nil
}

func (l *Logger) Close() error {
	if l == nil {
		return nil
	}
	return l.closeFile()
}

func (l *Logger) Interceptor() mcpargo.ToolCallInterceptor {
	return func(ctx context.Context, info mcpargo.ToolCallInterceptorInfo, payload *mcpargo.ToolsCallPayload, next mcpargo.ToolCallHandler) (*mcpargo.ToolsCallResult, error) {
		start := time.Now()
		result, err := next(ctx, payload)
		elapsed := time.Since(start)
		summary, denied := resultSummary(result)
		status := "SUCCESS"
		switch {
		case err != nil || result != nil && result.IsError != nil && *result.IsError:
			status = "ERROR"
			if summary == "" {
				summary = "tool call failed"
			}
		case denied:
			status = "DENIED"
		}
		record := Record{
			Tool:       info.Tool(),
			Arguments:  redactArguments(info.RawArguments()),
			Status:     status,
			Summary:    summary,
			DurationMS: elapsed.Milliseconds(),
			ExecutedAt: time.Now().UTC(),
		}
		// Encode writes one line to the append-only file in a single write.
		if writeErr := json.NewEncoder(l.file).Encode(record); writeErr != nil {
			log.Printf("write MCP audit log: %v", writeErr)
		}
		return result, err
	}
}

func resultSummary(result *mcpargo.ToolsCallResult) (text string, denied bool) {
	if result == nil {
		return "", false
	}
	raw := bytes.TrimSpace(result.StructuredContent)
	if len(raw) == 0 {
		for _, item := range result.Content {
			if item != nil && item.Text != nil && json.Valid([]byte(*item.Text)) {
				raw = []byte(*item.Text)
				break
			}
		}
	}
	// Decode only the allowed scalars. Workflow logs and nested objects can
	// contain credentials and may be much larger than the summary itself.
	var summary struct {
		Count     *int   `json:"count,omitempty"`
		Name      string `json:"name,omitempty"`
		Namespace string `json:"namespace,omitempty"`
		Status    string `json:"status,omitempty"`
	}
	if err := json.Unmarshal(raw, &summary); err != nil {
		return "", summary.Status == "denied"
	}
	denied = summary.Status == "denied"
	encoded, err := json.Marshal(summary)
	if err != nil || len(encoded) > maxSummaryLength || string(encoded) == "{}" {
		return "", denied
	}
	return string(encoded), denied
}

func redactArguments(raw []byte) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage(`{}`)
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return json.RawMessage(`{"redacted":"invalid JSON"}`)
	}
	redactValue(value)
	redacted, err := json.Marshal(value)
	if err != nil {
		return json.RawMessage(`{"redacted":"unavailable"}`)
	}
	return redacted
}

func redactValue(value any) {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			lower := strings.ToLower(key)
			switch {
			case lower == "parameters":
				typed[key] = summarizeParameters(child)
			case lower == "manifest_json", lower == "continue", strings.Contains(lower, "token"), strings.Contains(lower, "password"), strings.Contains(lower, "secret"):
				typed[key] = "[REDACTED]"
			default:
				redactValue(child)
			}
		}
	case []any:
		for _, child := range typed {
			redactValue(child)
		}
	}
}

func summarizeParameters(value any) any {
	parameters, ok := value.(map[string]any)
	if !ok {
		return "[REDACTED]"
	}
	names := slices.Sorted(maps.Keys(parameters))
	return map[string]any{
		"count": len(names),
		"names": names,
	}
}
