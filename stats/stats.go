package stats

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultThreshold is the block-range size above which an eth_getLogs
	// request is considered "large".
	DefaultThreshold uint64 = 250
	// DefaultTopN limits how many address/topic entries are written per list.
	DefaultTopN = 20
	// DefaultMaxKeys limits the number of distinct keys tracked per map.
	DefaultMaxKeys = 2000

	maxHosts    = 32
	maxKeyBytes = 128
)

// Options configures a Collector.
type Options struct {
	Threshold uint64
	TopN      int
	MaxKeys   int
}

// KeyCount is one aggregated key with its request count.
type KeyCount struct {
	Key   string `json:"key"`
	Count uint64 `json:"count"`
}

// ListStats holds the address and topic breakdown for one scope.
type ListStats struct {
	Addresses []KeyCount `json:"addresses"`
	Topics    []KeyCount `json:"topics"`
}

// HostStats is the per-Host breakdown of large requests.
type HostStats struct {
	LargeGetLogs uint64 `json:"large_getlogs"`
	ListStats
}

// ScopeStats holds counters for either the current window or all time.
type ScopeStats struct {
	TotalGetLogs uint64               `json:"total_getlogs"`
	LargeGetLogs uint64               `json:"large_getlogs"`
	Global       ListStats            `json:"global"`
	Hosts        map[string]HostStats `json:"hosts,omitempty"`
}

// Snapshot is the JSON document written to disk.
type Snapshot struct {
	Since                 time.Time  `json:"since"`
	GeneratedAt           time.Time  `json:"generated_at"`
	WindowSeconds         float64    `json:"window_seconds"`
	Threshold             uint64     `json:"threshold"`
	ParseErrors           uint64     `json:"parse_errors"`
	DroppedKeys           uint64     `json:"dropped_keys"`
	LatestBlock           uint64     `json:"latest_block,omitempty"`
	LatestBlockAgeSeconds float64    `json:"latest_block_age_seconds,omitempty"`
	LatestBlockErrors     uint64     `json:"latest_block_errors"`
	Window                ScopeStats `json:"window"`
	Cumulative            ScopeStats `json:"cumulative"`
}

type counters struct {
	totalGetLogs uint64
	largeGetLogs uint64
	addresses    map[string]uint64
	topics       map[string]uint64
}

func newCounters() *counters {
	return &counters{
		addresses: make(map[string]uint64),
		topics:    make(map[string]uint64),
	}
}

// Collector aggregates eth_getLogs statistics. It is safe for concurrent use.
type Collector struct {
	opts Options

	mu              sync.Mutex
	since           time.Time
	windowStart     time.Time
	parseErrors     uint64
	droppedKeys     uint64
	window          counters
	cumulative      counters
	windowHosts     map[string]*counters
	cumulativeHosts map[string]*counters
}

// NewCollector creates a Collector, applying defaults for zero values.
func NewCollector(opts Options) *Collector {
	if opts.Threshold == 0 {
		opts.Threshold = DefaultThreshold
	}
	if opts.TopN <= 0 {
		opts.TopN = DefaultTopN
	}
	if opts.MaxKeys <= 0 {
		opts.MaxKeys = DefaultMaxKeys
	}
	now := time.Now()
	return &Collector{
		opts:            opts,
		since:           now,
		windowStart:     now,
		window:          *newCounters(),
		cumulative:      *newCounters(),
		windowHosts:     make(map[string]*counters),
		cumulativeHosts: make(map[string]*counters),
	}
}

