package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/CaliLuke/loom-mcp/v2/runtime/mcp/sdkbridge"
	loom "github.com/CaliLuke/loom/pkg"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel/attribute"

	genargo "github.com/CaliLuke/go-argo-mcp/gen/argo"
	mcpargo "github.com/CaliLuke/go-argo-mcp/gen/mcp_argo"
	"github.com/CaliLuke/go-argo-mcp/internal/argoapi"
	"github.com/CaliLuke/go-argo-mcp/internal/kubeapi"
	"github.com/CaliLuke/go-argo-mcp/internal/mcpaudit"
	"github.com/CaliLuke/go-argo-mcp/internal/observability"
	"github.com/CaliLuke/go-argo-mcp/internal/service"
)

type telemetryRuntime interface {
	IsEnabled() bool
	HTTPMiddleware() func(http.Handler) http.Handler
	WrapArgoClient(*http.Client) *http.Client
	Emit(context.Context, string, string, ...attribute.KeyValue)
	Shutdown(context.Context) error
}

type auditLogger interface {
	Interceptor() mcpargo.ToolCallInterceptor
	Close() error
}

type dependencies struct {
	startTelemetry func(context.Context, Config) (telemetryRuntime, error)
	openAudit      func(string) (auditLogger, error)
	newSDKServer   func(genargo.Service, *mcpargo.SDKServerOptions) (*mcpargo.SDKServer, error)
	listen         func(string, string) (net.Listener, error)
	runStdio       func(context.Context, *mcp.Server) error
}

func defaultDependencies() dependencies {
	return dependencies{
		startTelemetry: func(ctx context.Context, cfg Config) (telemetryRuntime, error) {
			return observability.Start(ctx, genargo.ServiceName, cfg.Version)
		},
		openAudit:    func(path string) (auditLogger, error) { return mcpaudit.Open(path) },
		newSDKServer: mcpargo.NewSDKServer,
		listen:       net.Listen,
		runStdio: func(ctx context.Context, server *mcp.Server) error {
			return server.Run(ctx, &mcp.StdioTransport{})
		},
	}
}

type Application struct {
	telemetry telemetryRuntime
	audit     auditLogger
	sdk       *mcpargo.SDKServer
	handler   http.Handler
	closeOnce sync.Once
	closeErr  error
}

func New(ctx context.Context, cfg Config) (*Application, error) {
	return newApplication(ctx, cfg, defaultDependencies())
}

