package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"unicode/utf8"

	loom "github.com/CaliLuke/loom/pkg"

	genargo "github.com/CaliLuke/go-argo-mcp/gen/argo"
	"github.com/CaliLuke/go-argo-mcp/internal/argoapi"
)

const (
	defaultLogMaxBytes = 1 << 20
	maximumLogMaxBytes = 4 << 20
	maxArchiveLogNodes = 20
)

func (s *ArgoService) GetWorkflowLogs(ctx context.Context, p *genargo.GetWorkflowLogsPayload) (*genargo.WorkflowLogsResult, error) {
	namespace, err := s.namespace(p.Namespace)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(p.WorkflowName)
	container := stringDefault(p.Container, "main")
	source := stringDefault(p.Source, "auto")
	podName, nodeID, archiveUID := stringPtrValue(p.PodName), stringPtrValue(p.NodeID), stringPtrValue(p.ArchiveUID)
	maxBytes := p.MaxBytes
	if maxBytes == 0 {
		maxBytes = defaultLogMaxBytes
	}
	if name == "" {
		return nil, invalidLogInput("workflow_name is required.")
	}
	if source != "auto" && source != "live" && source != "archive" {
		return nil, invalidLogInput("source must be auto, live, or archive.")
	}
	if maxBytes < 1024 || maxBytes > maximumLogMaxBytes {
		return nil, invalidLogInput("max_bytes must be between 1024 and 4194304.")
	}
	if p.MaxLines < 0 {
		return nil, invalidLogInput("max_lines cannot be negative.")
	}
	if podName != "" && nodeID != "" {
		return nil, invalidLogInput("pod_name and node_id cannot be combined.")
	}
	if source == "live" && archiveUID != "" {
		return nil, invalidLogInput("source live cannot be combined with archive_uid.")
	}
	if (source == "archive" || archiveUID != "") && podName != "" {
		return nil, invalidLogInput("archive log reads cannot use pod_name. Replace pod_name with node_id.")
	}
	var tailLines int
	if p.TailLines != nil {
		if source != "live" || *p.TailLines < 1 {
			return nil, invalidLogInput("tail_lines must be positive and requires source live.")
		}
		tailLines = *p.TailLines
	}
	if !argoapi.ValidPodName(name) || argoapi.ValidatePathSegment(container) != nil {
		return nil, invalidLogInput("workflow_name must be an exact workflow name and container must be a valid path segment.")
	}
	if podName != "" && !argoapi.ValidPodName(podName) {
		return nil, invalidLogInput("pod_name must be an exact Kubernetes pod name.")
	}
	if (nodeID != "" && argoapi.ValidatePathSegment(nodeID) != nil) || (archiveUID != "" && argoapi.ValidatePathSegment(archiveUID) != nil) {
		return nil, invalidLogInput("node_id and archive_uid must be valid path segments.")
	}
	client, err := s.requireClient()
	if err != nil {
		return nil, err
	}

	useArchive := source == "archive" || archiveUID != "" || source == "auto" && nodeID != ""
	fallbackNote := ""
	if !useArchive {
		target := argoTarget{action: "get logs for", resource: "Workflow", namespace: namespace, name: name, listTool: "list_workflows"}
		if nodeID != "" {
			wf, lookupErr := client.GetWorkflowData(ctx, namespace, name)
			if lookupErr != nil && !errors.Is(lookupErr, argoapi.ErrWorkflowIdentityMismatch) {
				return nil, mapArgoError(lookupErr, target)
			}
			if lookupErr != nil || wf.Detail.Summary.Namespace != namespace {
				return nil, invalidLogInput("Argo returned a workflow outside the requested workflow_name and namespace. Verify the workflow identity before retrying.")
			}
			podName = wf.LivePodName(nodeID)
			if podName == "" {
				return nil, invalidLogInput("node_id did not resolve to a Pod node in this workflow. Select a Pod node from get_workflow_nodes or supply its exact pod_name.")
			}
		}
		options := argoapi.WorkflowLogOptions{PodName: podName, Container: container, MaxBytes: maxBytes, TailLines: tailLines}
		entries, truncated, liveErr := client.GetWorkflowLogs(ctx, namespace, name, options)
		if liveErr == nil && (len(entries) > 0 || source == "live") {
			note := liveLogNote(name, namespace, container, entries, truncated, tailLines != 0)
			return buildWorkflowLogsResult(namespace, name, container, podName, stringPtrValue(p.Search), p.MaxLines, maxBytes, entries, "live", truncated, note)
		}
		if liveErr != nil {
			var httpErr *argoapi.HTTPError
			if source == "live" || !errors.As(liveErr, &httpErr) || httpErr.StatusCode != http.StatusNotFound {
				return nil, mapArgoError(liveErr, target)
			}
			fallbackNote = "Live logs were not found; inspected retained log artifacts."
		} else {
			fallbackNote = "Live logs were empty; inspected retained log artifacts."
		}
		if podName != "" {
			return nil, invalidLogInput("Retained log fallback cannot preserve pod_name. Replace pod_name with node_id.")
		}
	}

	entries, truncated, archiveNote, err := s.readArchiveLogs(ctx, client, namespace, name, archiveUID, nodeID, container, maxBytes)
	if err != nil {
		return nil, err
	}
	note := strings.TrimSpace(strings.Join([]string{fallbackNote, archiveNote}, " "))
	return buildWorkflowLogsResult(namespace, name, container, "", stringPtrValue(p.Search), p.MaxLines, maxBytes, entries, "archive", truncated, note)
}

