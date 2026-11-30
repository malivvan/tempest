package series

import (
	"context"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Label is one metric label.
type Label struct {
	Name  string
	Value string
}

// MetricSink receives metric updates. SeriesSink is the series-store-backed
// implementation; BlackholeSink and FanoutSink are provided for callers that
// want to discard metrics or fan them out.
type MetricSink interface {
	// SetGauge retains the last value for a gauge.
	SetGauge(key []string, val float32)
	SetGaugeWithLabels(key []string, val float32, labels []Label)

	// EmitKey emits a key/value pair.
	EmitKey(key []string, val float32)

	// IncrCounter accumulates a counter delta.
	IncrCounter(key []string, val float32)
	IncrCounterWithLabels(key []string, val float32, labels []Label)

	// AddSample records one timing or distribution sample.
	AddSample(key []string, val float32)
	AddSampleWithLabels(key []string, val float32, labels []Label)
}

// PrecisionGaugeMetricSink is the optional 64-bit gauge capability.
type PrecisionGaugeMetricSink interface {
	SetPrecisionGauge(key []string, val float64)
	SetPrecisionGaugeWithLabels(key []string, val float64, labels []Label)
}

// ShutdownSink is a sink that can flush and release resources.
type ShutdownSink interface {
	MetricSink
	Shutdown()
}

// MetricsConfig configures a Metrics instance. The prefix, hostname, service
// and filter fields mirror the metrics vocabulary the vendored raft code uses.
type MetricsConfig struct {
	ServiceName          string
	HostName             string
	EnableHostname       bool
	EnableHostnameLabel  bool
	EnableServiceLabel   bool
	EnableRuntimeMetrics bool
	EnableTypePrefix     bool
	TimerGranularity     time.Duration
	ProfileInterval      time.Duration

	AllowedPrefixes []string
	BlockedPrefixes []string
	AllowedLabels   []string
	BlockedLabels   []string
	FilterDefault   bool
}

// DefaultMetricsConfig returns a configuration for serviceName. Hostname
// prefixing is enabled and runtime metrics are collected, matching the
// historical raft metrics defaults.
func DefaultMetricsConfig(serviceName string) *MetricsConfig {
	name, _ := os.Hostname()
	return &MetricsConfig{
		ServiceName:          serviceName,
		HostName:             name,
		EnableHostname:       true,
		EnableRuntimeMetrics: true,
		TimerGranularity:     time.Millisecond,
		ProfileInterval:      time.Second,
		FilterDefault:        true,
	}
}

// Metrics applies prefixes, labels and filters before forwarding an update to
// its sink.
type Metrics struct {
	MetricsConfig

	sink MetricSink

	filterLock    sync.RWMutex
	allowedLabels map[string]bool
	blockedLabels map[string]bool

	lastNumGC uint32

	stop      chan struct{}
	closeOnce sync.Once
}

// NewMetrics returns a Metrics that forwards to sink. A nil config selects
// DefaultMetricsConfig(""), and a nil sink discards updates.
func NewMetrics(conf *MetricsConfig, sink MetricSink) (*Metrics, error) {
	if conf == nil {
		conf = DefaultMetricsConfig("")
	}
	if sink == nil {
		sink = &BlackholeSink{}
	}
	cfg := *conf
	if cfg.TimerGranularity <= 0 {
		cfg.TimerGranularity = time.Millisecond
	}
	if cfg.ProfileInterval <= 0 {
		cfg.ProfileInterval = time.Second
	}
	m := &Metrics{MetricsConfig: cfg, sink: sink}
	m.UpdateFilterAndLabels(cfg.AllowedPrefixes, cfg.BlockedPrefixes, cfg.AllowedLabels, cfg.BlockedLabels)
	if cfg.EnableRuntimeMetrics {
		m.stop = make(chan struct{})
		go m.collectStats()
	}
	return m, nil
}

// globalMetrics is the process-wide instance. It starts as a blackhole so a
// package-level metric call never panics before configuration.
var globalMetrics atomic.Pointer[Metrics]

func init() {
	m, _ := NewMetrics(DefaultMetricsConfig(""), &BlackholeSink{})
	globalMetrics.Store(m)
}

// Default returns the shared metrics instance.
func Default() *Metrics {
	if m := globalMetrics.Load(); m != nil {
		return m
	}
	return nil
}

// SetGlobal installs m as the process-wide metrics instance.
func SetGlobal(m *Metrics) {
	if m != nil {
		globalMetrics.Store(m)
	}
}

// ResetGlobal restores the process-wide blackhole instance. It is used by
// tests that install a temporary sink.
func ResetGlobal() {
	m, _ := NewMetrics(&MetricsConfig{FilterDefault: true}, &BlackholeSink{})
	SetGlobal(m)
}

// NewGlobalMetrics creates a metrics instance and installs it globally.
func NewGlobalMetrics(conf *MetricsConfig, sink MetricSink) (*Metrics, error) {
	m, err := NewMetrics(conf, sink)
	if err == nil {
		SetGlobal(m)
	}
	return m, err
}

// Shutdown stops runtime collection and shuts the sink down.
func (m *Metrics) Shutdown() {
	if m == nil {
		return
	}
	m.closeOnce.Do(func() {
		if m.stop != nil {
			close(m.stop)
		}
	})
	if s, ok := m.sink.(ShutdownSink); ok {
		s.Shutdown()
	}
}

// SetGauge records a gauge value.
func (m *Metrics) SetGauge(key []string, val float32) {
	m.SetGaugeWithLabels(key, val, nil)
}

// SetGaugeWithLabels records a gauge value with labels.
func (m *Metrics) SetGaugeWithLabels(key []string, val float32, labels []Label) {
	if m == nil {
		return
	}
	if m.HostName != "" {
		if m.EnableHostnameLabel {
			labels = append(labels, Label{"host", m.HostName})
		} else if m.EnableHostname {
			key = insertFirst(m.HostName, key)
		}
	}
	if m.EnableTypePrefix {
		key = insertFirst("gauge", key)
	}
	if m.ServiceName != "" {
		if m.EnableServiceLabel {
			labels = append(labels, Label{"service", m.ServiceName})
		} else {
			key = insertFirst(m.ServiceName, key)
		}
	}
	allowed, filtered := m.allowMetric(key, labels)
	if !allowed {
		return
	}
	m.sink.SetGaugeWithLabels(key, val, filtered)
}

// SetPrecisionGauge records a 64-bit gauge value.
func (m *Metrics) SetPrecisionGauge(key []string, val float64) {
	m.SetPrecisionGaugeWithLabels(key, val, nil)
}

// SetPrecisionGaugeWithLabels records a 64-bit gauge value with labels.
func (m *Metrics) SetPrecisionGaugeWithLabels(key []string, val float64, labels []Label) {
	if m == nil {
		return
	}
	if m.HostName != "" {
		if m.EnableHostnameLabel {
			labels = append(labels, Label{"host", m.HostName})
		} else if m.EnableHostname {
			key = insertFirst(m.HostName, key)
		}
	}
	if m.EnableTypePrefix {
		key = insertFirst("gauge", key)
	}
	if m.ServiceName != "" {
		if m.EnableServiceLabel {
			labels = append(labels, Label{"service", m.ServiceName})
		} else {
			key = insertFirst(m.ServiceName, key)
		}
	}
	allowed, filtered := m.allowMetric(key, labels)
	if !allowed {
		return
	}
	if sink, ok := m.sink.(PrecisionGaugeMetricSink); ok {
		sink.SetPrecisionGaugeWithLabels(key, val, filtered)
	}
}

// EmitKey emits a key/value pair.
func (m *Metrics) EmitKey(key []string, val float32) {
	if m == nil {
		return
	}
	if m.EnableTypePrefix {
		key = insertFirst("kv", key)
	}
	if m.ServiceName != "" {
		key = insertFirst(m.ServiceName, key)
	}
	allowed, _ := m.allowMetric(key, nil)
	if !allowed {
		return
	}
	m.sink.EmitKey(key, val)
}

// IncrCounter adds a counter delta.
func (m *Metrics) IncrCounter(key []string, val float32) {
	m.IncrCounterWithLabels(key, val, nil)
}

// IncrCounterWithLabels adds a counter delta with labels.
func (m *Metrics) IncrCounterWithLabels(key []string, val float32, labels []Label) {
	if m == nil {
		return
	}
	if m.HostName != "" && m.EnableHostnameLabel {
		labels = append(labels, Label{"host", m.HostName})
	}
	if m.EnableTypePrefix {
		key = insertFirst("counter", key)
	}
	if m.ServiceName != "" {
		if m.EnableServiceLabel {
			labels = append(labels, Label{"service", m.ServiceName})
		} else {
			key = insertFirst(m.ServiceName, key)
		}
	}
	allowed, filtered := m.allowMetric(key, labels)
	if !allowed {
		return
	}
	m.sink.IncrCounterWithLabels(key, val, filtered)
}

// AddSample records one sample.
func (m *Metrics) AddSample(key []string, val float32) {
	m.AddSampleWithLabels(key, val, nil)
}

// AddSampleWithLabels records one sample with labels.
func (m *Metrics) AddSampleWithLabels(key []string, val float32, labels []Label) {
	if m == nil {
		return
	}
	if m.HostName != "" && m.EnableHostnameLabel {
		labels = append(labels, Label{"host", m.HostName})
	}
	if m.EnableTypePrefix {
		key = insertFirst("sample", key)
	}
	if m.ServiceName != "" {
		if m.EnableServiceLabel {
			labels = append(labels, Label{"service", m.ServiceName})
		} else {
			key = insertFirst(m.ServiceName, key)
		}
	}
	allowed, filtered := m.allowMetric(key, labels)
	if !allowed {
		return
	}
	m.sink.AddSampleWithLabels(key, val, filtered)
}

// MeasureSince records the time elapsed since start, in TimerGranularity units
// (milliseconds by default).
func (m *Metrics) MeasureSince(key []string, start time.Time) {
	m.MeasureSinceWithLabels(key, start, nil)
}

// MeasureSinceWithLabels records elapsed time with labels.
func (m *Metrics) MeasureSinceWithLabels(key []string, start time.Time, labels []Label) {
	if m == nil {
		return
	}
	if m.HostName != "" && m.EnableHostnameLabel {
		labels = append(labels, Label{"host", m.HostName})
	}
	if m.EnableTypePrefix {
		key = insertFirst("timer", key)
	}
	if m.ServiceName != "" {
		if m.EnableServiceLabel {
			labels = append(labels, Label{"service", m.ServiceName})
		} else {
			key = insertFirst(m.ServiceName, key)
		}
	}
	allowed, filtered := m.allowMetric(key, labels)
	if !allowed {
		return
	}
	elapsed := time.Since(start)
	val := float32(elapsed.Nanoseconds()) / float32(m.TimerGranularity)
	m.sink.AddSampleWithLabels(key, val, filtered)
}

// UpdateFilter replaces the prefix filter, keeping the current label filters.
func (m *Metrics) UpdateFilter(allow, block []string) {
	m.UpdateFilterAndLabels(allow, block, m.AllowedLabels, m.BlockedLabels)
}

// UpdateFilterAndLabels replaces the prefix and label filters.
func (m *Metrics) UpdateFilterAndLabels(allow, block, allowedLabels, blockedLabels []string) {
	if m == nil {
		return
	}
	m.filterLock.Lock()
	defer m.filterLock.Unlock()

	m.AllowedPrefixes = append([]string(nil), allow...)
	m.BlockedPrefixes = append([]string(nil), block...)
	if allowedLabels == nil {
		m.allowedLabels = nil
	} else {
		m.allowedLabels = make(map[string]bool, len(allowedLabels))
		for _, name := range allowedLabels {
			m.allowedLabels[name] = true
		}
	}
	m.blockedLabels = make(map[string]bool, len(blockedLabels))
	for _, name := range blockedLabels {
		m.blockedLabels[name] = true
	}
	m.AllowedLabels = append([]string(nil), allowedLabels...)
	m.BlockedLabels = append([]string(nil), blockedLabels...)
}

// prefixMatch reports whether name equals prefix or starts a dotted segment
// with it.
func prefixMatch(prefix, name string) bool {
	return name == prefix || strings.HasPrefix(name, prefix+".")
}

// allowMetric applies the prefix and label filters.
func (m *Metrics) allowMetric(key []string, labels []Label) (bool, []Label) {
	m.filterLock.RLock()
	defer m.filterLock.RUnlock()

	allowed := m.FilterDefault
	name := strings.Join(key, ".")
	best := -1
	for _, prefix := range m.AllowedPrefixes {
		if prefixMatch(prefix, name) && len(prefix) > best {
			best = len(prefix)
			allowed = true
		}
	}
	for _, prefix := range m.BlockedPrefixes {
		if prefixMatch(prefix, name) && len(prefix) >= best {
			best = len(prefix)
			allowed = false
		}
	}
	return allowed, m.filterLabels(labels)
}

func (m *Metrics) filterLabels(labels []Label) []Label {
	if labels == nil {
		return nil
	}
	out := make([]Label, 0, len(labels))
	for _, label := range labels {
		if m.blockedLabels != nil && m.blockedLabels[label.Name] {
			continue
		}
		if m.allowedLabels != nil && !m.allowedLabels[label.Name] {
			continue
		}
		out = append(out, label)
	}
	return out
}

func (m *Metrics) collectStats() {
	ticker := time.NewTicker(m.ProfileInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			m.EmitRuntimeStats()
		case <-m.stop:
			return
		}
	}
}

