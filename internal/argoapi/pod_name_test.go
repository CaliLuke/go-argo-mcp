package argoapi

import (
	"strings"
	"testing"
)

func TestLivePodNameUsesArgoNamingFormats(t *testing.T) {
	longTemplate := strings.Repeat("x", 250)
	wideID := "18446744073709551615"
	for _, tc := range []struct {
		name   string
		format string
		node   WorkflowNode
		want   string
	}{
		{"v1", "v1", WorkflowNode{ID: "build-123", Name: "build.compile", Type: "Pod"}, "build-123"},
		{"root", "v2", WorkflowNode{ID: "build", Name: "build", Type: "Pod", TemplateName: "root"}, "build"},
		{"default", "", WorkflowNode{ID: "build-123", Name: "build.compile", Type: "Pod", TemplateName: "compile"}, "build-compile-123"},
		{"wide ID", "v2", WorkflowNode{ID: "build-" + wideID, Name: "build.compile", Type: "Pod", TemplateName: longTemplate}, "build-" + strings.Repeat("x", 226) + "-" + wideID},
		{"invalid target", "v1", WorkflowNode{ID: "build,x=y", Name: "build.compile", Type: "Pod"}, ""},
		{"unknown format", "v3", WorkflowNode{ID: "build-123", Name: "build.compile", Type: "Pod"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf := &WorkflowData{
				Detail: WorkflowDetail{Summary: WorkflowSummary{Name: "build"}, Annotations: map[string]string{podNameFormatAnnotation: tc.format}},
				Nodes:  []WorkflowNode{tc.node},
			}
			if got := wf.LivePodName(tc.node.ID); got != tc.want {
				t.Fatalf("resolved pod %q, want %q", got, tc.want)
			}
		})
	}
}
