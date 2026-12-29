package argoapi

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/CaliLuke/go-argo-mcp/internal/argoapi/models"
)

type Config struct {
	BaseURL            string
	Token              string
	Username           string
	Password           string
	InsecureSkipVerify bool
	TLSServerName      string
	RequestTimeout     time.Duration
	HTTPClient         *http.Client
	WrapHTTPClient     func(*http.Client) *http.Client
}

type WorkflowSummary struct {
	Name       string
	Namespace  string
	Status     string
	Progress   string
	StartedAt  string
	FinishedAt string
}

type WorkflowDetail struct {
	Summary     WorkflowSummary
	Message     string
	Labels      map[string]string
	Annotations map[string]string
	Parameters  map[string]string
	Outputs     map[string]string
}

type CronWorkflowSummary struct {
	Name      string
	Namespace string
	Schedule  string
	Schedules []string
	Timezone  string
	Suspended bool
}

type CronWorkflowDetail struct {
	CronWorkflowSummary
	LastScheduledTime string
	NextScheduledTime string
}

type TemplateSummary struct {
	Name       string
	Namespace  string
	Entrypoint string
}

type TemplateDetail struct {
	TemplateSummary
	TemplateNames []string
}

type ClusterTemplateSummary struct {
	Name       string
	Entrypoint string
}

type ClusterTemplateDetail struct {
	ClusterTemplateSummary
	TemplateNames []string
}

type Page[T any] struct {
	Items    []T
	Continue string
}

type WorkflowFilters struct {
	Status        string
	LabelSelector string
	NamePrefix    string
}

const (
	defaultCollectionLimit = 50
	defaultHistoryLimit    = 10
	maximumCollectionLimit = 200
	maximumBackendPages    = 1000
	workflowPhaseLabel     = "workflows.argoproj.io/phase"
)

type Client struct {
	baseURL  string
	http     *http.Client
	token    string
	username string
	password string
}

var ErrWorkflowIdentityMismatch = errors.New("workflow identity mismatch")

type HTTPError struct {
	StatusCode int
	Endpoint   string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("argo returned status %d for %s", e.StatusCode, e.Endpoint)
}

type ResponseError struct {
	StatusCode int
	Err        error
}

func (e *ResponseError) Error() string { return e.Err.Error() }
func (e *ResponseError) Unwrap() error { return e.Err }

func New(config Config) *Client {
	timeout := config.RequestTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	client := &http.Client{}
	if config.HTTPClient != nil {
		*client = *config.HTTPClient
	}
	if client.Transport == nil {
		client.Transport = http.DefaultTransport
	}
	if transport, ok := client.Transport.(*http.Transport); ok {
		cloned := transport.Clone()
		if config.InsecureSkipVerify || config.TLSServerName != "" {
			if cloned.TLSClientConfig == nil {
				cloned.TLSClientConfig = &tls.Config{}
			}
			cloned.TLSClientConfig.InsecureSkipVerify = config.InsecureSkipVerify
			cloned.TLSClientConfig.ServerName = config.TLSServerName
		}
		client.Transport = cloned
	}
	client.Timeout = timeout
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if config.WrapHTTPClient != nil {
		client = config.WrapHTTPClient(client)
	}
	return &Client{
		baseURL:  strings.TrimRight(config.BaseURL, "/"),
		http:     client,
		token:    config.Token,
		username: config.Username,
		password: config.Password,
	}
}

func (c *Client) Enabled() bool {
	return c != nil && c.baseURL != ""
}

func (c *Client) endpoint(segments ...string) string {
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	return c.baseURL + "/api/v1/" + strings.Join(segments, "/")
}

func (c *Client) ListWorkflows(ctx context.Context, namespace string, filters WorkflowFilters, limit int, continueToken string) (Page[WorkflowSummary], error) {
	limit, err := boundedLimit(limit, defaultCollectionLimit)
	if err != nil {
		return Page[WorkflowSummary]{}, err
	}
	return c.listWorkflows(ctx, namespace, filters, limit, continueToken)
}

