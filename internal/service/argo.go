package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"time"

	loom "github.com/CaliLuke/loom/pkg"

	genargo "github.com/CaliLuke/go-argo-mcp/gen/argo"
	"github.com/CaliLuke/go-argo-mcp/internal/argoapi"
	"github.com/CaliLuke/go-argo-mcp/internal/confirmation"
)

const (
	defaultLimit         = 50
	defaultCronHistLimit = 10
	maximumListLimit     = 200
)

type Policy struct {
	AllowMutations         bool
	AllowRetry             bool
	AllowRestartSuccessful bool
	AllowDestructive       bool
	RequireConfirmation    bool
	AllowedNamespaces      []string
	DeniedNamespaces       []string
}

func (p Policy) canRetry() bool             { return p.AllowMutations && p.AllowRetry }
func (p Policy) canRestartSuccessful() bool { return p.canRetry() && p.AllowRestartSuccessful }
func (p Policy) canTerminate() bool         { return p.AllowMutations && p.AllowDestructive }

type ArgoService struct {
	client           *argoapi.Client
	defaultNamespace string
	policy           Policy
	confirmations    *confirmation.Manager
	buildVersion     string
	transport        string
	kubernetes       KubernetesDiagnostics
}

type KubernetesDiagnostics interface {
	Diagnose(ctx context.Context, namespace, name, workflowUID, podName string, limit int, continueToken string) (*genargo.WorkflowPodDiagnosticsResult, error)
}

type ArgoServiceConfig struct {
	Client           *argoapi.Client
	DefaultNamespace string
	Policy           Policy
	Confirmations    *confirmation.Manager
	BuildVersion     string
	Transport        string
	Kubernetes       KubernetesDiagnostics
}

func NewArgoService(config ArgoServiceConfig) *ArgoService {
	namespace := stringDefault(config.DefaultNamespace, "default")
	confirmations := config.Confirmations
	if confirmations == nil {
		confirmations = confirmation.New(confirmation.Config{})
	}
	return &ArgoService{
		client:           config.Client,
		defaultNamespace: namespace,
		policy:           config.Policy,
		confirmations:    confirmations,
		buildVersion:     config.BuildVersion,
		transport:        config.Transport,
		kubernetes:       normalizedKubernetesDiagnostics(config.Kubernetes),
	}
}

func normalizedKubernetesDiagnostics(value KubernetesDiagnostics) KubernetesDiagnostics {
	if value == nil {
		return nil
	}
	ref := reflect.ValueOf(value)
	switch ref.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		if ref.IsNil() {
			return nil
		}
	}
	return value
}

func (s *ArgoService) ListWorkflows(ctx context.Context, payload *genargo.ListWorkflowsPayload) (*genargo.ListWorkflowsResult, error) {
	namespace, err := s.namespace(payload.Namespace)
	if err != nil {
		return nil, err
	}
	filters := argoapi.WorkflowFilters{
		Status:        stringPtrValue(payload.Status),
		LabelSelector: stringPtrValue(payload.LabelSelector),
		NamePrefix:    pointerValue(payload.NamePrefix),
	}
	limit, err := collectionLimit(payload.Limit, defaultLimit)
	if err != nil {
		return nil, err
	}
	continueToken := pointerValue(payload.Continue)

	client, err := s.requireClient()
	if err != nil {
		return nil, err
	}
	page, err := client.ListWorkflows(ctx, namespace, filters, limit, continueToken)
	if err != nil {
		return nil, mapArgoError(err, argoTarget{action: "list", resource: "Workflows", namespace: namespace})
	}

	workflows := make([]*genargo.WorkflowSummary, 0, len(page.Items))
	for _, item := range page.Items {
		workflows = append(workflows, workflowSummary(&item))
	}
	return &genargo.ListWorkflowsResult{
		Workflows:     workflows,
		Count:         len(workflows),
		Namespace:     &namespace,
		Source:        "argo",
		HasMore:       page.Continue != "",
		Continue:      optional(page.Continue),
		Status:        optional(filters.Status),
		LabelSelector: optional(filters.LabelSelector),
		NamePrefix:    optional(filters.NamePrefix),
	}, nil
}

