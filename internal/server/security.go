package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var bearerTokenPattern = regexp.MustCompile(`^[A-Za-z0-9\-._~+/]+=*$`)

type httpSecurityPolicy struct {
	token        [32]byte
	auth         bool
	allowedHosts map[string]struct{}
	origins      []string
}

func validateBearerToken(value string) error {
	if !bearerTokenPattern.MatchString(value) {
		return fmt.Errorf("invalid bearer token")
	}
	return nil
}

func buildHTTPSecurityPolicy(cfg Config) (*httpSecurityPolicy, error) {
	host, port, err := splitAuthority(cfg.Addr, "")
	if err != nil {
		return nil, fmt.Errorf("invalid ARGO_MCP_ADDR")
	}
	loopback := host == "localhost"
	if ip, err := netip.ParseAddr(host); err == nil {
		loopback = ip.Unmap().IsLoopback()
	}
	if !loopback && cfg.AuthToken == "" && !cfg.AllowUnauthenticated {
		return nil, fmt.Errorf("non-loopback HTTP requires ARGO_MCP_AUTH_TOKEN or ARGO_MCP_ALLOW_UNAUTHENTICATED=true")
	}
	p := &httpSecurityPolicy{allowedHosts: map[string]struct{}{}}
	if cfg.AuthToken != "" {
		if err := validateBearerToken(cfg.AuthToken); err != nil {
			return nil, fmt.Errorf("invalid ARGO_MCP_AUTH_TOKEN")
		}
		p.auth = true
		p.token = sha256.Sum256([]byte(cfg.AuthToken))
	}
	if len(cfg.AllowedHosts) == 0 {
		if host == "" || host == "0.0.0.0" || host == "::" {
			return nil, fmt.Errorf("wildcard bind requires ARGO_MCP_ALLOWED_HOSTS")
		}
		if loopback {
			for _, h := range []string{"localhost", "127.0.0.1", "::1"} {
				p.allowedHosts[net.JoinHostPort(h, port)] = struct{}{}
			}
		} else {
			p.allowedHosts[net.JoinHostPort(host, port)] = struct{}{}
		}
	} else {
		for _, raw := range cfg.AllowedHosts {
			h, po, parseErr := splitAuthority(raw, "")
			if parseErr != nil || h == "" {
				return nil, fmt.Errorf("invalid ARGO_MCP_ALLOWED_HOSTS")
			}
			key := net.JoinHostPort(h, po)
			if _, duplicate := p.allowedHosts[key]; duplicate {
				return nil, fmt.Errorf("duplicate ARGO_MCP_ALLOWED_HOSTS entry")
			}
			p.allowedHosts[key] = struct{}{}
		}
	}
	for _, raw := range cfg.AllowedOrigins {
		origin, parseErr := canonicalOrigin(raw)
		if parseErr != nil {
			return nil, fmt.Errorf("invalid ARGO_MCP_ALLOWED_ORIGINS")
		}
		if slices.Contains(p.origins, origin) {
			return nil, fmt.Errorf("duplicate ARGO_MCP_ALLOWED_ORIGINS entry")
		}
		p.origins = append(p.origins, origin)
	}
	return p, nil
}

// A bind or allow-list entry requires an explicit port. Direct requests and
// origins can omit it and use their scheme's default.
func splitAuthority(raw, defaultPort string) (string, string, error) {
	if raw == "" || strings.ContainsAny(raw, "@/%?#\\") {
		return "", "", fmt.Errorf("invalid authority")
	}
	if defaultPort != "" && (!strings.Contains(raw, ":") || strings.HasSuffix(raw, "]")) {
		raw += ":" + defaultPort
	}
	host, port, err := net.SplitHostPort(raw)
	if err != nil || strings.HasPrefix(raw, "[") && !strings.Contains(host, ":") {
		return "", "", fmt.Errorf("invalid authority")
	}
	if host != "" {
		host, err = canonicalHost(host)
		if err != nil {
			return "", "", err
		}
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return "", "", fmt.Errorf("invalid port")
	}
	return host, strconv.FormatUint(n, 10), nil
}

func canonicalHost(host string) (string, error) {
	if strings.HasSuffix(host, ".") || strings.Contains(host, "%") {
		return "", fmt.Errorf("invalid host")
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Unmap().String(), nil
	}
	host = strings.ToLower(host)
	if host == "" || strings.ContainsAny(host, "[]: ") {
		return "", fmt.Errorf("invalid host")
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return "", fmt.Errorf("invalid host")
		}
		for _, r := range label {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
				return "", fmt.Errorf("invalid host")
			}
		}
	}
	return host, nil
}

func canonicalOrigin(raw string) (string, error) {
	scheme, authority, ok := strings.Cut(raw, "://")
	scheme = strings.ToLower(scheme)
	if !ok || (scheme != "http" && scheme != "https") {
		return "", fmt.Errorf("invalid origin")
	}
	defaultPort := "80"
	if scheme == "https" {
		defaultPort = "443"
	}
	host, port, err := splitAuthority(authority, defaultPort)
	if err != nil || host == "" {
		return "", fmt.Errorf("invalid origin")
	}
	return formatOrigin(scheme, host, port), nil
}

func formatOrigin(scheme, host, port string) string {
	authority := net.JoinHostPort(host, port)
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		authority = strings.TrimSuffix(authority, ":"+port)
	}
	return scheme + "://" + authority
}

func (p *httpSecurityPolicy) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, defaultPort := "http", "80"
		if r.TLS != nil {
			scheme, defaultPort = "https", "443"
		}
		host, port, err := splitAuthority(r.Host, defaultPort)
		if err != nil {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if _, ok := p.allowedHosts[net.JoinHostPort(host, port)]; !ok {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		origins := r.Header.Values("Origin")
		if len(origins) > 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if len(origins) == 1 {
			origin, originErr := canonicalOrigin(origins[0])
			if originErr != nil || (origin != formatOrigin(scheme, host, port) && !slices.Contains(p.origins, origin)) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			r = r.Clone(r.Context())
			r.Header.Set("Origin", origin)
		}
		if p.auth && !p.authorized(r.Header.Values("Authorization")) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="argo-mcp"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (p *httpSecurityPolicy) authorized(values []string) bool {
	if len(values) != 1 {
		return false
	}
	scheme, token, ok := strings.Cut(strings.Trim(values[0], " \t"), " ")
	token = strings.TrimLeft(token, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || !bearerTokenPattern.MatchString(token) {
		return false
	}
	digest := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(digest[:], p.token[:]) == 1
}
