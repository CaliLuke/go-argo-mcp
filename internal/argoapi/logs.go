package argoapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

type WorkflowLogEntry struct {
	PodName string
	Content string
}

type WorkflowLogOptions struct {
	PodName   string
	Container string
	MaxBytes  int
	TailLines int
}

func (c *Client) GetWorkflowLogs(ctx context.Context, namespace, workflowName string, options WorkflowLogOptions) ([]WorkflowLogEntry, bool, error) {
	if options.MaxBytes <= 0 {
		return nil, false, fmt.Errorf("max_bytes must be positive")
	}
	endpoint := c.endpoint("workflows", namespace, workflowName, "log")
	query := map[string]string{"logOptions.container": options.Container}
	if options.PodName != "" {
		query["podName"] = options.PodName
	}
	if options.TailLines > 0 {
		query["logOptions.tailLines"] = strconv.Itoa(options.TailLines)
	}
	req, err := c.newRequest(ctx, http.MethodGet, endpoint, query, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("GET workflow logs: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, false, &HTTPError{StatusCode: resp.StatusCode, Endpoint: endpoint}
	}
	encoding := strings.TrimSpace(resp.Header.Get("Content-Encoding"))
	if encoding != "" && !strings.EqualFold(encoding, "identity") {
		return nil, false, fmt.Errorf("argo log response uses unsupported content encoding")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(options.MaxBytes)+1))
	if err != nil {
		return nil, false, fmt.Errorf("read Argo log stream: %w", err)
	}
	truncated := len(body) > options.MaxBytes
	if truncated {
		body = body[:options.MaxBytes]
		if last := bytes.LastIndexByte(body, '\n'); last >= 0 {
			body = body[:last+1]
		} else {
			body = nil
		}
	}
	entries, err := decodeLogFrames(body)
	if err != nil {
		return nil, truncated, err
	}
	if truncated && len(entries) == 0 {
		return nil, true, fmt.Errorf("no complete log frame fit within max_bytes; increase max_bytes")
	}
	return entries, truncated, nil
}

// Argo accepts both newline-delimited JSON and server-sent event framing.
func streamPayload(line []byte) []byte {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] == ':' || bytes.HasPrefix(line, []byte("event:")) || bytes.HasPrefix(line, []byte("id:")) || bytes.HasPrefix(line, []byte("retry:")) {
		return nil
	}
	return bytes.TrimPrefix(line, []byte("data:"))
}

func decodeLogFrames(body []byte) ([]WorkflowLogEntry, error) {
	if !utf8.Valid(body) {
		return nil, fmt.Errorf("argo log stream is not valid UTF-8")
	}
	entries := []WorkflowLogEntry{}
	for line := range bytes.Lines(body) {
		line = streamPayload(line)
		if line == nil {
			continue
		}
		var payload struct {
			WorkflowLogEntry
			Result json.RawMessage
			Error  json.RawMessage
		}
		if err := json.Unmarshal(line, &payload); err != nil {
			return nil, fmt.Errorf("decode Argo log stream frame: %w", err)
		}
		if payload.Error != nil {
			return nil, fmt.Errorf("argo log stream returned an error")
		}
		entry := payload.WorkflowLogEntry
		raw := payload.Result
		if !emptyLogResult(raw) {
			entry = WorkflowLogEntry{}
			if err := json.Unmarshal(raw, &entry); err != nil {
				return nil, fmt.Errorf("decode Argo log stream result: %w", err)
			}
		}
		if entry.Content != "" {
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

// Argo can return log fields at the top level when result is absent, null or {}.
func emptyLogResult(raw json.RawMessage) bool {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return true
	}
	return raw[0] == '{' && len(bytes.TrimSpace(raw[1:len(raw)-1])) == 0
}