func (s *ArgoService) GetWorkflow(ctx context.Context, payload *genargo.GetWorkflowPayload) (*genargo.WorkflowDetailResult, error) {
	namespace, name, err := s.resource(payload.Namespace, payload.Name)
	if err != nil {
		return nil, err
	}

	client, err := s.requireClient()
	if err != nil {
		return nil, err
	}
	detail, err := client.GetWorkflow(ctx, namespace, name)
	if err != nil {
		return nil, mapArgoError(err, argoTarget{action: "get", resource: "Workflow", namespace: namespace, name: name, listTool: "list_workflows"})
	}

	return workflowDetailResult(detail), nil
}

func workflowDetailResult(detail *argoapi.WorkflowDetail) *genargo.WorkflowDetailResult {
	item := detail.Summary
	return &genargo.WorkflowDetailResult{
		Name:        item.Name,
		Namespace:   item.Namespace,
		Status:      stringDefault(item.Status, "Unknown"),
		Progress:    optional(item.Progress),
		StartedAt:   optional(item.StartedAt),
		FinishedAt:  optional(item.FinishedAt),
		Duration:    formatDuration(item.StartedAt, item.FinishedAt),
		Message:     optional(detail.Message),
		Labels:      detail.Labels,
		Annotations: detail.Annotations,
		Parameters:  detail.Parameters,
		Outputs:     detail.Outputs,
	}
}

func (s *ArgoService) TerminateWorkflow(ctx context.Context, payload *genargo.TerminateWorkflowPayload) (*genargo.ActionResult, error) {
	namespace, name, err := s.resource(payload.Namespace, payload.Name)
	if err != nil {
		return nil, err
	}
	reason := strings.TrimSpace(payload.Reason)
	if reason == "" {
		return nil, invalidInput("reason is required")
	}
	if !s.policy.canTerminate() {
		return deniedActionResult("terminate_workflow", namespace, name, "MCP_ALLOW_DESTRUCTIVE"), nil
	}
	client, err := s.requireClient()
	if err != nil {
		return nil, err
	}
	scope := "terminate_workflow:" + reason
	if payload.DryRun == nil || *payload.DryRun {
		res := actionResult("dry_run", fmt.Sprintf("Termination preview generated for Workflow %q in namespace %q; no Argo request was made.", name, namespace), namespace, name)
		res.Preview = new(fmt.Sprintf("Would terminate Workflow %q in namespace %q for reason %q.", name, namespace, reason))
		res.Reason = &reason
		s.previewInstructions(res, "terminate_workflow", "reason", scope)
		return res, nil
	}
	if s.policy.RequireConfirmation && !s.confirmations.Consume(stringPtrValue(payload.ConfirmationToken), scope, namespace, name) {
		return nil, invalidConfirmation("terminate_workflow", "reason", namespace, name)
	}
	if err := client.TerminateWorkflow(ctx, namespace, name); err != nil {
		return nil, mapMutationError(err, argoTarget{action: "terminate", resource: "Workflow", namespace: namespace, name: name, listTool: "list_workflows"})
	}
	res := actionResult("ok", fmt.Sprintf("Workflow %q in namespace %q was terminated.", name, namespace), namespace, name)
	res.Reason = &reason
	return res, nil
}

func (s *ArgoService) RetryWorkflow(ctx context.Context, payload *genargo.RetryWorkflowPayload) (*genargo.ActionResult, error) {
	namespace, name, err := s.resource(payload.Namespace, payload.Name)
	if err != nil {
		return nil, err
	}
	restartSuccessful := payload.RestartSuccessful != nil && *payload.RestartSuccessful
	if restartSuccessful && !s.policy.canRestartSuccessful() {
		return deniedActionResult("retry_workflow", namespace, name, "MCP_ALLOW_RETRY", "MCP_ALLOW_RESTART_SUCCESSFUL"), nil
	}
	if !s.policy.canRetry() {
		return deniedActionResult("retry_workflow", namespace, name, "MCP_ALLOW_RETRY"), nil
	}
	client, err := s.requireClient()
	if err != nil {
		return nil, err
	}
	scope := fmt.Sprintf("retry_workflow:restart_successful=%t", restartSuccessful)
	if payload.DryRun == nil || *payload.DryRun {
		res := actionResult("dry_run", fmt.Sprintf("Retry preview generated for Workflow %q in namespace %q; no Argo request was made.", name, namespace), namespace, name)
		res.Preview = new(fmt.Sprintf("Would retry Workflow %q in namespace %q with restart_successful=%t.", name, namespace, restartSuccessful))
		res.RestartSuccessful = &restartSuccessful
		s.previewInstructions(res, "retry_workflow", "restart_successful", scope)
		return res, nil
	}
	if s.policy.RequireConfirmation && !s.confirmations.Consume(stringPtrValue(payload.ConfirmationToken), scope, namespace, name) {
		return nil, invalidConfirmation("retry_workflow", "restart_successful", namespace, name)
	}
	if err := client.RetryWorkflow(ctx, namespace, name, restartSuccessful); err != nil {
		return nil, mapMutationError(err, argoTarget{action: "retry", resource: "Workflow", namespace: namespace, name: name, listTool: "list_workflows"})
	}
	res := actionResult("ok", fmt.Sprintf("Retry was initiated for Workflow %q in namespace %q.", name, namespace), namespace, name)
	res.RestartSuccessful = &restartSuccessful
	return res, nil
}

