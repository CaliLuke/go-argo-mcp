package argoapi

import (
	"hash/fnv"
	"regexp"
	"strconv"
	"strings"
)

const (
	podNameFormatAnnotation = "workflows.argoproj.io/pod-name-format"
	maxPodNameLength        = 253
)

var podNamePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

func ValidPodName(name string) bool {
	return len(name) <= maxPodNameLength && podNamePattern.MatchString(name)
}

func (w *WorkflowData) LivePodName(nodeID string) string {
	for _, node := range w.Nodes {
		if node.ID != nodeID || node.Type != "Pod" {
			continue
		}
		name := livePodName(w.Detail.Summary.Name, w.Detail.Annotations[podNameFormatAnnotation], node)
		if ValidPodName(name) {
			return name
		}
		break
	}
	return ""
}

// Match the Argo controller and UI naming formats. The v2 suffix normally
// comes from the node ID, which also preserves Argo's widened collision IDs.
func livePodName(workflowName, format string, node WorkflowNode) string {
	switch format {
	case "v1":
		return node.ID
	case "", "v2": // Argo's default when no format was recorded.
	default:
		return ""
	}
	if node.Name == workflowName {
		return workflowName
	}
	template := node.TemplateName
	if template == "" {
		template = node.podTemplateRef
	}
	prefix := workflowName
	if template != "" {
		prefix += "-" + template
	}
	suffix, ok := strings.CutPrefix(node.ID, workflowName+"-")
	if !ok {
		if node.Name == "" {
			return ""
		}
		hash := fnv.New32a()
		_, _ = hash.Write([]byte(node.Name))
		suffix = strconv.FormatUint(uint64(hash.Sum32()), 10)
	}
	if suffix == "" || len(suffix) >= maxPodNameLength-1 {
		return ""
	}
	// Argo v2 reserves ten digits and a separator, even for a short hash.
	maxPrefix := min(maxPodNameLength-11, maxPodNameLength-1-len(suffix))
	return prefix[:min(len(prefix), maxPrefix)] + "-" + suffix
}