// Use only first-party messages that name fields without including raw inputs.
func invalidLogInput(message string) error {
	return loom.WithErrorRemedy(genargo.MakeInvalidInput(errors.New(message)), &loom.ErrorRemedy{
		Code:        "argo.input.invalid",
		SafeMessage: message,
		RetryHint:   "Check the named inputs and retry.",
	})
}

func (s *ArgoService) readArchiveLogs(ctx context.Context, client *argoapi.Client, namespace, name, archiveUID, nodeID, container string, maxBytes int) ([]argoapi.WorkflowLogEntry, bool, string, error) {
	if archiveUID == "" {
		if _, err := client.ArtifactURL(namespace, name, "validation", "outputs", container+"-logs"); err != nil {
			return nil, false, "", invalidInput(err.Error())
		}
	} else if _, err := client.ArchivedArtifactURL(namespace, archiveUID, "validation", "outputs", container+"-logs"); err != nil {
		return nil, false, "", invalidInput(err.Error())
	}
	wf, err := s.lookupWorkflowData(ctx, namespace, name, archiveUID)
	if err != nil {
		return nil, false, "", mapRetainedWorkflowError(err, "inspect retained logs for", namespace, name, archiveUID)
	}
	wanted := container + "-logs"
	nodes := append([]argoapi.WorkflowNode(nil), wf.Nodes...)
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].ID < nodes[j].ID })
	if nodeID != "" {
		found := false
		for _, node := range nodes {
			if node.ID == nodeID {
				nodes, found = []argoapi.WorkflowNode{node}, true
				break
			}
		}
		if !found {
			return nil, false, "", invalidInput(fmt.Sprintf("workflow node %q was not found", nodeID))
		}
	}
	matching := nodes[:0]
	for _, node := range nodes {
		for _, artifact := range node.Outputs {
			if artifact.Name == wanted {
				matching = append(matching, node)
				break
			}
		}
	}
	if len(matching) == 0 {
		return []argoapi.WorkflowLogEntry{}, false, fmt.Sprintf("No declared output artifact named %q was found; retained workflow metadata and log retention are distinct.", wanted), nil
	}
	truncated := len(matching) > maxArchiveLogNodes
	if len(matching) > maxArchiveLogNodes {
		matching = matching[:maxArchiveLogNodes]
	}
	entries := []argoapi.WorkflowLogEntry{}
	remaining := maxBytes
	for index, node := range matching {
		if remaining < utf8.UTFMax {
			truncated = true
			break
		}
		content, readErr := client.ReadArtifactContent(ctx, namespace, name, archiveUID, node.ID, "outputs", wanted, 0, remaining)
		if readErr != nil {
			return nil, false, "", mapNewArgoError(readErr, argoTarget{action: "read retained logs for", resource: "Workflow", namespace: namespace, name: name, listTool: "list_workflows"})
		}
		remaining -= content.ReturnedBytes
		truncated = truncated || content.HasMore || remaining == 0 && index+1 < len(matching)
		pod := node.Name
		if pod == "" {
			pod = node.ID
		}
		text := content.Text
		if content.HasMore {
			text = text[:strings.LastIndexByte(text, '\n')+1]
		}
		for line := range strings.SplitSeq(text, "\n") {
			if line != "" {
				entries = append(entries, argoapi.WorkflowLogEntry{PodName: pod, Content: line})
			}
		}
	}
	note := "Read retained log artifacts declared by the workflow."
	if truncated {
		note = "Retained logs are a bounded prefix; increase max_bytes or select node_id to inspect a narrower result."
	}
	return entries, truncated, note, nil
}