// EmitRuntimeStats writes goroutine, memory and GC metrics.
func (m *Metrics) EmitRuntimeStats() {
	if m == nil {
		return
	}
	m.SetGauge([]string{"runtime", "num_goroutines"}, float32(runtime.NumGoroutine()))
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	m.SetGauge([]string{"runtime", "alloc_bytes"}, float32(stats.Alloc))
	m.SetGauge([]string{"runtime", "sys_bytes"}, float32(stats.Sys))
	m.SetGauge([]string{"runtime", "malloc_count"}, float32(stats.Mallocs))
	m.SetGauge([]string{"runtime", "free_count"}, float32(stats.Frees))
	m.SetGauge([]string{"runtime", "heap_objects"}, float32(stats.HeapObjects))
	m.SetGauge([]string{"runtime", "total_gc_pause_ns"}, float32(stats.PauseTotalNs))
	m.SetGauge([]string{"runtime", "total_gc_runs"}, float32(stats.NumGC))

	num := stats.NumGC
	if num < m.lastNumGC {
		m.lastNumGC = 0
	}
	if num-m.lastNumGC >= 256 {
		m.lastNumGC = num - 255
	}
	for i := m.lastNumGC; i < num; i++ {
		m.AddSample([]string{"runtime", "gc_pause_ns"}, float32(stats.PauseNs[i%256]))
	}
	m.lastNumGC = num
}