func (s *ArgoService) previewInstructions(res *genargo.ActionResult, tool, field, scope string) {
	instructions := fmt.Sprintf("Call %s once with the same name, namespace, and %s, dry_run=false", tool, field)
	if s.policy.RequireConfirmation {
		res.ConfirmationToken = new(s.confirmations.Issue(scope, *res.Namespace, *res.Name))
		instructions += ", and the returned confirmation_token"
	}
	res.Instructions = new(instructions + ".")
}

func invalidConfirmation(tool, field, namespace, name string) error {
	err := genargo.MakeConfirmationInvalid(fmt.Errorf("invalid confirmation token for %s %s/%s", tool, namespace, name))
	return loom.WithErrorRemedy(err, &loom.ErrorRemedy{
		Code:        "argo.confirmation.refresh",
		SafeMessage: fmt.Sprintf("Confirmation for Workflow %q in namespace %q is invalid, expired, already used, or scoped to different inputs.", name, namespace),
		RetryHint:   fmt.Sprintf("Run %s again with the same name, namespace, and %s in dry-run mode, then use the new confirmation_token once. No Argo request was made.", tool, field),
	})
}

func (s *ArgoService) ListCronWorkflows(ctx context.Context, payload *genargo.ListCronWorkflowsPayload) (*genargo.ListCronWorkflowsResult, error) {
	namespace, err := s.namespace(payload.Namespace)
	if err != nil {
		return nil, err
	}
	suspended := payload.Suspended
	limit, err := collectionLimit(payload.Limit, defaultLimit)
	if err != nil {
		return nil, err
	}
	continueToken := pointerValue(payload.Continue)
	client, err := s.requireClient()
	if err != nil {
		return nil, err
	}
	page, err := client.ListCronWorkflows(ctx, namespace, suspended, limit, continueToken)
	if err != nil {
		return nil, mapArgoError(err, argoTarget{action: "list", resource: "CronWorkflows", namespace: namespace})
	}
	out := make([]*genargo.CronWorkflowSummary, 0, len(page.Items))
	for _, item := range page.Items {
		out = append(out, &genargo.CronWorkflowSummary{
			Name:      item.Name,
			Namespace: item.Namespace,
			Schedule:  optional(item.Schedule),
			Schedules: item.Schedules,
			Timezone:  optional(item.Timezone),
			Suspended: &item.Suspended,
		})
	}
	return &genargo.ListCronWorkflowsResult{
		CronWorkflows: out,
		Count:         len(out),
		Namespace:     &namespace,
		Source:        "argo",
		HasMore:       page.Continue != "",
		Continue:      optional(page.Continue),
		Suspended:     suspended,
	}, nil
}

func (s *ArgoService) GetCronWorkflow(ctx context.Context, payload *genargo.GetCronWorkflowPayload) (*genargo.CronWorkflowDetailResult, error) {
	namespace, name, err := s.resource(payload.Namespace, payload.Name)
	if err != nil {
		return nil, err
	}
	client, err := s.requireClient()
	if err != nil {
		return nil, err
	}
	item, err := client.GetCronWorkflow(ctx, namespace, name)
	if err != nil {
		return nil, mapArgoError(err, argoTarget{action: "get", resource: "CronWorkflow", namespace: namespace, name: name, listTool: "list_cron_workflows"})
	}
	return &genargo.CronWorkflowDetailResult{
		Name:              item.Name,
		Source:            "argo",
		Namespace:         &item.Namespace,
		Suspended:         &item.Suspended,
		Schedule:          optional(item.Schedule),
		Schedules:         item.Schedules,
		Timezone:          optional(item.Timezone),
		LastScheduledTime: optional(item.LastScheduledTime),
		NextScheduledTime: optional(item.NextScheduledTime),
	}, nil
}