func (c *Client) listWorkflows(ctx context.Context, namespace string, filters WorkflowFilters, limit int, continueToken string) (Page[WorkflowSummary], error) {
	endpoint := c.endpoint("workflows", namespace)
	// Some Argo versions' default has-more check only consults archived rows.
	// Request remaining counts to preserve live-workflow cursors.
	query := map[string]string{"listOptions.fieldSelector": "ext.showRemainingItemCount=true"}
	selector := filters.LabelSelector
	if phase := canonicalWorkflowPhase(filters.Status); phase != "" {
		if selector != "" {
			selector += ","
		}
		selector += workflowPhaseLabel + "=" + phase
	}
	if selector != "" {
		query["listOptions.labelSelector"] = selector
	}
	return scanPages(ctx, c, endpoint, query, limit, continueToken, "workflow list",
		func(resp models.WorkflowList) ([]models.Workflow, string) { return resp.Items, resp.Metadata.Continue },
		func(item models.Workflow) (WorkflowSummary, bool) {
			if !inNamespace(item.Metadata, namespace) || !strings.HasPrefix(item.Metadata.Name, filters.NamePrefix) {
				return WorkflowSummary{}, false
			}
			summary := workflowSummaryFromModel(item)
			return summary, filters.Status == "" || strings.EqualFold(summary.Status, filters.Status)
		})
}

func canonicalWorkflowPhase(status string) string {
	for _, phase := range []string{"Pending", "Running", "Succeeded", "Failed", "Error"} {
		if strings.EqualFold(status, phase) {
			return phase
		}
	}
	return ""
}