func insertFirst(v string, s []string) []string {
	out := make([]string, len(s)+1)
	out[0] = v
	copy(out[1:], s)
	return out
}

// BlackholeSink discards every metric.
type BlackholeSink struct{}

func (*BlackholeSink) SetGauge([]string, float32)                             {}
func (*BlackholeSink) SetGaugeWithLabels([]string, float32, []Label)          {}
func (*BlackholeSink) SetPrecisionGauge([]string, float64)                    {}
func (*BlackholeSink) SetPrecisionGaugeWithLabels([]string, float64, []Label) {}
func (*BlackholeSink) EmitKey([]string, float32)                              {}
func (*BlackholeSink) IncrCounter([]string, float32)                          {}
func (*BlackholeSink) IncrCounterWithLabels([]string, float32, []Label)       {}
func (*BlackholeSink) AddSample([]string, float32)                            {}
func (*BlackholeSink) AddSampleWithLabels([]string, float32, []Label)         {}

// FanoutSink forwards every metric to each sink in order.
type FanoutSink []MetricSink

func (s FanoutSink) SetGauge(key []string, val float32) {
	s.SetGaugeWithLabels(key, val, nil)
}

func (s FanoutSink) SetGaugeWithLabels(key []string, val float32, labels []Label) {
	for _, sink := range s {
		sink.SetGaugeWithLabels(key, val, labels)
	}
}