func (s *ArgoService) ToggleCronSuspension(ctx context.Context, payload *genargo.ToggleCronSuspensionPayload) (*genargo.ActionResult, error) {
	namespace, name, err := s.resource(payload.Namespace, payload.Name)
	if err != nil {
		return nil, err
	}
	if !s.policy.AllowMutations {
		return deniedActionResult("toggle_cron_suspension", namespace, name), nil
	}
	client, err := s.requireClient()
	if err != nil {
		return nil, err
	}
	if err := client.ToggleCronSuspension(ctx, namespace, name, payload.Suspend); err != nil {
		return nil, mapMutationError(err, argoTarget{action: suspensionAction(payload.Suspend), resource: "CronWorkflow", namespace: namespace, name: name, listTool: "list_cron_workflows"})
	}
	return actionResult("ok", fmt.Sprintf("CronWorkflow %q in namespace %q was %s.", name, namespace, suspensionVerb(payload.Suspend)), namespace, name), nil
}

func (s *ArgoService) ListWorkflowTemplates(ctx context.Context, payload *genargo.ListWorkflowTemplatesPayload) (*genargo.ListWorkflowTemplatesResult, error) {
	namespace, err := s.namespace(payload.Namespace)
	if err != nil {
		return nil, err
	}
	labelSelector := stringPtrValue(payload.LabelSelector)
	limit, err := collectionLimit(payload.Limit, defaultLimit)
	if err != nil {
		return nil, err
	}
	continueToken := pointerValue(payload.Continue)
	client, err := s.requireClient()
	if err != nil {
		return nil, err
	}
	page, err := client.ListWorkflowTemplates(ctx, namespace, labelSelector, limit, continueToken)
	if err != nil {
		return nil, mapArgoError(err, argoTarget{action: "list", resource: "WorkflowTemplates", namespace: namespace})
	}
	out := make([]*genargo.TemplateSummary, 0, len(page.Items))
	for _, item := range page.Items {
		out = append(out, &genargo.TemplateSummary{
			Name: item.Name, Namespace: optional(item.Namespace), Entrypoint: optional(item.Entrypoint),
		})
	}
	return &genargo.ListWorkflowTemplatesResult{
		Templates:     out,
		Count:         len(out),
		Namespace:     &namespace,
		Source:        "argo",
		HasMore:       page.Continue != "",
		Continue:      optional(page.Continue),
		LabelSelector: optional(labelSelector),
	}, nil
}

func (s *ArgoService) GetWorkflowTemplate(ctx context.Context, payload *genargo.GetWorkflowTemplatePayload) (*genargo.WorkflowTemplateDetailResult, error) {
	namespace, name, err := s.resource(payload.Namespace, payload.Name)
	if err != nil {
		return nil, err
	}
	client, err := s.requireClient()
	if err != nil {
		return nil, err
	}
	item, err := client.GetWorkflowTemplate(ctx, namespace, name)
	if err != nil {
		return nil, mapArgoError(err, argoTarget{action: "get", resource: "WorkflowTemplate", namespace: namespace, name: name, listTool: "list_workflow_templates"})
	}
	return &genargo.WorkflowTemplateDetailResult{
		Name:          item.Name,
		Source:        "argo",
		TemplateNames: item.TemplateNames,
		Entrypoint:    optional(item.Entrypoint),
		Namespace:     optional(item.Namespace),
	}, nil
}

func (s *ArgoService) ListClusterWorkflowTemplates(ctx context.Context, payload *genargo.ListClusterWorkflowTemplatesPayload) (*genargo.ListClusterWorkflowTemplatesResult, error) {
	labelSelector := stringPtrValue(payload.LabelSelector)
	limit, err := collectionLimit(payload.Limit, defaultLimit)
	if err != nil {
		return nil, err
	}
	continueToken := pointerValue(payload.Continue)
	client, err := s.requireClient()
	if err != nil {
		return nil, err
	}
	page, err := client.ListClusterWorkflowTemplates(ctx, labelSelector, limit, continueToken)
	if err != nil {
		return nil, mapArgoError(err, argoTarget{action: "list", resource: "ClusterWorkflowTemplates"})
	}
	out := make([]*genargo.ClusterWorkflowTemplateSummary, 0, len(page.Items))
	for _, item := range page.Items {
		out = append(out, &genargo.ClusterWorkflowTemplateSummary{Name: item.Name, Entrypoint: optional(item.Entrypoint)})
	}
	return &genargo.ListClusterWorkflowTemplatesResult{
		Templates:     out,
		Count:         len(out),
		Source:        "argo",
		HasMore:       page.Continue != "",
		Continue:      optional(page.Continue),
		LabelSelector: optional(labelSelector),
	}, nil
}