// RecordGetLogs records one eth_getLogs request. rangeKnown reports whether
// blockRange could be determined; when it could not, the request only counts
// towards the total and the parse-error counter.
func (c *Collector) RecordGetLogs(host string, blockRange uint64, rangeKnown bool, addresses, topics []string) {
	host = strings.ToLower(host)
	if host == "" {
		host = "*"
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.window.totalGetLogs++
	c.cumulative.totalGetLogs++

	if !rangeKnown {
		c.parseErrors++
		return
	}
	if blockRange <= c.opts.Threshold {
		return
	}

	c.window.largeGetLogs++
	c.cumulative.largeGetLogs++
	c.addKeys(&c.window, addresses, topics)
	c.addKeys(&c.cumulative, addresses, topics)
	wHost, wDropped := c.hostCounters(c.windowHosts, host)
	cHost, cDropped := c.hostCounters(c.cumulativeHosts, host)
	if wDropped || cDropped {
		c.droppedKeys++
	}
	if wHost != nil {
		wHost.largeGetLogs++
		c.addKeys(wHost, addresses, topics)
	}
	if cHost != nil {
		cHost.largeGetLogs++
		c.addKeys(cHost, addresses, topics)
	}
}

func (c *Collector) hostCounters(hosts map[string]*counters, host string) (*counters, bool) {
	if hc, ok := hosts[host]; ok {
		return hc, false
	}
	if len(hosts) >= maxHosts {
		return nil, true
	}
	hc := newCounters()
	hosts[host] = hc
	return hc, false
}

func (c *Collector) addKeys(ct *counters, addresses, topics []string) {
	for _, key := range addresses {
		c.addKey(ct.addresses, key)
	}
	for _, key := range topics {
		c.addKey(ct.topics, key)
	}
}

func (c *Collector) addKey(m map[string]uint64, key string) {
	if key == "" {
		return
	}
	if len(key) > maxKeyBytes {
		c.droppedKeys++
		return
	}
	if _, ok := m[key]; ok {
		m[key]++
		return
	}
	if len(m) >= c.opts.MaxKeys {
		c.droppedKeys++
		return
	}
	m[key] = 1
}

// Snapshot returns the current counters and resets the window counters.
func (c *Collector) Snapshot() Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	snap := Snapshot{
		Since:         c.since,
		GeneratedAt:   now,
		WindowSeconds: now.Sub(c.windowStart).Seconds(),
		Threshold:     c.opts.Threshold,
		ParseErrors:   c.parseErrors,
		DroppedKeys:   c.droppedKeys,
		Window:        c.scopeStats(c.window, c.windowHosts),
		Cumulative:    c.scopeStats(c.cumulative, c.cumulativeHosts),
	}

	c.window = *newCounters()
	c.windowHosts = make(map[string]*counters)
	c.windowStart = now

	return snap
}

func (c *Collector) scopeStats(ct counters, hosts map[string]*counters) ScopeStats {
	out := ScopeStats{
		TotalGetLogs: ct.totalGetLogs,
		LargeGetLogs: ct.largeGetLogs,
		Global: ListStats{
			Addresses: topCounts(ct.addresses, c.opts.TopN),
			Topics:    topCounts(ct.topics, c.opts.TopN),
		},
	}
	if len(hosts) > 0 {
		out.Hosts = make(map[string]HostStats, len(hosts))
		for host, hc := range hosts {
			out.Hosts[host] = HostStats{
				LargeGetLogs: hc.largeGetLogs,
				ListStats: ListStats{
					Addresses: topCounts(hc.addresses, c.opts.TopN),
					Topics:    topCounts(hc.topics, c.opts.TopN),
				},
			}
		}
	}
	return out
}

func topCounts(m map[string]uint64, topN int) []KeyCount {
	list := make([]KeyCount, 0, len(m))
	for key, count := range m {
		list = append(list, KeyCount{Key: key, Count: count})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Count != list[j].Count {
			return list[i].Count > list[j].Count
		}
		return list[i].Key < list[j].Key
	})
	if topN > 0 && len(list) > topN {
		list = list[:topN]
	}
	return list
}

// WriteSnapshotFile atomically writes a snapshot as indented JSON.
func WriteSnapshotFile(path string, snap Snapshot) error {
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// MetaProvider returns the latest block height cached by the caller, its age
// and the number of failed refreshes.
type MetaProvider func() (latestBlock uint64, age time.Duration, errors uint64)

// RunReporter periodically writes snapshots to path until ctx is cancelled.
func RunReporter(ctx context.Context, c *Collector, path string, interval time.Duration, meta MetaProvider) {
	if interval <= 0 {
		interval = time.Minute
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			snap := c.Snapshot()
			if meta != nil {
				height, age, errs := meta()
				snap.LatestBlock = height
				snap.LatestBlockAgeSeconds = age.Seconds()
				snap.LatestBlockErrors = errs
			}
			if err := WriteSnapshotFile(path, snap); err != nil {
				log.Printf("getlogs stats: write %s failed: %v", path, err)
			}
		}
	}
}