func (s FanoutSink) SetPrecisionGauge(key []string, val float64) {
	s.SetPrecisionGaugeWithLabels(key, val, nil)
}

func (s FanoutSink) SetPrecisionGaugeWithLabels(key []string, val float64, labels []Label) {
	for _, sink := range s {
		if precise, ok := sink.(PrecisionGaugeMetricSink); ok {
			precise.SetPrecisionGaugeWithLabels(key, val, labels)
		}
	}
}

func (s FanoutSink) EmitKey(key []string, val float32) {
	for _, sink := range s {
		sink.EmitKey(key, val)
	}
}

func (s FanoutSink) IncrCounter(key []string, val float32) {
	s.IncrCounterWithLabels(key, val, nil)
}

func (s FanoutSink) IncrCounterWithLabels(key []string, val float32, labels []Label) {
	for _, sink := range s {
		sink.IncrCounterWithLabels(key, val, labels)
	}
}

func (s FanoutSink) AddSample(key []string, val float32) {
	s.AddSampleWithLabels(key, val, nil)
}

func (s FanoutSink) AddSampleWithLabels(key []string, val float32, labels []Label) {
	for _, sink := range s {
		sink.AddSampleWithLabels(key, val, labels)
	}
}

// SeriesSinkConfig configures a SeriesSink.
type SeriesSinkConfig struct {
	// Store receives the metric points. It is required.
	Store *Store
	// Prefix is prepended to every metric series name.
	Prefix string
	// FlushInterval bounds how long a point stays buffered. The default is one
	// second.
	FlushInterval time.Duration
	// MaxBatch flushes early once this many points are buffered. The default is
	// 1024.
	MaxBatch int
	// Now supplies the point timestamp; nil selects time.Now.
	Now func() time.Time
}