func (s *ArgoService) GetClusterWorkflowTemplate(ctx context.Context, payload *genargo.GetClusterWorkflowTemplatePayload) (*genargo.ClusterWorkflowTemplateDetailResult, error) {
	name, err := resourceName(payload.Name)
	if err != nil {
		return nil, err
	}
	client, err := s.requireClient()
	if err != nil {
		return nil, err
	}
	item, err := client.GetClusterWorkflowTemplate(ctx, name)
	if err != nil {
		return nil, mapArgoError(err, argoTarget{action: "get", resource: "ClusterWorkflowTemplate", name: name, listTool: "list_cluster_workflow_templates"})
	}
	return &genargo.ClusterWorkflowTemplateDetailResult{
		Name:          item.Name,
		Source:        "argo",
		TemplateNames: item.TemplateNames,
		Entrypoint:    optional(item.Entrypoint),
	}, nil
}

func (s *ArgoService) GetCronHistory(ctx context.Context, payload *genargo.GetCronHistoryPayload) (*genargo.CronHistoryResult, error) {
	namespace, name, err := s.resource(payload.Namespace, payload.Name)
	if err != nil {
		return nil, err
	}
	limit, err := collectionLimit(payload.Limit, defaultCronHistLimit)
	if err != nil {
		return nil, err
	}
	continueToken := pointerValue(payload.Continue)
	client, err := s.requireClient()
	if err != nil {
		return nil, err
	}
	page, err := client.GetCronHistory(ctx, namespace, name, limit, continueToken)
	if err != nil {
		return nil, mapArgoError(err, argoTarget{action: "get execution history for", resource: "CronWorkflow", namespace: namespace, name: name, listTool: "list_cron_workflows"})
	}
	out := make([]*genargo.CronHistoryEntry, 0, len(page.Items))
	for _, entry := range page.Items {
		out = append(out, &genargo.CronHistoryEntry{
			Name:       entry.Name,
			Status:     optional(entry.Status),
			StartedAt:  optional(entry.StartedAt),
			FinishedAt: optional(entry.FinishedAt),
			Duration:   formatDuration(entry.StartedAt, entry.FinishedAt),
		})
	}
	return &genargo.CronHistoryResult{
		Name:      name,
		Namespace: &namespace,
		History:   out,
		Count:     len(out),
		Source:    "argo",
		HasMore:   page.Continue != "",
		Continue:  optional(page.Continue),
	}, nil
}

func collectionLimit(limit, defaultValue int) (int, error) {
	if limit == 0 {
		return defaultValue, nil
	}
	if limit < 0 || limit > maximumListLimit {
		return 0, invalidInput(fmt.Sprintf("limit must be between 1 and %d", maximumListLimit))
	}
	return limit, nil
}

func pointerValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func (s *ArgoService) requireClient() (*argoapi.Client, error) {
	if !s.client.Enabled() {
		return nil, genargo.MakeConfigurationError(fmt.Errorf("ARGO_BASE_URL is required"))
	}
	return s.client, nil
}

type argoTarget struct {
	action    string
	resource  string
	namespace string
	name      string
	listTool  string
}

func (t argoTarget) describe() string {
	target := t.resource
	if t.name != "" {
		target = fmt.Sprintf("%s %q", target, t.name)
	}
	if t.namespace != "" {
		target += fmt.Sprintf(" in namespace %q", t.namespace)
	}
	return target
}

func (t argoTarget) notFoundHint() string {
	if t.listTool != "" {
		if t.namespace != "" {
			return fmt.Sprintf("Call %s for namespace %q to discover valid names, or correct the name and namespace.", t.listTool, t.namespace)
		}
		return fmt.Sprintf("Call %s to discover valid names, or correct the name.", t.listTool)
	}
	return "Check the requested resource and server configuration before retrying."
}