func (c *Client) GetWorkflow(ctx context.Context, namespace, name string) (*WorkflowDetail, error) {
	resp, err := c.getWorkflow(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	detail := workflowDetailFromModel(resp)
	return &detail, nil
}

func (c *Client) getWorkflow(ctx context.Context, namespace, name string) (models.Workflow, error) {
	var resp models.Workflow
	if err := c.doJSON(ctx, http.MethodGet, c.endpoint("workflows", namespace, name), nil, nil, &resp); err != nil {
		return models.Workflow{}, err
	}
	if resp.Metadata.Name != name || !inNamespace(resp.Metadata, namespace) {
		return models.Workflow{}, ErrWorkflowIdentityMismatch
	}
	return resp, nil
}

// Some Argo responses omit the namespace on a namespace-scoped route.
func inNamespace(meta models.ObjectMeta, namespace string) bool {
	return meta.Name != "" && (meta.Namespace == "" || meta.Namespace == namespace)
}

func workflowDetailFromModel(resp models.Workflow) WorkflowDetail {
	return WorkflowDetail{
		Summary:     workflowSummaryFromModel(resp),
		Message:     resp.Status.Message,
		Labels:      nonnilStringMap(resp.Metadata.Labels),
		Annotations: nonnilStringMap(resp.Metadata.Annotations),
		Parameters:  renderParameters(resp.Spec.Arguments.Parameters),
		Outputs:     renderParameters(resp.Status.Outputs.Parameters),
	}
}

func (c *Client) RetryWorkflow(ctx context.Context, namespace, name string, restartSuccessful bool) error {
	endpoint := c.endpoint("workflows", namespace, name, "retry")
	body := models.WorkflowRetryRequest{
		Name:              name,
		Namespace:         namespace,
		RestartSuccessful: restartSuccessful,
	}
	return c.doJSON(ctx, http.MethodPut, endpoint, nil, body, nil)
}

func (c *Client) TerminateWorkflow(ctx context.Context, namespace, name string) error {
	endpoint := c.endpoint("workflows", namespace, name, "terminate")
	body := models.WorkflowTerminateRequest{Name: name, Namespace: namespace}
	return c.doJSON(ctx, http.MethodPut, endpoint, nil, body, nil)
}

func (c *Client) ListCronWorkflows(ctx context.Context, namespace string, suspended *bool, limit int, continueToken string) (Page[CronWorkflowSummary], error) {
	limit, err := boundedLimit(limit, defaultCollectionLimit)
	if err != nil {
		return Page[CronWorkflowSummary]{}, err
	}
	endpoint := c.endpoint("cron-workflows", namespace)
	query := map[string]string{}
	return scanPages(ctx, c, endpoint, query, limit, continueToken, "CronWorkflow list",
		func(resp models.CronWorkflowList) ([]models.CronWorkflow, string) {
			return resp.Items, resp.Metadata.Continue
		},
		func(item models.CronWorkflow) (CronWorkflowSummary, bool) {
			if !inNamespace(item.Metadata, namespace) || suspended != nil && item.Spec.Suspend != *suspended {
				return CronWorkflowSummary{}, false
			}
			return cronSummary(item, namespace), true
		})
}

func cronSummary(item models.CronWorkflow, namespace string) CronWorkflowSummary {
	summary := CronWorkflowSummary{
		Name:      item.Metadata.Name,
		Namespace: coalesce(item.Metadata.Namespace, namespace),
		Timezone:  item.Spec.Timezone,
		Suspended: item.Spec.Suspend,
		Schedules: make([]string, 0, len(item.Spec.Schedules)),
	}
	for _, schedule := range item.Spec.Schedules {
		if schedule != "" {
			summary.Schedules = append(summary.Schedules, schedule)
		}
	}
	if len(summary.Schedules) == 0 && item.Spec.Schedule != "" {
		summary.Schedules = []string{item.Spec.Schedule}
	}
	if len(summary.Schedules) != 0 {
		summary.Schedule = summary.Schedules[0]
	}
	return summary
}

func (c *Client) GetCronWorkflow(ctx context.Context, namespace, name string) (*CronWorkflowDetail, error) {
	endpoint := c.endpoint("cron-workflows", namespace, name)
	var resp models.CronWorkflow
	err := c.doJSON(ctx, http.MethodGet, endpoint, nil, nil, &resp)
	if err != nil {
		return nil, err
	}
	if resp.Metadata.Name != name || !inNamespace(resp.Metadata, namespace) {
		return nil, fmt.Errorf("cron workflow identity mismatch")
	}
	detail := &CronWorkflowDetail{CronWorkflowSummary: cronSummary(resp, namespace), LastScheduledTime: resp.Status.LastScheduledTime}
	if !detail.Suspended {
		detail.NextScheduledTime = resp.Status.NextScheduledTime
		if detail.NextScheduledTime == "" {
			detail.NextScheduledTime = nextCronRun(detail.Schedules, detail.Timezone, time.Now())
		}
	}
	return detail, nil
}

func (c *Client) ToggleCronSuspension(ctx context.Context, namespace, name string, suspend bool) error {
	if suspend {
		return c.doJSON(ctx, http.MethodPut, c.endpoint("cron-workflows", namespace, name, "suspend"), nil, models.CronWorkflowSuspendRequest{Name: name, Namespace: namespace}, nil)
	}
	return c.doJSON(ctx, http.MethodPut, c.endpoint("cron-workflows", namespace, name, "resume"), nil, models.CronWorkflowResumeRequest{Name: name, Namespace: namespace}, nil)
}

func (c *Client) GetCronHistory(ctx context.Context, namespace, name string, limit int, continueToken string) (Page[WorkflowSummary], error) {
	limit, err := boundedLimit(limit, defaultHistoryLimit)
	if err != nil {
		return Page[WorkflowSummary]{}, err
	}
	if _, err = c.GetCronWorkflow(ctx, namespace, name); err != nil {
		return Page[WorkflowSummary]{}, err
	}
	labelSelector := "workflows.argoproj.io/cron-workflow=" + name
	history, err := c.listWorkflows(ctx, namespace, WorkflowFilters{LabelSelector: labelSelector}, limit, continueToken)
	if err != nil {
		return Page[WorkflowSummary]{}, err
	}
	sort.SliceStable(history.Items, func(i, j int) bool {
		a, _ := time.Parse(time.RFC3339, history.Items[i].StartedAt)
		b, _ := time.Parse(time.RFC3339, history.Items[j].StartedAt)
		return a.After(b)
	})
	return history, nil
}

func (c *Client) ListWorkflowTemplates(ctx context.Context, namespace, labelSelector string, limit int, continueToken string) (Page[TemplateSummary], error) {
	limit, err := boundedLimit(limit, defaultCollectionLimit)
	if err != nil {
		return Page[TemplateSummary]{}, err
	}
	endpoint := c.endpoint("workflow-templates", namespace)
	query := map[string]string{"listOptions.labelSelector": labelSelector}
	return scanPages(ctx, c, endpoint, query, limit, continueToken, "WorkflowTemplate list",
		func(resp models.WorkflowTemplateList) ([]models.WorkflowTemplate, string) {
			return resp.Items, resp.Metadata.Continue
		},
		func(item models.WorkflowTemplate) (TemplateSummary, bool) {
			return templateSummaryFromModel(item.Metadata, item.Spec, namespace), inNamespace(item.Metadata, namespace)
		})
}

func (c *Client) GetWorkflowTemplate(ctx context.Context, namespace, name string) (*TemplateDetail, error) {
	endpoint := c.endpoint("workflow-templates", namespace, name)
	var resp models.WorkflowTemplate
	err := c.doJSON(ctx, http.MethodGet, endpoint, nil, nil, &resp)
	if err != nil {
		return nil, err
	}
	if resp.Metadata.Name != name || !inNamespace(resp.Metadata, namespace) {
		return nil, fmt.Errorf("workflow template identity mismatch")
	}
	summary := templateSummaryFromModel(resp.Metadata, resp.Spec, namespace)
	return &TemplateDetail{
		TemplateSummary: summary,
		TemplateNames:   templateNames(resp.Spec),
	}, nil
}

func (c *Client) ListClusterWorkflowTemplates(ctx context.Context, labelSelector string, limit int, continueToken string) (Page[ClusterTemplateSummary], error) {
	limit, err := boundedLimit(limit, defaultCollectionLimit)
	if err != nil {
		return Page[ClusterTemplateSummary]{}, err
	}
	endpoint := c.endpoint("cluster-workflow-templates")
	query := map[string]string{"listOptions.labelSelector": labelSelector}
	return scanPages(ctx, c, endpoint, query, limit, continueToken, "ClusterWorkflowTemplate list",
		func(resp models.ClusterWorkflowTemplateList) ([]models.ClusterWorkflowTemplate, string) {
			return resp.Items, resp.Metadata.Continue
		},
		func(item models.ClusterWorkflowTemplate) (ClusterTemplateSummary, bool) {
			name := item.Metadata.Name
			if name == "" {
				return ClusterTemplateSummary{}, false
			}
			return ClusterTemplateSummary{
				Name:       name,
				Entrypoint: item.Spec.Entrypoint,
			}, true
		})
}

func boundedLimit(limit, defaultLimit int) (int, error) {
	if limit == 0 {
		return defaultLimit, nil
	}
	if limit < 0 || limit > maximumCollectionLimit {
		return 0, fmt.Errorf("limit must be between 1 and %d", maximumCollectionLimit)
	}
	return limit, nil
}

func scanPages[Response, Raw, Item any](ctx context.Context, client *Client, endpoint string, query map[string]string, limit int, initialCursor, resource string,
	unpack func(Response) ([]Raw, string), project func(Raw) (Item, bool),
) (Page[Item], error) {
	result := Page[Item]{Items: make([]Item, 0, limit)}
	seen := map[string]struct{}{}
	if initialCursor != "" {
		seen[initialCursor] = struct{}{}
	}
	cursor := initialCursor
	for requestCount := 0; ; requestCount++ {
		if requestCount >= maximumBackendPages {
			return Page[Item]{}, fmt.Errorf("argo %s exceeded %d backend pages", resource, maximumBackendPages)
		}
		remaining := limit - len(result.Items)
		query["listOptions.limit"] = strconv.Itoa(remaining)
		query["listOptions.continue"] = cursor
		var resp Response
		if err := client.doJSON(ctx, http.MethodGet, endpoint, query, nil, &resp); err != nil {
			return Page[Item]{}, err
		}
		raw, next := unpack(resp)
		if len(raw) > remaining {
			return Page[Item]{}, fmt.Errorf("argo %s returned %d items after a limit of %d was requested; cannot continue without dropping items", resource, len(raw), remaining)
		}
		for _, value := range raw {
			if item, ok := project(value); ok {
				result.Items = append(result.Items, item)
			}
		}
		if next != "" {
			if _, exists := seen[next]; exists {
				return Page[Item]{}, fmt.Errorf("argo repeated %s continuation token", resource)
			}
			seen[next] = struct{}{}
		}
		if len(result.Items) == limit || next == "" {
			result.Continue = next
			return result, nil
		}
		cursor = next
	}
}

func (c *Client) GetClusterWorkflowTemplate(ctx context.Context, name string) (*ClusterTemplateDetail, error) {
	endpoint := c.endpoint("cluster-workflow-templates", name)
	var resp models.ClusterWorkflowTemplate
	err := c.doJSON(ctx, http.MethodGet, endpoint, nil, nil, &resp)
	if err != nil {
		return nil, err
	}
	if resp.Metadata.Name != name {
		return nil, fmt.Errorf("cluster workflow template identity mismatch")
	}
	return &ClusterTemplateDetail{
		ClusterTemplateSummary: ClusterTemplateSummary{
			Name:       resp.Metadata.Name,
			Entrypoint: resp.Spec.Entrypoint,
		},
		TemplateNames: templateNames(resp.Spec),
	}, nil
}

func (c *Client) doJSON(ctx context.Context, method, endpoint string, query map[string]string, body, destination any) error {
	req, err := c.newRequest(ctx, method, endpoint, query, body)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &HTTPError{StatusCode: resp.StatusCode, Endpoint: endpoint}
	}
	if destination == nil {
		if resp.StatusCode == http.StatusNoContent {
			return nil
		}
		destination = &struct{}{}
	}
	if err := json.NewDecoder(resp.Body).Decode(destination); err != nil {
		return &ResponseError{StatusCode: resp.StatusCode, Err: fmt.Errorf("decode json from %s: %w", endpoint, err)}
	}
	return nil
}