func newApplication(ctx context.Context, cfg Config, deps dependencies) (*Application, error) {
	if cfg.Transport != TransportHTTP && cfg.Transport != TransportHTTPStateless && cfg.Transport != TransportStdio {
		return nil, fmt.Errorf("invalid transport %q", cfg.Transport)
	}
	if cfg.Transport == TransportStdio && cfg.AuditEnabled && isStdoutPath(cfg.AuditFile) {
		return nil, fmt.Errorf("MCP audit destination %q resolves to stdout", cfg.AuditFile)
	}
	var security *httpSecurityPolicy
	if cfg.Transport != TransportStdio {
		var err error
		security, err = buildHTTPSecurityPolicy(cfg)
		if err != nil {
			return nil, err
		}
	}
	if cfg.ArgoBaseURL != "" {
		parsed, err := url.Parse(cfg.ArgoBaseURL)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" || parsed.User != nil || strings.ContainsAny(cfg.ArgoBaseURL, "?#") {
			return nil, fmt.Errorf("invalid ARGO_BASE_URL")
		}
	}
	runtime, err := deps.startTelemetry(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("start otel runtime: %w", err)
	}
	app := &Application{telemetry: runtime}
	cleanupOnError := func(cause error) (*Application, error) {
		return nil, errors.Join(cause, app.shutdown(cfg))
	}

	var kubernetes service.KubernetesDiagnostics
	if cfg.KubernetesAPIURL != "" {
		kubernetes, err = kubeapi.New(kubeapi.Config{BaseURL: cfg.KubernetesAPIURL, Token: cfg.KubernetesToken, CAPEM: cfg.KubernetesCAPEM, Timeout: 10 * time.Second})
		if err != nil {
			return cleanupOnError(fmt.Errorf("configure Kubernetes diagnostics: %w", err))
		}
	}
	svc := service.NewArgoService(service.ArgoServiceConfig{
		Client: argoapi.New(argoapi.Config{
			BaseURL:            cfg.ArgoBaseURL,
			Token:              cfg.ArgoToken,
			Username:           cfg.ArgoUsername,
			Password:           cfg.ArgoPassword,
			InsecureSkipVerify: cfg.ArgoInsecureSkipVerify,
			TLSServerName:      cfg.ArgoTLSServerName,
			RequestTimeout:     cfg.ArgoRequestTimeout,
			WrapHTTPClient:     runtime.WrapArgoClient,
		}),
		DefaultNamespace: cfg.DefaultNamespace,
		BuildVersion:     cfg.Version,
		Transport:        string(cfg.Transport),
		Kubernetes:       kubernetes,
		Policy: service.Policy{
			AllowMutations:         cfg.AllowMutations,
			AllowRetry:             cfg.AllowRetry,
			AllowRestartSuccessful: cfg.AllowRestartSuccessful,
			AllowDestructive:       cfg.AllowDestructive,
			RequireConfirmation:    cfg.RequireConfirmation,
			AllowedNamespaces:      cfg.AllowedNamespaces,
			DeniedNamespaces:       cfg.DeniedNamespaces,
		},
	})
	adapterOptions := &mcpargo.MCPAdapterOptions{
		StructuredStreamJSON: true,
		ErrorMapper: func(err error) error {
			var named loom.LoomErrorNamer
			if errors.As(err, &named) {
				return err
			}
			return genargo.MakeArgoAPIError(err)
		},
	}
	if cfg.AuditEnabled {
		audit, auditErr := deps.openAudit(cfg.AuditFile)
		if auditErr != nil {
			return cleanupOnError(fmt.Errorf("open MCP audit log: %w", auditErr))
		}
		app.audit = audit
		adapterOptions.ToolCallInterceptors = append(adapterOptions.ToolCallInterceptors, audit.Interceptor())
	}
	serverOptions := &mcpargo.SDKServerOptions{Adapter: adapterOptions}
	if security != nil {
		serverOptions.StreamableHTTP = &sdkbridge.StreamableHTTPOptions{
			Stateless:                    cfg.Transport == TransportHTTPStateless,
			DisableLocalhostProtection:   true,
			PropagateRequestCancellation: true,
		}
		serverOptions.OriginProtection = &sdkbridge.OriginProtection{TrustedOrigins: security.origins}
	}
	sdk, err := deps.newSDKServer(svc, serverOptions)
	if err != nil {
		return cleanupOnError(fmt.Errorf("build MCP server: %w", err))
	}
	app.sdk = sdk
	if security != nil {
		mux := http.NewServeMux()
		mux.Handle("/rpc", security.middleware(sdk.Handler))
		mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("ok"))
		})
		app.handler = instrumentedHTTPHandler(runtime, mux)
	}
	return app, nil
}

func (a *Application) shutdown(cfg Config) error {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout(cfg))
	defer cancel()
	return a.Close(ctx)
}

func (a *Application) Handler() http.Handler { return a.handler }

func (a *Application) Close(ctx context.Context) error {
	if a == nil {
		return nil
	}
	a.closeOnce.Do(func() {
		if a.audit != nil {
			a.closeErr = errors.Join(a.closeErr, a.audit.Close())
		}
		if a.telemetry != nil {
			a.closeErr = errors.Join(a.closeErr, a.telemetry.Shutdown(ctx))
		}
	})
	return a.closeErr
}

