package service

import (
	"context"
	"time"

	genargo "github.com/CaliLuke/go-argo-mcp/gen/argo"
	"github.com/CaliLuke/go-argo-mcp/internal/version"
)

func (s *ArgoService) GetServerContext(ctx context.Context) (*genargo.ServerContextResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := &genargo.ServerContextResult{
		BuildVersion: s.buildVersion, McpVersion: version.MCPVersion, Transport: s.transport,
		DefaultNamespace:  s.defaultNamespace,
		AllowedNamespaces: append([]string{}, s.policy.AllowedNamespaces...), DeniedNamespaces: append([]string{}, s.policy.DeniedNamespaces...),
		AllowMutations:         s.policy.AllowMutations,
		AllowRetry:             s.policy.canRetry(),
		AllowRestartSuccessful: s.policy.canRestartSuccessful(),
		AllowDestructive:       s.policy.canTerminate(),
		RequireConfirmation:    s.policy.RequireConfirmation,
		ArgoConfigured:         s.client.Enabled(), KubernetesConfigured: s.kubernetes != nil,
		ArgoStatus: "unconfigured", Note: "Namespace policy is local server configuration and is not a Kubernetes RBAC enumeration.",
	}
	if !result.ArgoConfigured {
		return result, nil
	}
	versionCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	upstream, err := s.client.GetVersion(versionCtx)
	if parentErr := ctx.Err(); parentErr != nil {
		return nil, parentErr
	}
	if err != nil {
		reason, status := classifyArgoFailure(err)
		result.ArgoStatus = "unavailable"
		result.ArgoStatusReason = &reason
		if status != 0 {
			result.ArgoHTTPStatus = &status
		}
		return result, nil
	}
	result.ArgoStatus = "available"
	result.ArgoVersion = &upstream
	return result, nil
}