func (c *Client) newRequest(ctx context.Context, method, endpoint string, query map[string]string, body any) (*http.Request, error) {
	if !c.Enabled() {
		return nil, fmt.Errorf("argo client is not configured")
	}
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal request body: %w", err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	if len(query) > 0 {
		values := req.URL.Query()
		for key, value := range query {
			if value != "" {
				values.Set(key, value)
			}
		}
		req.URL.RawQuery = values.Encode()
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	} else if c.username != "" {
		req.SetBasicAuth(c.username, c.password)
	}
	return req, nil
}

func workflowSummaryFromModel(item models.Workflow) WorkflowSummary {
	return WorkflowSummary{
		Name:       item.Metadata.Name,
		Namespace:  item.Metadata.Namespace,
		Status:     coalesce(item.Status.Phase, "Unknown"),
		Progress:   item.Status.Progress,
		StartedAt:  item.Status.StartedAt,
		FinishedAt: item.Status.FinishedAt,
	}
}

func templateSummaryFromModel(metadata models.ObjectMeta, spec models.WorkflowSpec, namespace string) TemplateSummary {
	return TemplateSummary{
		Name:       metadata.Name,
		Namespace:  coalesce(metadata.Namespace, namespace),
		Entrypoint: spec.Entrypoint,
	}
}

