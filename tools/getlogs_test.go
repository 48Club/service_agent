package tools

import (
	"testing"
	"time"

	"github.com/48Club/service_agent/config"
	"github.com/48Club/service_agent/stats"
	"github.com/stretchr/testify/assert"
)

func withTestCollector(t *testing.T) *stats.Collector {
	t.Helper()
	c := stats.NewCollector(stats.Options{Threshold: 250, TopN: 20, MaxKeys: 1000})
	old := config.GlobalConfig.GetLogsWatch.Collector
	config.GlobalConfig.GetLogsWatch.Collector = c
	t.Cleanup(func() {
		config.GlobalConfig.GetLogsWatch.Collector = old
	})
	return c
}

func setLatestBlockForTest(t *testing.T, height uint64) {
	t.Helper()
	latestBlockMu.Lock()
	latestBlockHeight = height
	latestBlockAt = time.Now()
	latestBlockMu.Unlock()
	t.Cleanup(func() {
		latestBlockMu.Lock()
		latestBlockHeight = 0
		latestBlockAt = time.Time{}
		latestBlockMu.Unlock()
	})
}

func TestResolveBlockParam(t *testing.T) {
	latest := func() (uint64, bool) { return 1000, true }

	tests := []struct {
		name  string
		input any
		want  uint64
		ok    bool
	}{
		{"hex", "0x10", 16, true},
		{"earliest", "earliest", 0, true},
		{"latest", "latest", 1000, true},
		{"safe", "safe", 1000, true},
		{"nil defaults to latest", nil, 1000, true},
		{"json number", float64(48), 48, true},
		{"bad hex", "0xzz", 0, false},
		{"unknown tag", "latest2", 0, false},
		{"eip1898 object unsupported", map[string]any{"blockNumber": "0x1"}, 0, false},
		{"fractional number", 1.5, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := resolveBlockParam(tt.input, latest)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCollectGetLogsKeys(t *testing.T) {
	assert.Equal(t, []string{"*"}, collectAddressKeys(nil))
	assert.Equal(t, []string{"0xaaa", "0xbbb"}, collectAddressKeys([]any{"0xAAA", "0xaaa", "0xBBB"}))
	assert.Equal(t, []string{"*"}, collectAddressKeys([]any{}))
	assert.Nil(t, collectTopicKeys(nil))
	assert.Equal(t, []string{"0xt1", "0xt2"}, collectTopicKeys([]any{"0xT1", nil, []any{"0xT2", "0xT1"}}))
}

func TestDecodeRequestBodyObservesGetLogs(t *testing.T) {
	c := withTestCollector(t)
	setLatestBlockForTest(t, 10000)

	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x1","toBlock":"latest","address":["0xAAA","0xbbb"],"topics":[["0xT1","0xT2"],null,"0xT1"]}]}`)
	resp, buildRespByAgent, batchCount, skipLimit := DecodeRequestBody("rpc.48.club", body)

	assert.Nil(t, resp)
	assert.False(t, buildRespByAgent)
	assert.Equal(t, 1, batchCount)
	assert.False(t, skipLimit)

	snap := c.Snapshot()
	assert.Equal(t, uint64(1), snap.Window.TotalGetLogs)
	assert.Equal(t, uint64(1), snap.Window.LargeGetLogs)
	assert.Equal(t, []stats.KeyCount{{Key: "0xaaa", Count: 1}, {Key: "0xbbb", Count: 1}}, snap.Window.Global.Addresses)
	assert.Equal(t, []stats.KeyCount{{Key: "0xt1", Count: 1}, {Key: "0xt2", Count: 1}}, snap.Window.Global.Topics)
	assert.Equal(t, []stats.KeyCount{{Key: "0xaaa", Count: 1}, {Key: "0xbbb", Count: 1}}, snap.Window.Hosts["rpc.48.club"].Addresses)
	assert.Equal(t, uint64(1), snap.Window.Hosts["rpc.48.club"].LargeGetLogs)
}

func TestDecodeRequestBodyObservesGetLogsBatch(t *testing.T) {
	c := withTestCollector(t)

	body := []byte(`[{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x0","toBlock":"0x100"}]},{"jsonrpc":"2.0","id":2,"method":"eth_getLogs","params":[{"fromBlock":"0x0","toBlock":"0xfa"}]}]`)
	_, _, _, _ = DecodeRequestBody("0.48.club", body)

	snap := c.Snapshot()
	assert.Equal(t, uint64(2), snap.Window.TotalGetLogs)
	assert.Equal(t, uint64(1), snap.Window.LargeGetLogs)
	assert.Equal(t, []stats.KeyCount{{Key: "*", Count: 1}}, snap.Window.Global.Addresses)
	assert.Equal(t, []stats.KeyCount{{Key: "*", Count: 1}}, snap.Window.Hosts["0.48.club"].Addresses)
	assert.Equal(t, uint64(1), snap.Window.Hosts["0.48.club"].LargeGetLogs)
}

func TestDecodeRequestBodyObservesGetLogsParseError(t *testing.T) {
	c := withTestCollector(t)

	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[]}`)
	_, _, _, _ = DecodeRequestBody("rpc.48.club", body)

	snap := c.Snapshot()
	assert.Equal(t, uint64(1), snap.Window.TotalGetLogs)
	assert.Equal(t, uint64(0), snap.Window.LargeGetLogs)
	assert.Equal(t, uint64(1), snap.ParseErrors)
}