// SeriesSink writes metric updates as points in a series store. Updates are
// buffered and flushed in batches so a hot raft path does not fsync per sample.
type SeriesSink struct {
	store         *Store
	prefix        string
	flushInterval time.Duration
	maxBatch      int
	now           func() time.Time

	mu     sync.Mutex
	buffer map[string][]Point
	count  int

	flushMu sync.Mutex
	lastErr error

	flushCh chan struct{}
	stop    chan struct{}
	once    sync.Once
}

// NewSeriesSink starts a buffered metrics sink over store.
func NewSeriesSink(cfg SeriesSinkConfig) (*SeriesSink, error) {
	if cfg.Store == nil {
		return nil, ErrNilParam
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = time.Second
	}
	if cfg.MaxBatch <= 0 {
		cfg.MaxBatch = 1024
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	s := &SeriesSink{
		store:         cfg.Store,
		prefix:        cfg.Prefix,
		flushInterval: cfg.FlushInterval,
		maxBatch:      cfg.MaxBatch,
		now:           cfg.Now,
		buffer:        make(map[string][]Point),
		flushCh:       make(chan struct{}, 1),
		stop:          make(chan struct{}),
	}
	go s.run()
	return s, nil
}

// Err returns the last flush error, if any.
func (s *SeriesSink) Err() error {
	if s == nil {
		return nil
	}
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	return s.lastErr
}

func (s *SeriesSink) run() {
	ticker := time.NewTicker(s.flushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			_ = s.Flush()
		case <-s.flushCh:
			_ = s.Flush()
		case <-s.stop:
			return
		}
	}
}

// Flush writes every buffered point in batches.
func (s *SeriesSink) Flush() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	buffer := s.buffer
	s.buffer = make(map[string][]Point)
	s.count = 0
	s.mu.Unlock()
	if len(buffer) == 0 {
		return nil
	}

	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	var first error
	for name, points := range buffer {
		if err := s.store.Series(name).InsertMany(context.Background(), points); err != nil && first == nil {
			first = err
		}
	}
	s.lastErr = first
	return first
}

// Shutdown flushes and stops the background flusher.
func (s *SeriesSink) Shutdown() {
	if s == nil {
		return
	}
	s.once.Do(func() {
		close(s.stop)
	})
	_ = s.Flush()
}

func (s *SeriesSink) record(key []string, labels []Label, val float64) {
	if s == nil || s.store == nil {
		return
	}
	name := s.seriesName(key, labels)
	point := Point{Timestamp: s.now().UnixNano(), Value: val}
	s.mu.Lock()
	s.buffer[name] = append(s.buffer[name], point)
	s.count++
	full := s.count >= s.maxBatch
	s.mu.Unlock()
	if full {
		select {
		case s.flushCh <- struct{}{}:
		default:
		}
	}
}

