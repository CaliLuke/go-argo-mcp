package confirmation

import (
	"crypto/rand"
	"encoding/base64"
	"maps"
	"sync"
	"time"
)

const defaultTTL = 5 * time.Minute

type Config struct {
	TTL time.Duration
	Now func() time.Time
}

type grant struct {
	action    string
	namespace string
	name      string
	expiresAt time.Time
}

type Manager struct {
	mu        sync.Mutex
	nextSweep time.Time
	grants    map[string]grant
	ttl       time.Duration
	now       func() time.Time
}

func New(config Config) *Manager {
	ttl := config.TTL
	if ttl <= 0 {
		ttl = defaultTTL
	}
	now := config.Now
	if now == nil {
		now = time.Now
	}
	return &Manager{grants: make(map[string]grant), ttl: ttl, now: now}
}

func (m *Manager) Issue(action, namespace, name string) string {
	var random [32]byte
	_, _ = rand.Read(random[:]) // crypto/rand.Read always fills the buffer.
	token := base64.RawURLEncoding.EncodeToString(random[:])

	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	// Consumption checks expiry directly. Sweep abandoned previews at most once per TTL.
	if !now.Before(m.nextSweep) {
		maps.DeleteFunc(m.grants, func(_ string, g grant) bool { return !now.Before(g.expiresAt) })
		m.nextSweep = now.Add(m.ttl)
	}
	m.grants[token] = grant{action: action, namespace: namespace, name: name, expiresAt: now.Add(m.ttl)}
	return token
}

func (m *Manager) Consume(token, action, namespace, name string) bool {
	if m == nil || token == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	got, ok := m.grants[token]
	if !ok || got.action != action || got.namespace != namespace || got.name != name {
		return false
	}
	delete(m.grants, token)
	return m.now().Before(got.expiresAt)
}