func templateNames(spec models.WorkflowSpec) []string {
	names := make([]string, 0, len(spec.Templates))
	for _, template := range spec.Templates {
		if template.Name != "" {
			names = append(names, template.Name)
		}
	}
	return names
}

func nextCronRun(schedules []string, timezone string, now time.Time) string {
	var next time.Time
	for _, expression := range schedules {
		if timezone != "" {
			expression = "CRON_TZ=" + timezone + " " + expression
		}
		// robfig/cron slices up to the first space when parsing a zone prefix.
		if !strings.Contains(expression, " ") && (strings.HasPrefix(expression, "TZ=") || strings.HasPrefix(expression, "CRON_TZ=")) {
			continue
		}
		schedule, err := cron.ParseStandard(expression)
		if err != nil {
			continue
		}
		candidate := schedule.Next(now)
		if !candidate.IsZero() && (next.IsZero() || candidate.Before(next)) {
			next = candidate
		}
	}
	if next.IsZero() {
		return ""
	}
	return next.UTC().Format(time.RFC3339)
}

func renderParameters(parameters []models.Parameter) map[string]string {
	out := make(map[string]string, len(parameters))
	for _, parameter := range parameters {
		if parameter.Name == "" {
			continue
		}
		out[parameter.Name] = coalesce(
			renderParameterJSON(parameter.Value),
			renderParameterJSON(parameter.Default),
			renderParameterJSON(parameter.ValueFrom),
		)
	}
	return out
}

func renderParameterJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil || value == nil {
		return ""
	}
	if str, ok := value.(string); ok {
		return str
	}
	// Re-encode objects with stable key order while retaining exact JSON numbers.
	data, _ := json.Marshal(value)
	return string(data)
}

func nonnilStringMap(input map[string]string) map[string]string {
	if input == nil {
		return map[string]string{}
	}
	return input
}

func coalesce(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