func (s *SeriesSink) seriesName(key []string, labels []Label) string {
	parts := make([]string, 0, len(key)+1)
	if s.prefix != "" {
		parts = append(parts, s.prefix)
	}
	parts = append(parts, key...)
	name := strings.Join(parts, ".")
	if name == "" {
		name = "metric"
	}
	if len(labels) == 0 {
		return name
	}
	sorted := append([]Label(nil), labels...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Name == sorted[j].Name {
			return sorted[i].Value < sorted[j].Value
		}
		return sorted[i].Name < sorted[j].Name
	})
	var b strings.Builder
	b.WriteString(name)
	b.WriteByte('{')
	for i, label := range sorted {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(label.Name)
		b.WriteByte('=')
		b.WriteString(label.Value)
	}
	b.WriteByte('}')
	return b.String()
}

func (s *SeriesSink) SetGauge(key []string, val float32) {
	s.SetGaugeWithLabels(key, val, nil)
}

func (s *SeriesSink) SetGaugeWithLabels(key []string, val float32, labels []Label) {
	s.record(key, labels, float64(val))
}

func (s *SeriesSink) SetPrecisionGauge(key []string, val float64) {
	s.SetPrecisionGaugeWithLabels(key, val, nil)
}

func (s *SeriesSink) SetPrecisionGaugeWithLabels(key []string, val float64, labels []Label) {
	s.record(key, labels, val)
}

func (s *SeriesSink) EmitKey(key []string, val float32) {
	s.record(key, nil, float64(val))
}

func (s *SeriesSink) IncrCounter(key []string, val float32) {
	s.IncrCounterWithLabels(key, val, nil)
}

func (s *SeriesSink) IncrCounterWithLabels(key []string, val float32, labels []Label) {
	s.record(key, labels, float64(val))
}

func (s *SeriesSink) AddSample(key []string, val float32) {
	s.AddSampleWithLabels(key, val, nil)
}

func (s *SeriesSink) AddSampleWithLabels(key []string, val float32, labels []Label) {
	s.record(key, labels, float64(val))
}

// Package-level helpers forward to Default. They are no-ops until a global
// metrics instance is configured.

// SetGauge records a gauge on the global metrics instance.
func SetGauge(key []string, val float32) { Default().SetGauge(key, val) }

// SetGaugeWithLabels records a labelled gauge.
func SetGaugeWithLabels(key []string, val float32, labels []Label) {
	Default().SetGaugeWithLabels(key, val, labels)
}

// SetPrecisionGauge records a 64-bit gauge.
func SetPrecisionGauge(key []string, val float64) { Default().SetPrecisionGauge(key, val) }

// SetPrecisionGaugeWithLabels records a labelled 64-bit gauge.
func SetPrecisionGaugeWithLabels(key []string, val float64, labels []Label) {
	Default().SetPrecisionGaugeWithLabels(key, val, labels)
}

// EmitKey emits a key/value pair.
func EmitKey(key []string, val float32) { Default().EmitKey(key, val) }

// IncrCounter adds a counter delta.
func IncrCounter(key []string, val float32) { Default().IncrCounter(key, val) }

// IncrCounterWithLabels adds a labelled counter delta.
func IncrCounterWithLabels(key []string, val float32, labels []Label) {
	Default().IncrCounterWithLabels(key, val, labels)
}

// AddSample records a sample.
func AddSample(key []string, val float32) { Default().AddSample(key, val) }

// AddSampleWithLabels records a labelled sample.
func AddSampleWithLabels(key []string, val float32, labels []Label) {
	Default().AddSampleWithLabels(key, val, labels)
}

// MeasureSince records elapsed time in milliseconds.
func MeasureSince(key []string, start time.Time) { Default().MeasureSince(key, start) }

// MeasureSinceWithLabels records labelled elapsed time.
func MeasureSinceWithLabels(key []string, start time.Time, labels []Label) {
	Default().MeasureSinceWithLabels(key, start, labels)
}
