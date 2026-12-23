package discovery

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/galq/blackflame/internal/config"
	"github.com/galq/blackflame/internal/metrics"
)

// PartialError marks a non-fatal discovery problem, such as a missing RBAC
// rule for the optional HTTPRoute API. Items collected before the problem are
// still usable and should be persisted, while the error remains visible.
type PartialError struct {
	Err error
	// KeepPrefixes lists external ID prefixes that could not be read. Known
	// items below them must survive, because their absence proves nothing.
	KeepPrefixes []string
}

func (e *PartialError) Error() string { return e.Err.Error() }
func (e *PartialError) Unwrap() error { return e.Err }

type Sink interface {
	// UpsertDiscovered persists discovered items and reports whether any rows
	// were inserted, actually updated, or deleted. Items whose external ID
	// starts with one of keepPrefixes are not removed when they are missing.
	UpsertDiscovered(ctx context.Context, source string, items []config.DiscoveredItem, keepPrefixes ...string) (bool, error)
}

type SourceStatus struct {
	LastSync time.Time `json:"lastSync,omitempty"`
	Error    string    `json:"error,omitempty"`
	Count    int       `json:"count"`
}

type Status struct {
	Docker     SourceStatus `json:"docker"`
	Kubernetes SourceStatus `json:"kubernetes"`
}

type Manager struct {
	sink     Sink
	logger   *slog.Logger
	metrics  *metrics.Registry
	provider func() *config.Config
	onChange func(context.Context)

	mu      sync.RWMutex
	status  Status
	lastRun map[string]time.Time

	disabledCleaned map[string]bool
	runMu           sync.Mutex
}

func New(sink Sink, logger *slog.Logger, registry *metrics.Registry, provider func() *config.Config, onChange func(context.Context)) *Manager {
	return &Manager{
		sink:            sink,
		logger:          logger,
		metrics:         registry,
		provider:        provider,
		onChange:        onChange,
		lastRun:         map[string]time.Time{},
		disabledCleaned: map[string]bool{},
	}
}

func (m *Manager) Start(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.runDue(ctx)
		}
	}
}

func (m *Manager) Refresh(ctx context.Context) {
	m.runMu.Lock()
	defer m.runMu.Unlock()
	// A manual refresh counts as a run: without marking lastRun the next
	// tick would immediately re-run both sources regardless of the
	// configured interval.
	m.markRun("docker")
	m.markRun("kubernetes")
	if cfg := m.provider(); cfg != nil {
		m.syncSourceState(ctx, config.SourceDocker, cfg.Discovery.Docker.Enabled)
		m.syncSourceState(ctx, config.SourceKubernetes, cfg.Discovery.Kubernetes.Enabled)
	}
	m.runDocker(ctx)
	m.runKubernetes(ctx)
}

func (m *Manager) markRun(source string) {
	m.mu.Lock()
	m.lastRun[source] = time.Now()
	m.mu.Unlock()
}

func (m *Manager) Status() Status {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.status
}

func (m *Manager) runDue(ctx context.Context) {
	m.runMu.Lock()
	defer m.runMu.Unlock()
	cfg := m.provider()
	if cfg == nil || m.sink == nil {
		return
	}
	m.syncSourceState(ctx, config.SourceDocker, cfg.Discovery.Docker.Enabled)
	m.syncSourceState(ctx, config.SourceKubernetes, cfg.Discovery.Kubernetes.Enabled)
	now := time.Now()
	if cfg.Discovery.Docker.Enabled && m.due("docker", now, cfg.Discovery.Docker.IntervalSeconds) {
		m.runDocker(ctx)
	}
	if cfg.Discovery.Kubernetes.Enabled && m.due("kubernetes", now, cfg.Discovery.Kubernetes.IntervalSeconds) {
		m.runKubernetes(ctx)
	}
}

