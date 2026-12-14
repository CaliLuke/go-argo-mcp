package integration

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestLiveLogsResolvePodNodeAndTailBeforeSearch(t *testing.T) {
	var logRequests atomic.Int32
	const podName = "build-compile-12345"
	const failure = "Build ended with failure"
	argo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/workflows/argo-ci/build":
			_, _ = fmt.Fprint(w, `{"metadata":{"name":"build","namespace":"argo-ci","annotations":{"workflows.argoproj.io/pod-name-format":"v2"}},"status":{"nodes":{"build-12345":{"id":"build-12345","name":"build.steps[0].compile","type":"Pod","templateRef":{"template":"compile"}},"build":{"id":"build","name":"build","type":"Steps"}}}}`)
		case "/api/v1/workflows/argo-ci/other":
			_, _ = fmt.Fprint(w, `{"metadata":{"name":"other","namespace":"different-namespace"},"status":{"nodes":{"other":{"id":"other","name":"other","type":"Pod"}}}}`)
		case "/api/v1/workflows/argo-ci/build/log":
			logRequests.Add(1)
			query := r.URL.Query()
			if query.Get("podName") != podName || query.Get("logOptions.container") != "main" {
				t.Errorf("unexpected log query: %s", query)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if query.Get("logOptions.tailLines") != "1" {
				for range 16 {
					_, _ = fmt.Fprintf(w, "{\"result\":{\"podName\":%q,\"content\":%q}}\n", podName, strings.Repeat("healthy ", 20))
				}
			}
			_, _ = fmt.Fprintf(w, "{\"result\":{\"podName\":%q,\"content\":%q}}\n", podName, failure)
		default:
			t.Errorf("unexpected Argo path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer argo.Close()
	ctx := testContext(t)
	session := newPaginationSession(t, ctx, argo.URL)
	nodes := structuredMap(t, callTool(t, session, "get_workflow_nodes", map[string]any{"name": "build"}))
	payload := map[string]any{"workflow_name": "build", "source": "live", "max_bytes": 1024, "search": "FAILURE"}
	for _, item := range nodes["nodes"].([]any) {
		node := item.(map[string]any)
		if node["type"] == "Pod" {
			payload["node_id"] = node["id"]
		}
	}
	if payload["node_id"] != "build-12345" {
		t.Fatalf("Pod node missing from result: %#v", nodes)
	}
	prefix := structuredMap(t, callTool(t, session, "get_workflow_logs", payload))
	if prefix["truncated"] != true || prefix["matching_lines"] != float64(0) || prefix["pod"] != podName {
		t.Fatalf("unexpected bounded prefix: %#v", prefix)
	}

	payload["tail_lines"] = 1
	tailed := structuredMap(t, callTool(t, session, "get_workflow_logs", payload))
	if tailed["logs"] != "["+podName+"] "+failure || tailed["truncated"] != false || tailed["returned_lines"] != float64(1) {
		t.Fatalf("unexpected live tail: %#v", tailed)
	}

	payload["node_id"] = "build"
	result := callTool(t, session, "get_workflow_logs", payload)
	if !result.IsError || !strings.Contains(textResult(result), "node_id did not resolve to a Pod node") {
		t.Fatalf("unexpected non-Pod response: %s", textResult(result))
	}
	payload["workflow_name"], payload["node_id"] = "other", "other"
	result = callTool(t, session, "get_workflow_logs", payload)
	if !result.IsError || !strings.Contains(textResult(result), "outside the requested workflow_name and namespace") {
		t.Fatalf("unexpected mismatched workflow response: %s", textResult(result))
	}
	if logRequests.Load() != 2 {
		t.Fatalf("unexpected number of log requests: %d", logRequests.Load())
	}
}

func TestLogValidationNamesConflictsWithoutEchoingInputs(t *testing.T) {
	var upstreamCalls atomic.Int32
	argo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer argo.Close()
	ctx := testContext(t)
	session := newPaginationSession(t, ctx, argo.URL)
	for _, tc := range []struct {
		options map[string]any
		want    string
	}{
		{map[string]any{"source": "live", "archive_uid": "private-value"}, "source live cannot be combined with archive_uid"},
		{map[string]any{"source": "live", "pod_name": "private-value", "node_id": "private-value"}, "pod_name and node_id cannot be combined"},
		{map[string]any{"source": "archive", "tail_lines": 2}, "tail_lines must be positive and requires source live"},
	} {
		tc.options["workflow_name"] = "build"
		result := callTool(t, session, "get_workflow_logs", tc.options)
		text := textResult(result)
		if !result.IsError || !strings.Contains(text, "argo.input.invalid") || !strings.Contains(text, tc.want) || strings.Contains(text, "private-value") {
			t.Fatalf("unexpected validation response: %s", text)
		}
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("validation made %d upstream requests", upstreamCalls.Load())
	}
}