func mapArgoError(err error, target argoTarget) error {
	reason, status := classifyArgoFailure(err)
	if reason == "http_error" {
		switch status {
		case http.StatusNotFound:
			return loom.WithErrorRemedy(genargo.MakeArgoNotFound(err), &loom.ErrorRemedy{
				Code:        "argo.resource.not_found",
				SafeMessage: fmt.Sprintf("%s was not found.", target.describe()),
				RetryHint:   target.notFoundHint(),
			})
		case http.StatusUnauthorized, http.StatusForbidden:
			return loom.WithErrorRemedy(genargo.MakeArgoAccessDenied(err), &loom.ErrorRemedy{
				Code:        "argo.access.denied",
				SafeMessage: fmt.Sprintf("Argo denied access while trying to %s %s.", target.action, target.describe()),
				RetryHint:   "Check the Argo credentials and RBAC permissions used by this server before retrying.",
			})
		default:
			if status >= 400 && status < 500 {
				return loom.WithErrorRemedy(genargo.MakeArgoRequestRejected(err), &loom.ErrorRemedy{
					Code:        "argo.request.rejected",
					SafeMessage: fmt.Sprintf("Argo rejected the request to %s %s.", target.action, target.describe()),
					RetryHint:   "Check the tool inputs and the resource's current state before retrying.",
				})
			}
		}
	}
	return loom.WithErrorRemedy(genargo.MakeArgoAPIError(err), &loom.ErrorRemedy{
		Code:        "argo.api.retry",
		SafeMessage: fmt.Sprintf("Argo failed while trying to %s %s.", target.action, target.describe()),
		RetryHint:   argoFailureHint(reason, status),
	})
}

func classifyArgoFailure(err error) (reason string, status int) {
	var httpErr *argoapi.HTTPError
	if errors.As(err, &httpErr) {
		return "http_error", httpErr.StatusCode
	}
	var responseErr *argoapi.ResponseError
	if errors.As(err, &responseErr) {
		status = responseErr.StatusCode
	}
	var networkErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &networkErr) && networkErr.Timeout()) {
		return "timeout", status
	}
	var transportErr *url.Error
	if networkErr != nil || errors.As(err, &transportErr) {
		return "transport_error", status
	}
	if responseErr != nil {
		return "invalid_response", status
	}
	return "unknown", status
}

func argoFailureHint(reason string, status int) string {
	switch reason {
	case "http_error":
		if status >= 500 {
			return fmt.Sprintf("Argo returned HTTP %d. Check the Argo API and proxy health before retrying.", status)
		}
		return fmt.Sprintf("Argo returned HTTP %d. Check the API route and reverse proxy configuration before retrying.", status)
	case "timeout":
		return "The Argo request timed out. Check the Argo API response time and network path before retrying."
	case "transport_error":
		return "The server could not reach the Argo API. Check network connectivity and TLS configuration before retrying."
	case "invalid_response":
		return fmt.Sprintf("Argo returned HTTP %d with an invalid response. Check the configured API route and proxy response before retrying.", status)
	default:
		return "Verify Argo connectivity and credentials, then retry the same request."
	}
}

func mapNewArgoError(err error, target argoTarget) error {
	var named loom.LoomErrorNamer
	if errors.As(err, &named) {
		return err
	}
	var httpErr *argoapi.HTTPError
	if errors.As(err, &httpErr) {
		switch httpErr.StatusCode {
		case http.StatusBadRequest, http.StatusUnprocessableEntity:
			return loom.WithErrorRemedy(genargo.MakeInvalidInput(err), &loom.ErrorRemedy{Code: "argo.input.invalid", SafeMessage: fmt.Sprintf("Argo rejected invalid input while trying to %s %s.", target.action, target.describe()), RetryHint: "Correct the tool input before retrying."})
		case http.StatusConflict:
			return loom.WithErrorRemedy(genargo.MakeInvalidState(err), &loom.ErrorRemedy{Code: "argo.state.invalid", SafeMessage: fmt.Sprintf("%s is not in a state that permits this action.", target.describe()), RetryHint: "Inspect the current workflow state before retrying."})
		case http.StatusTooManyRequests:
			return loom.WithErrorRemedy(genargo.MakeArgoAPIError(err), &loom.ErrorRemedy{Code: "argo.api.retry", SafeMessage: fmt.Sprintf("Argo temporarily failed while trying to %s %s.", target.action, target.describe()), RetryHint: "Wait briefly, then retry after checking current workflow state."})
		}
	}
	return mapArgoError(err, target)
}

