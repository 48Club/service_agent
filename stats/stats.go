package stats

import (
	"container/heap"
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
	// DefaultMaxKeys is the capacity of each heavy-hitter list.
	DefaultMaxKeys = 2000

	// AlgorithmSpaceSaving identifies the heavy-hitter algorithm in snapshots.
	AlgorithmSpaceSaving = "space-saving"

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
// Evictions counts heavy-hitter key replacements (approximations), not errors.
type ScopeStats struct {
	TotalGetLogs uint64               `json:"total_getlogs"`
	LargeGetLogs uint64               `json:"large_getlogs"`
	Evictions    uint64               `json:"evictions"`
	Global       ListStats            `json:"global"`
	Hosts        map[string]HostStats `json:"hosts,omitempty"`
}

// Snapshot is the JSON document written to disk.
type Snapshot struct {
	Since                 time.Time  `json:"since"`
	GeneratedAt           time.Time  `json:"generated_at"`
	WindowSeconds         float64    `json:"window_seconds"`
	Threshold             uint64     `json:"threshold"`
	Algorithm             string     `json:"algorithm"`
	KeyCapacity           int        `json:"key_capacity"`
	ParseErrors           uint64     `json:"parse_errors"`
	LatestBlock           uint64     `json:"latest_block,omitempty"`
	LatestBlockAgeSeconds float64    `json:"latest_block_age_seconds,omitempty"`
	LatestBlockErrors     uint64     `json:"latest_block_errors"`
	Window                ScopeStats `json:"window"`
	Cumulative            ScopeStats `json:"cumulative"`
}

type hhEntry struct {
	key   string
	count uint64
}

// heavyHitters tracks an approximate top-K set with the Space-Saving
// algorithm: when full, the least frequent key is replaced by the new key and
// inherits its count plus one. Counts are upper bounds, but a key that becomes
// frequent after the list filled is still admitted once it displaces a colder
// key (unlike a first-come-first-served capped map).
type heavyHitters struct {
	capacity  int
	counts    map[string]uint64
	entries   []hhEntry // min-heap by (count, key)
	index     map[string]int
	evictions uint64
}

func newHeavyHitters(capacity int) *heavyHitters {
	if capacity < 1 {
		capacity = 1
	}
	return &heavyHitters{
		capacity: capacity,
		counts:   make(map[string]uint64, capacity),
		index:    make(map[string]int, capacity),
	}
}

func (h *heavyHitters) Add(key string) {
	if key == "" || len(key) > maxKeyBytes {
		return
	}

	if count, ok := h.counts[key]; ok {
		count++
		h.counts[key] = count
		i := h.index[key]
		h.entries[i].count = count
		heap.Fix(h, i)
		return
	}

	if len(h.counts) >= h.capacity {
		min := heap.Pop(h).(hhEntry)
		h.evictions++
		count := min.count + 1
		h.counts[key] = count
		heap.Push(h, hhEntry{key: key, count: count})
		return
	}

	h.counts[key] = 1
	heap.Push(h, hhEntry{key: key, count: 1})
}

// TopN returns the current heavy hitters sorted by approximate count.
func (h *heavyHitters) TopN(n int) []KeyCount {
	entries := make([]hhEntry, len(h.entries))
	copy(entries, h.entries)
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].count != entries[j].count {
			return entries[i].count > entries[j].count
		}
		return entries[i].key < entries[j].key
	})
	if n > 0 && len(entries) > n {
		entries = entries[:n]
	}
	out := make([]KeyCount, 0, len(entries))
	for _, entry := range entries {
		out = append(out, KeyCount{Key: entry.key, Count: entry.count})
	}
	return out
}

func (h *heavyHitters) Len() int { return len(h.entries) }

func (h *heavyHitters) Less(i, j int) bool {
	if h.entries[i].count != h.entries[j].count {
		return h.entries[i].count < h.entries[j].count
	}
	return h.entries[i].key < h.entries[j].key
}

