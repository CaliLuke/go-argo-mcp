package observability

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	loomotel "github.com/CaliLuke/loom/observability/otel"
	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
)

type Runtime struct {
	providers  *loomotel.Runtime
	httpConfig loomotel.HTTPConfig
}

func Start(ctx context.Context, serviceName, serviceVersion string) (*Runtime, error) {
	if !enabled("OTEL_ENABLED") {
		return &Runtime{}, nil
	}
	environment := cmp.Or(os.Getenv("OTEL_ENVIRONMENT"), os.Getenv("ENVIRONMENT"))
	endpoint := cmp.Or(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"), os.Getenv("OTEL_EXPORTER_OTLP_HTTP_ENDPOINT"))
	headers := headersFromEnv()
	insecure := enabled("OTEL_EXPORTER_OTLP_INSECURE")

	protocol := loomotel.OTLPProtocol(strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL")))
	traceCfg := loomotel.TraceConfig{Enabled: true, Protocol: protocol, Headers: headers, SampleRatio: 1}
	logCfg := loomotel.LogConfig{Enabled: true, Protocol: protocol, Headers: headers}
	if strings.Contains(endpoint, "://") {
		base, err := url.Parse(endpoint)
		if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Hostname() == "" || base.User != nil || strings.ContainsAny(endpoint, "?#") {
			return nil, fmt.Errorf("invalid OTEL_EXPORTER_OTLP_ENDPOINT")
		}

		if protocol == loomotel.OTLPProtocolGRPC {
			traceCfg.EndpointURL, logCfg.EndpointURL = base.String(), base.String()
		} else {
			traceCfg.EndpointURL = base.JoinPath("v1", "traces").String()
			logCfg.EndpointURL = base.JoinPath("v1", "logs").String()
		}
	} else {
		traceCfg.Endpoint, logCfg.Endpoint = endpoint, endpoint
		traceCfg.Insecure, logCfg.Insecure = insecure, insecure
	}
	providers, err := loomotel.New(ctx, loomotel.Config{
		ServiceName:    serviceName,
		ServiceVersion: serviceVersion,
		Environment:    environment,
		Traces:         traceCfg,
		Logs:           logCfg,
	})
	if err != nil {
		return nil, err
	}
	return &Runtime{
		providers:  providers,
		httpConfig: loomotel.HTTPConfig{ServiceName: serviceName, MetricMode: httpMetricMode()},
	}, nil
}

func (r *Runtime) IsEnabled() bool { return r.providers != nil }

func (r *Runtime) HTTPMiddleware() func(http.Handler) http.Handler {
	return loomotel.HTTPMiddleware(r.httpConfig)
}

func (r *Runtime) WrapArgoClient(client *http.Client) *http.Client {
	if !r.IsEnabled() {
		return client
	}
	// otelhttp records url.full. Let it see only the query-free URL, then
	// restore the original URL for the wire request with its injected headers.
	type originalURL struct{}
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	wrapped := *client
	wrapped.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		original, ok := req.Context().Value(originalURL{}).(*url.URL)
		if !ok {
			return nil, fmt.Errorf("missing Argo request URL")
		}
		wire := req.WithContext(req.Context())
		wire.URL = original
		return base.RoundTrip(wire)
	})
	traced := loomotel.WrapHTTPClient(&wrapped, loomotel.HTTPClientConfig{
		ServiceName: "argo-api",
		MetricMode:  loomotel.HTTPMetricModeNone,
	})
	wrapped.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		observed := req.WithContext(context.WithValue(req.Context(), originalURL{}, req.URL))
		u := *req.URL
		u.RawQuery, u.ForceQuery = "", false
		observed.URL = &u
		return traced.Transport.RoundTrip(observed)
	})
	return &wrapped
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func (r *Runtime) Emit(ctx context.Context, loggerName, body string, attrs ...attribute.KeyValue) {
	if !r.IsEnabled() {
		return
	}
	var record otellog.Record
	record.SetTimestamp(time.Now())
	record.SetSeverity(otellog.SeverityInfo)
	record.SetBody(attribute.StringValue(body))
	record.AddAttributes(attrs...)
	r.providers.LoggerProvider.Logger(loggerName).Emit(ctx, record)
}

func (r *Runtime) Shutdown(ctx context.Context) error {
	if !r.IsEnabled() {
		return nil
	}
	return r.providers.Shutdown(ctx)
}

func headersFromEnv() map[string]string {
	headers := map[string]string{}
	for part := range strings.SplitSeq(os.Getenv("OTEL_EXPORTER_OTLP_HEADERS"), ",") {
		key, value, ok := strings.Cut(part, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if ok && key != "" && value != "" {
			headers[key] = value
		}
	}
	return headers
}

func enabled(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "t", "true", "yes", "y", "on":
		return true
	default:
		return false
	}
}

func httpMetricMode() loomotel.HTTPMetricMode {
	mode := loomotel.HTTPMetricMode(strings.ToLower(strings.TrimSpace(os.Getenv("OTEL_HTTP_METRIC_MODE"))))
	switch mode {
	case loomotel.HTTPMetricModeOTelOnly, loomotel.HTTPMetricModeCustomOnly, loomotel.HTTPMetricModeBoth:
		return mode
	default:
		return loomotel.HTTPMetricModeNone
	}
}