func Run(ctx context.Context, cfg Config) error {
	return runWithDependencies(ctx, cfg, defaultDependencies())
}

func runWithDependencies(ctx context.Context, cfg Config, deps dependencies) (runErr error) {
	app, err := newApplication(ctx, cfg, deps)
	if err != nil {
		return err
	}
	defer func() {
		runErr = errors.Join(runErr, app.shutdown(cfg))
	}()
	if cfg.Transport == TransportStdio {
		log.Printf("starting Argo Workflows MCP stdio server")
		err = deps.runStdio(ctx, app.sdk.Server)
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
	return runHTTP(ctx, cfg, app, deps)
}

func runHTTP(ctx context.Context, cfg Config, app *Application, deps dependencies) error {
	listener, err := deps.listen("tcp", cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.Addr, err)
	}
	defer func() { _ = listener.Close() }()
	httpServer := &http.Server{Handler: app.handler, ReadHeaderTimeout: 10 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- httpServer.Serve(listener) }()

	log.Printf("starting %s %s at http://%s/rpc (namespace=%s, otel=%t)", genargo.ServiceName, cfg.Transport, listener.Addr(), cfg.DefaultNamespace, app.telemetry.IsEnabled())
	app.telemetry.Emit(ctx, "go-argo-mcp.startup", "server starting",
		attribute.String("server.addr", listener.Addr().String()),
		attribute.String("service.name", genargo.ServiceName),
		attribute.String("default.namespace", cfg.DefaultNamespace),
		attribute.Bool("otel.enabled", app.telemetry.IsEnabled()),
	)

	var serveResult error
	select {
	case serveResult = <-serveErr:
	case <-ctx.Done():
		app.telemetry.Emit(context.Background(), "go-argo-mcp.lifecycle", "server stopping")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout(cfg))
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			_ = httpServer.Close()
		}
		serveResult = <-serveErr
	}
	if errors.Is(serveResult, http.ErrServerClosed) {
		return nil
	}
	return fmt.Errorf("serve: %w", serveResult)
}

func shutdownTimeout(cfg Config) time.Duration {
	if cfg.ShutdownTimeout > 0 {
		return cfg.ShutdownTimeout
	}
	return 5 * time.Second
}

func instrumentedHTTPHandler(runtime telemetryRuntime, next http.Handler) http.Handler {
	if !runtime.IsEnabled() {
		return next
	}
	// Instrument only an allow-listed view. The SDK gets the original request
	// with the span context, including its real routing and authorization data.
	type originalRequest struct{}
	observed := runtime.HTTPMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		runtime.Emit(r.Context(), "go-argo-mcp.http", "http request received",
			attribute.String("http.method", r.Method),
			attribute.String("http.route", r.URL.Path),
		)
		original, _ := r.Context().Value(originalRequest{}).(*http.Request)
		next.ServeHTTP(w, original.WithContext(r.Context()))
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if path != "/rpc" && path != "/healthz" {
			path = "/unmatched"
		}
		view := &http.Request{
			Method: safeHTTPMethod(r.Method), RequestURI: path, RemoteAddr: "0.0.0.0:0",
			Host: "mcp.invalid", Header: make(http.Header),
			URL:   &url.URL{Scheme: "http", Host: "mcp.invalid", Path: path},
			Proto: r.Proto, ProtoMajor: r.ProtoMajor, ProtoMinor: r.ProtoMinor,
		}
		if r.TLS != nil {
			view.URL.Scheme = "https"
			view.TLS = &tls.ConnectionState{Version: r.TLS.Version}
		}
		observed.ServeHTTP(w, view.WithContext(context.WithValue(r.Context(), originalRequest{}, r)))
	})
}

func safeHTTPMethod(method string) string {
	switch method {
	case http.MethodConnect, http.MethodDelete, http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPatch, http.MethodPost, http.MethodPut, http.MethodTrace:
		return method
	default:
		return "OTHER"
	}
}