func mapMutationError(err error, target argoTarget) error {
	mapped := mapNewArgoError(err, target)
	remedy := loom.ExtractErrorRemedy(mapped)
	if remedy == nil {
		return mapped
	}
	copy := *remedy
	copy.RetryHint = "The mutation may have reached Argo. Check the workflow's current state before deciding whether to retry; the server will not retry automatically."
	var serviceErr *loom.ServiceError
	if errors.As(mapped, &serviceErr) {
		return loom.WithErrorRemedy(serviceErr, &copy)
	}
	return mapped
}

func (s *ArgoService) namespace(value *string) (string, error) {
	namespace := stringDefault(pointerValue(value), s.defaultNamespace)
	if len(namespace) > 63 || strings.Contains(namespace, ".") || !argoapi.ValidPodName(namespace) {
		return "", invalidInput("an exact Kubernetes namespace is required")
	}
	if namespaceInList(namespace, s.policy.DeniedNamespaces) {
		return "", namespaceDeniedError(namespace, fmt.Errorf("namespace %q is explicitly denied", namespace))
	}
	if len(s.policy.AllowedNamespaces) > 0 && !namespaceInList(namespace, s.policy.AllowedNamespaces) {
		return "", namespaceDeniedError(namespace, fmt.Errorf("namespace %q is not in the allow list", namespace))
	}
	return namespace, nil
}

func (s *ArgoService) resource(ns *string, rawName string) (string, string, error) {
	namespace, err := s.namespace(ns)
	if err != nil {
		return "", "", err
	}
	name, err := resourceName(rawName)
	return namespace, name, err
}

func resourceName(rawName string) (string, error) {
	name := strings.TrimSpace(rawName)
	// Argo resources and pods use the same DNS subdomain syntax.
	if !argoapi.ValidPodName(name) {
		return "", invalidInput("an exact Kubernetes resource name is required")
	}
	return name, nil
}

func namespaceDeniedError(namespace string, cause error) error {
	return loom.WithErrorRemedy(genargo.MakeNamespaceDenied(cause), &loom.ErrorRemedy{
		Code:        "argo.namespace.denied",
		SafeMessage: fmt.Sprintf("Namespace %q is denied by the MCP namespace policy.", namespace),
		RetryHint:   "Use a namespace allowed by MCP_NAMESPACES_ALLOW and absent from MCP_NAMESPACES_DENY. No Argo request was made.",
	})
}

func namespaceInList(namespace string, entries []string) bool {
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "*" || entry == namespace {
			return true
		}
	}
	return false
}

func actionResult(status, message, namespace, name string) *genargo.ActionResult {
	return &genargo.ActionResult{
		Status:    status,
		Message:   message,
		Namespace: &namespace,
		Name:      &name,
	}
}

func deniedActionResult(toolName, namespace, name string, flags ...string) *genargo.ActionResult {
	res := actionResult("denied", fmt.Sprintf("%s is disabled by server policy.", toolName), namespace, name)
	settings := "MCP_ALLOW_MUTATIONS=true"
	for _, flag := range flags {
		settings += " and " + flag + "=true"
	}
	res.Instructions = new("Ask the server operator to set " + settings + " and restart the server. No Argo request was made.")
	return res
}

func formatDuration(startedAt, finishedAt string) *string {
	start, err := time.Parse(time.RFC3339, startedAt)
	if err != nil {
		return nil
	}
	end := time.Now()
	if finishedAt != "" {
		end, err = time.Parse(time.RFC3339, finishedAt)
		if err != nil {
			return nil
		}
	}
	if end.Before(start) {
		return nil
	}
	return new(end.Sub(start).Truncate(time.Second).String())
}

func suspensionVerb(suspend bool) string {
	if suspend {
		return "suspended"
	}
	return "resumed"
}

func suspensionAction(suspend bool) string {
	if suspend {
		return "suspend"
	}
	return "resume"
}

func stringPtrValue(value *string) string {
	return strings.TrimSpace(pointerValue(value))
}

func stringDefault(value, fallback string) string {
	if got := strings.TrimSpace(value); got != "" {
		return got
	}
	return fallback
}