func (h *heavyHitters) Swap(i, j int) {
	h.entries[i], h.entries[j] = h.entries[j], h.entries[i]
	h.index[h.entries[i].key] = i
	h.index[h.entries[j].key] = j
}

func (h *heavyHitters) Push(x any) {
	entry := x.(hhEntry)
	h.index[entry.key] = len(h.entries)
	h.entries = append(h.entries, entry)
}

func (h *heavyHitters) Pop() any {
	last := len(h.entries) - 1
	entry := h.entries[last]
	h.entries = h.entries[:last]
	delete(h.index, entry.key)
	delete(h.counts, entry.key)
	return entry
}

type counters struct {
	totalGetLogs uint64
	largeGetLogs uint64
	addresses    *heavyHitters
	topics       *heavyHitters
}

func newCounters(capacity int) *counters {
	return &counters{
		addresses: newHeavyHitters(capacity),
		topics:    newHeavyHitters(capacity),
	}
}

// Collector aggregates eth_getLogs statistics. It is safe for concurrent use.
type Collector struct {
	opts Options

	mu                      sync.Mutex
	since                   time.Time
	windowStart             time.Time
	parseErrors             uint64
	window                  *counters
	cumulative              *counters
	windowHosts             map[string]*counters
	cumulativeHosts         map[string]*counters
	windowHostEvictions     uint64
	cumulativeHostEvictions uint64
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
		window:          newCounters(opts.MaxKeys),
		cumulative:      newCounters(opts.MaxKeys),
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
	c.addKeys(c.window, addresses, topics)
	c.addKeys(c.cumulative, addresses, topics)

	wHost, wDropped := c.hostCounters(c.windowHosts, host)
	cHost, cDropped := c.hostCounters(c.cumulativeHosts, host)
	if wDropped {
		c.windowHostEvictions++
	}
	if cDropped {
		c.cumulativeHostEvictions++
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
	hc := newCounters(c.opts.MaxKeys)
	hosts[host] = hc
	return hc, false
}

func (c *Collector) addKeys(ct *counters, addresses, topics []string) {
	for _, key := range addresses {
		ct.addresses.Add(key)
	}
	for _, key := range topics {
		ct.topics.Add(key)
	}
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
		Algorithm:     AlgorithmSpaceSaving,
		KeyCapacity:   c.opts.MaxKeys,
		ParseErrors:   c.parseErrors,
		Window:        c.scopeStats(c.window, c.windowHosts, c.windowHostEvictions),
		Cumulative:    c.scopeStats(c.cumulative, c.cumulativeHosts, c.cumulativeHostEvictions),
	}

	c.window = newCounters(c.opts.MaxKeys)
	c.windowHosts = make(map[string]*counters)
	c.windowHostEvictions = 0
	c.windowStart = now

	return snap
}

func (c *Collector) scopeStats(ct *counters, hosts map[string]*counters, hostEvictions uint64) ScopeStats {
	evictions := ct.addresses.evictions + ct.topics.evictions + hostEvictions
	out := ScopeStats{
		TotalGetLogs: ct.totalGetLogs,
		LargeGetLogs: ct.largeGetLogs,
		Global: ListStats{
			Addresses: ct.addresses.TopN(c.opts.TopN),
			Topics:    ct.topics.TopN(c.opts.TopN),
		},
	}
	if len(hosts) > 0 {
		out.Hosts = make(map[string]HostStats, len(hosts))
		for host, hc := range hosts {
			evictions += hc.addresses.evictions + hc.topics.evictions
			out.Hosts[host] = HostStats{
				LargeGetLogs: hc.largeGetLogs,
				ListStats: ListStats{
					Addresses: hc.addresses.TopN(c.opts.TopN),
					Topics:    hc.topics.TopN(c.opts.TopN),
				},
			}
		}
	}
	out.Evictions = evictions
	return out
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
