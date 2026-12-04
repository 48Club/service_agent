package stats

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollectorThresholdAndScope(t *testing.T) {
	c := NewCollector(Options{Threshold: 250, TopN: 10, MaxKeys: 100})

	// Exactly at the threshold is not large.
	c.RecordGetLogs("rpc.48.club", 250, true, []string{"0xa"}, []string{"0xt"})
	// 251 is large.
	c.RecordGetLogs("rpc.48.club", 251, true, []string{"0xa", "0xb"}, []string{"0xt", "0xu"})
	c.RecordGetLogs("0.48.club", 1000, true, []string{"0xa"}, []string{"0xt"})
	// Unknown range only counts towards totals and parse errors.
	c.RecordGetLogs("rpc.48.club", 0, false, nil, nil)

	snap := c.Snapshot()
	assert.Equal(t, uint64(250), snap.Threshold)
	assert.Equal(t, uint64(4), snap.Window.TotalGetLogs)
	assert.Equal(t, uint64(2), snap.Window.LargeGetLogs)
	assert.Equal(t, uint64(4), snap.Cumulative.TotalGetLogs)
	assert.Equal(t, uint64(2), snap.Cumulative.LargeGetLogs)
	assert.Equal(t, uint64(1), snap.ParseErrors)

	assert.Equal(t, []KeyCount{{Key: "0xa", Count: 2}, {Key: "0xb", Count: 1}}, snap.Window.Global.Addresses)
	assert.Equal(t, []KeyCount{{Key: "0xt", Count: 2}, {Key: "0xu", Count: 1}}, snap.Window.Global.Topics)

	require.Contains(t, snap.Window.Hosts, "rpc.48.club")
	assert.Equal(t, uint64(1), snap.Window.Hosts["rpc.48.club"].LargeGetLogs)
	assert.Equal(t, uint64(1), snap.Window.Hosts["rpc.48.club"].Addresses[0].Count)
	assert.Equal(t, uint64(1), snap.Window.Hosts["0.48.club"].LargeGetLogs)
	assert.Equal(t, []KeyCount{{Key: "0xa", Count: 1}}, snap.Window.Hosts["0.48.club"].Addresses)

	// Snapshot resets the window but not the cumulative counters.
	snap2 := c.Snapshot()
	assert.Equal(t, uint64(0), snap2.Window.TotalGetLogs)
	assert.Equal(t, uint64(0), snap2.Window.LargeGetLogs)
	assert.Empty(t, snap2.Window.Hosts)
	assert.Equal(t, uint64(4), snap2.Cumulative.TotalGetLogs)
	assert.Equal(t, uint64(2), snap2.Cumulative.LargeGetLogs)
}

func TestHeavyHittersAdmitsLateFrequentKey(t *testing.T) {
	h := newHeavyHitters(2)
	h.Add("a")
	h.Add("b")
	for range 10 {
		h.Add("c")
	}

	top := h.TopN(2)
	require.Len(t, top, 2)
	assert.Equal(t, "c", top[0].Key)
	// Space-Saving counts are upper bounds: c inherits the evicted key's
	// count + 1, then increments 9 more times.
	assert.Equal(t, uint64(11), top[0].Count)
	assert.Equal(t, uint64(1), h.evictions)
	_, ok := h.counts["a"]
	assert.False(t, ok, "the tie-broken minimum key should have been evicted")
}

func TestCollectorHeavyHitters(t *testing.T) {
	c := NewCollector(Options{Threshold: 250, TopN: 2, MaxKeys: 2})
	c.RecordGetLogs("h", 300, true, []string{"b", "a", "c"}, []string{"t1", "t2", "t3"})

	snap := c.Snapshot()
	assert.Equal(t, AlgorithmSpaceSaving, snap.Algorithm)
	assert.Equal(t, 2, snap.KeyCapacity)
	assert.Equal(t, []KeyCount{{Key: "c", Count: 2}, {Key: "b", Count: 1}}, snap.Window.Global.Addresses)
	assert.Equal(t, []KeyCount{{Key: "t3", Count: 2}, {Key: "t2", Count: 1}}, snap.Window.Global.Topics)
	// One eviction per list (addresses + topics) across global + host.
	assert.Equal(t, uint64(4), snap.Window.Evictions)
	assert.Equal(t, uint64(4), snap.Cumulative.Evictions)

	// Window evictions reset; cumulative evictions persist.
	snap2 := c.Snapshot()
	assert.Equal(t, uint64(0), snap2.Window.Evictions)
	assert.Equal(t, uint64(4), snap2.Cumulative.Evictions)
}

func TestCollectorHostCap(t *testing.T) {
	c := NewCollector(Options{Threshold: 250, TopN: 10, MaxKeys: 10})
	for i := range maxHosts + 5 {
		host := string(rune('a' + i))
		c.RecordGetLogs(host, 300, true, []string{"0xa"}, nil)
	}
	snap := c.Snapshot()
	assert.Len(t, snap.Cumulative.Hosts, maxHosts)
	// Hosts beyond maxHosts are no longer tracked; this is counted as an
	// eviction, not as an error.
	assert.Equal(t, uint64(5), snap.Window.Evictions)
	assert.Equal(t, uint64(5), snap.Cumulative.Evictions)
}

func TestWriteSnapshotFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "getlogs.json")

	c := NewCollector(Options{Threshold: 250})
	c.RecordGetLogs("rpc.48.club", 500, true, []string{"0xa"}, []string{"0xt"})
	snap := c.Snapshot()

	require.NoError(t, WriteSnapshotFile(path, snap))
	data, err := os.ReadFile(path)
	require.NoError(t, err)

	var got Snapshot
	require.NoError(t, json.Unmarshal(data, &got))
	assert.Equal(t, uint64(250), got.Threshold)
	assert.Equal(t, AlgorithmSpaceSaving, got.Algorithm)
	assert.Equal(t, DefaultMaxKeys, got.KeyCapacity)
	assert.Equal(t, uint64(1), got.Cumulative.LargeGetLogs)
	assert.Equal(t, []KeyCount{{Key: "0xa", Count: 1}}, got.Cumulative.Global.Addresses)
}

func TestRunReporterWritesAndStops(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stats.json")
	c := NewCollector(Options{})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		RunReporter(ctx, c, path, 10*time.Millisecond, func() (uint64, time.Duration, uint64) {
			return 100, time.Second, 0
		})
		close(done)
	}()

	require.Eventually(t, func() bool {
		_, err := os.Stat(path)
		return err == nil
	}, time.Second, 10*time.Millisecond)

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("reporter did not stop")
	}

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"latest_block": 100`)
}