func buildWorkflowLogsResult(namespace, name, container, podName, search string, maxLines, maxBytes int, entries []argoapi.WorkflowLogEntry, source string, truncated bool, note string) (*genargo.WorkflowLogsResult, error) {
	total := len(entries)
	filtered := entries
	if search != "" {
		filtered = filterLogs(entries, search)
	}
	matching := len(filtered)
	if maxLines > 0 && len(filtered) > maxLines {
		filtered = filtered[len(filtered)-maxLines:]
		truncated = true
	}
	rendered, returned := renderLogs(filtered, maxBytes)
	if returned < len(filtered) {
		truncated = true
		note = strings.TrimSpace(note + " max_bytes omitted complete entries from the rendered logs.")
	}
	if !utf8.ValidString(rendered) {
		return nil, fmt.Errorf("rendered logs are not valid UTF-8")
	}
	res := &genargo.WorkflowLogsResult{Namespace: namespace, Workflow: name, Container: container, TotalLines: total, MatchingLines: matching, ReturnedLines: returned, Logs: rendered, Source: source, Truncated: truncated}
	if podName != "" {
		res.Pod = &podName
	}
	if search != "" {
		res.SearchTerm = &search
	}
	if maxLines > 0 {
		res.MaxLines = &maxLines
	}
	if search != "" && matching == 0 {
		note = strings.TrimSpace(note + " " + fmt.Sprintf("No log entries matched %q among the %d entries returned by Argo.", search, total))
	} else if matching > len(filtered) {
		note = strings.TrimSpace(note + " " + fmt.Sprintf("max_lines selected the last %d of %d matching entries before the output byte cap.", len(filtered), matching))
	}
	if note != "" {
		res.Note = &note
	}
	return res, nil
}

func liveLogNote(name, namespace, container string, entries []argoapi.WorkflowLogEntry, truncated, tailed bool) string {
	if truncated {
		if tailed {
			return "max_bytes limited collection to a prefix of the live tail window. Search and counts cover only the collected entries."
		}
		return "Live logs are a bounded prefix; counts and tail filtering apply only within collected content."
	}
	if len(entries) == 0 {
		return fmt.Sprintf("Argo returned no log entries for Workflow %q in namespace %q and container %q. The pods may have produced no logs, may have been removed, or logs may no longer be retained.", name, namespace, container)
	}
	return ""
}

func filterLogs(entries []argoapi.WorkflowLogEntry, search string) []argoapi.WorkflowLogEntry {
	lowered := strings.ToLower(search)
	out := make([]argoapi.WorkflowLogEntry, 0, len(entries))
	for _, entry := range entries {
		if strings.Contains(strings.ToLower(entry.Content), lowered) || strings.Contains(strings.ToLower(entry.PodName), lowered) {
			out = append(out, entry)
		}
	}
	return out
}

func renderLogs(entries []argoapi.WorkflowLogEntry, maxBytes int) (string, int) {
	var rendered strings.Builder
	for i, entry := range entries {
		size := len(entry.Content)
		if entry.PodName != "" {
			size += len(entry.PodName) + len("[] ")
		}
		if i > 0 {
			size++
		}
		if size > maxBytes-rendered.Len() {
			return rendered.String(), i
		}
		if i > 0 {
			rendered.WriteByte('\n')
		}
		if entry.PodName != "" {
			rendered.WriteByte('[')
			rendered.WriteString(entry.PodName)
			rendered.WriteString("] ")
		}
		rendered.WriteString(entry.Content)
	}
	return rendered.String(), len(entries)
}
