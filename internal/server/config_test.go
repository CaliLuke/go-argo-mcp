package server

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

func TestConfigTransportDefaultsAndValidation(t *testing.T) {
	tests := []struct {
		name      string
		value     string
		want      Transport
		wantError bool
	}{
		{name: "unset", want: TransportHTTP},
		{name: "empty", value: "", want: TransportHTTP},
		{name: "http", value: "http", want: TransportHTTP},
		{name: "stateless", value: "http-stateless", want: TransportHTTPStateless},
		{name: "stdio", value: "stdio", want: TransportStdio},
		{name: "invalid", value: "sse", wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := ConfigFromLookup(func(key string) (string, bool) {
				if key == "ARGO_MCP_TRANSPORT" {
					return tt.value, tt.name != "unset"
				}
				return "", false
			})
			if (err != nil) != tt.wantError {
				t.Fatalf("ConfigFromLookup error = %v, wantError %t", err, tt.wantError)
			}
			if cfg.Transport != tt.want {
				t.Fatalf("transport = %q, want %q", cfg.Transport, tt.want)
			}
		})
	}
}

func TestConfigDefaults(t *testing.T) {
	cfg, err := ConfigFromLookup(func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Addr != "127.0.0.1:8080" || cfg.DefaultNamespace != "default" {
		t.Fatalf("unexpected defaults: %#v", cfg)
	}
	if !cfg.AuditEnabled || cfg.AuditFile != "./mcp-audit.log" {
		t.Fatalf("unexpected audit defaults: %#v", cfg)
	}
}

func TestKubernetesConfigurationIsExplicitAndComplete(t *testing.T) {
	for _, values := range []map[string]string{{"KUBERNETES_TOKEN": "token"}, {"KUBERNETES_CA_PEM": "pem"}} {
		if _, err := ConfigFromLookup(lookup(values)); err == nil {
			t.Fatalf("accepted partial config: %#v", values)
		}
	}
	cfg, err := ConfigFromLookup(lookup(map[string]string{"KUBERNETES_API_URL": "https://kube.test", "KUBERNETES_TOKEN": "token", "KUBERNETES_CA_PEM": "ca"}))
	if err != nil || cfg.KubernetesAPIURL != "https://kube.test" || cfg.KubernetesToken != "token" || cfg.KubernetesCAPEM != "ca" {
		t.Fatalf("cfg=%#v err=%v", cfg, err)
	}
}

func TestStdioRejectsStdoutAudit(t *testing.T) {
	procPath := filepath.Join("/proc", strconv.Itoa(os.Getpid()), "fd", "1")
	paths := []string{"/dev/stdout", "/dev/fd/1", "/proc/self/fd/1", procPath}
	dir := t.TempDir()
	symlink := filepath.Join(dir, "audit.log")
	if err := os.Symlink("/dev/stdout", symlink); err == nil {
		paths = append(paths, symlink)
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			if _, err := ConfigFromLookup(func(key string) (string, bool) {
				switch key {
				case "ARGO_MCP_TRANSPORT":
					return "stdio", true
				case "MCP_AUDIT_FILE":
					return path, true
				default:
					return "", false
				}
			}); err == nil {
				t.Fatalf("expected stdout audit rejection for %q", path)
			}
		})
	}
}

func TestPolicyAndTimeoutConfiguration(t *testing.T) {
	for _, value := range []string{"", "invalid"} {
		cfg, err := ConfigFromLookup(lookup(map[string]string{
			"MCP_ALLOW_MUTATIONS":          value,
			"MCP_ALLOW_RETRY":              value,
			"MCP_ALLOW_RESTART_SUCCESSFUL": value,
			"MCP_ALLOW_DESTRUCTIVE":        value,
			"MCP_REQUIRE_CONFIRMATION":     value,
		}))
		if err != nil || cfg.AllowMutations || cfg.AllowRetry || cfg.AllowRestartSuccessful || cfg.AllowDestructive || !cfg.RequireConfirmation {
			t.Fatalf("unsafe policy for %q: %+v, %v", value, cfg, err)
		}
	}
	cfg, err := ConfigFromLookup(lookup(map[string]string{
		"MCP_ALLOW_MUTATIONS":      "true",
		"MCP_ALLOW_RETRY":          "true",
		"MCP_REQUIRE_CONFIRMATION": "false",
		"MCP_NAMESPACES_ALLOW":     " default, ci , ,", "MCP_NAMESPACES_DENY": " prod ",
		"ARGO_REQUEST_TIMEOUT_SECONDS": "9223372036854775807",
	}))
	if err != nil || !cfg.AllowMutations || !cfg.AllowRetry || cfg.AllowRestartSuccessful || cfg.AllowDestructive || cfg.RequireConfirmation || !slices.Equal(cfg.AllowedNamespaces, []string{"default", "ci"}) || !slices.Equal(cfg.DeniedNamespaces, []string{"prod"}) || cfg.ArgoRequestTimeout != 30*time.Second {
		t.Fatalf("incorrect policy or timeout: %+v, %v", cfg, err)
	}
}