// syncSourceState removes non-overridden discovered items once when a source
// is disabled, so turning discovery off does not leave stale services on the
// dashboard forever.
func (m *Manager) syncSourceState(ctx context.Context, source string, enabled bool) {
	m.mu.Lock()
	if enabled {
		m.disabledCleaned[source] = false
		m.mu.Unlock()
		return
	}
	if m.disabledCleaned[source] {
		m.mu.Unlock()
		return
	}
	m.disabledCleaned[source] = true
	m.mu.Unlock()

	if m.sink == nil {
		return
	}
	changed, err := m.sink.UpsertDiscovered(ctx, source, nil)
	if err != nil {
		m.mu.Lock()
		m.disabledCleaned[source] = false
		m.mu.Unlock()
		m.metrics.IncDiscoveryError()
		m.logger.Warn("discovery cleanup failed", "source", source, "error", err)
		return
	}
	m.mu.Lock()
	switch source {
	case config.SourceDocker:
		m.status.Docker.Count = 0
		m.status.Docker.Error = ""
	case config.SourceKubernetes:
		m.status.Kubernetes.Count = 0
		m.status.Kubernetes.Error = ""
	}
	m.mu.Unlock()
	if changed {
		m.notifyChange()
	}
	m.logger.Info("discovery disabled; removed non-overridden items", "source", source)
}

func (m *Manager) notifyChange() {
	if m.onChange == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m.onChange(ctx)
}

func (m *Manager) due(source string, now time.Time, intervalSeconds int) bool {
	if intervalSeconds < 5 {
		intervalSeconds = 30
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	last, ok := m.lastRun[source]
	if ok && now.Sub(last) < time.Duration(intervalSeconds)*time.Second {
		return false
	}
	m.lastRun[source] = now
	return true
}

func (m *Manager) runDocker(ctx context.Context) {
	cfg := m.provider()
	if cfg == nil || !cfg.Discovery.Docker.Enabled || m.sink == nil {
		return
	}
	items, err := discoverDocker(ctx, cfg.Discovery.Docker.Socket)
	m.finish(ctx, "docker", items, err)
}

func (m *Manager) runKubernetes(ctx context.Context) {
	cfg := m.provider()
	if cfg == nil || !cfg.Discovery.Kubernetes.Enabled || m.sink == nil {
		return
	}
	items, err := discoverKubernetes(ctx, cfg.Discovery.Kubernetes)
	m.finish(ctx, "kubernetes", items, err)
}

func (m *Manager) finish(ctx context.Context, source string, items []config.DiscoveredItem, runErr error) {
	status := SourceStatus{Count: len(items)}
	hardErr := runErr
	var partial *PartialError
	var keepPrefixes []string
	if hardErr != nil && errors.As(hardErr, &partial) {
		hardErr = nil
		keepPrefixes = partial.KeepPrefixes
	}
	if hardErr != nil {
		status.Error = hardErr.Error()
		m.metrics.IncDiscoveryError()
		m.logger.Warn("discovery failed", "source", source, "error", hardErr)
	} else if changed, upsertErr := m.sink.UpsertDiscovered(ctx, source, items, keepPrefixes...); upsertErr != nil {
		status.Error = upsertErr.Error()
		hardErr = upsertErr
		m.metrics.IncDiscoveryError()
		m.logger.Warn("discovery upsert failed", "source", source, "error", upsertErr)
	} else {
		status.LastSync = time.Now().UTC()
		if partial != nil {
			status.Error = partial.Error()
			m.metrics.IncDiscoveryError()
			m.logger.Warn("discovery completed with partial errors", "source", source, "error", partial)
		}
		if changed {
			m.notifyChange()
		}
		m.logger.Info("discovery complete", "source", source, "items", len(items))
	}
	m.mu.Lock()
	var previous SourceStatus
	if source == config.SourceDocker {
		previous = m.status.Docker
	} else {
		previous = m.status.Kubernetes
	}
	if hardErr != nil {
		// Keep the last successful timestamp/count visible after a failed
		// attempt; the error field explains why this run did not update them.
		status.LastSync = previous.LastSync
		status.Count = previous.Count
	}
	if source == config.SourceDocker {
		m.status.Docker = status
	} else {
		m.status.Kubernetes = status
	}
	m.mu.Unlock()
}
