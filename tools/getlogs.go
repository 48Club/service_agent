package tools

import (
	"context"
	"log"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/48Club/service_agent/config"
	"github.com/ethereum/go-ethereum/ethclient"
)

const (
	latestBlockRefreshInterval = 3 * time.Second
	latestBlockFetchTimeout    = 2 * time.Second
	maxGetLogsStatKeyBytes     = 128
)

var (
	latestBlockMu     sync.RWMutex
	latestBlockHeight uint64
	latestBlockAt     time.Time
	latestBlockErrors uint64
	latestBlockInErr  bool

	latestClientOnce sync.Once
	latestClient     *ethclient.Client
	latestClientErr  error
)

// StartLatestBlockRefresher keeps a cached latest block height fresh. The
// request path only reads the cache, so stats never add RPC latency.
func StartLatestBlockRefresher(ctx context.Context) {
	go func() {
		refreshLatestBlock(ctx)

		ticker := time.NewTicker(latestBlockRefreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				refreshLatestBlock(ctx)
			}
		}
	}()
}

func refreshLatestBlock(parent context.Context) {
	latestClientOnce.Do(func() {
		latestClient, latestClientErr = ethclient.Dial(config.GlobalConfig.Sentry)
	})
	if latestClientErr != nil {
		markLatestBlockError(latestClientErr)
		return
	}

	ctx, cancel := context.WithTimeout(parent, latestBlockFetchTimeout)
	defer cancel()

	height, err := latestClient.BlockNumber(ctx)
	if err != nil {
		markLatestBlockError(err)
		return
	}

	latestBlockMu.Lock()
	latestBlockHeight = height
	latestBlockAt = time.Now()
	wasInErr := latestBlockInErr
	latestBlockInErr = false
	latestBlockMu.Unlock()

	if wasInErr {
		log.Printf("getlogs stats: latest block provider recovered")
	}
}

func markLatestBlockError(err error) {
	latestBlockMu.Lock()
	latestBlockErrors++
	first := !latestBlockInErr
	latestBlockInErr = true
	latestBlockMu.Unlock()

	if first {
		log.Printf("getlogs stats: latest block fetch failed: %v", err)
	}
}

func cachedLatestBlock() (uint64, bool) {
	latestBlockMu.RLock()
	defer latestBlockMu.RUnlock()
	if latestBlockAt.IsZero() {
		return 0, false
	}
	return latestBlockHeight, true
}

// LatestBlockMeta reports the cached height for snapshots.
func LatestBlockMeta() (latestBlock uint64, age time.Duration, errors uint64) {
	latestBlockMu.RLock()
	defer latestBlockMu.RUnlock()
	if !latestBlockAt.IsZero() {
		age = time.Since(latestBlockAt)
	}
	return latestBlockHeight, age, latestBlockErrors
}

// observeGetLogs parses an eth_getLogs request and feeds the collector. It is
// purely advisory: parse failures never affect forwarding.
func observeGetLogs(host string, params []any) {
	collector := config.GlobalConfig.GetLogsWatch.Collector
	if collector == nil {
		return
	}

	if len(params) == 0 {
		collector.RecordGetLogs(host, 0, false, nil, nil)
		return
	}
	filter, ok := params[0].(map[string]any)
	if !ok {
		collector.RecordGetLogs(host, 0, false, nil, nil)
		return
	}

	from, okFrom := resolveBlockParam(filter["fromBlock"], cachedLatestBlock)
	to, okTo := resolveBlockParam(filter["toBlock"], cachedLatestBlock)
	if !okFrom || !okTo {
		collector.RecordGetLogs(host, 0, false, nil, nil)
		return
	}

	var blockRange uint64
	if to > from {
		blockRange = to - from
	}

	collector.RecordGetLogs(host, blockRange, true,
		collectAddressKeys(filter["address"]),
		collectTopicKeys(filter["topics"]),
	)
}

// resolveBlockParam converts a fromBlock/toBlock value to a height. Missing or
// nil values and the latest-ish tags are resolved through latest.
func resolveBlockParam(v any, latest func() (uint64, bool)) (uint64, bool) {
	switch t := v.(type) {
	case nil:
		return latest()
	case string:
		switch t {
		case "latest", "safe", "finalized", "pending":
			return latest()
		case "earliest":
			return 0, true
		}
		return parseHexUint64(t)
	case float64:
		if t >= 0 && t == math.Trunc(t) && t <= math.MaxUint64 {
			return uint64(t), true
		}
		return 0, false
	default:
		return 0, false
	}
}

func parseHexUint64(s string) (uint64, bool) {
	if !strings.HasPrefix(s, "0x") && !strings.HasPrefix(s, "0X") {
		return 0, false
	}
	n, err := strconv.ParseUint(s[2:], 16, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// collectAddressKeys returns one key per requested address. A missing or
// unusable address filter is recorded as "*".
func collectAddressKeys(v any) []string {
	switch t := v.(type) {
	case nil:
		return []string{"*"}
	case string:
		if key := normalizeGetLogsKey(t); key != "" {
			return []string{key}
		}
		return []string{"*"}
	case []any:
		keys := make([]string, 0, len(t))
		for _, item := range t {
			s, ok := item.(string)
			if !ok {
				continue
			}
			if key := normalizeGetLogsKey(s); key != "" {
				keys = append(keys, key)
			}
		}
		if len(keys) == 0 {
			return []string{"*"}
		}
		return dedupeKeys(keys)
	default:
		return []string{"*"}
	}
}

// collectTopicKeys flattens topics across all positions, including OR lists,
// ignoring null wildcards. Duplicate values within one request count once.
func collectTopicKeys(v any) []string {
	switch t := v.(type) {
	case nil:
		return nil
	case string:
		if key := normalizeGetLogsKey(t); key != "" {
			return []string{key}
		}
		return nil
	case []any:
		keys := make([]string, 0, len(t))
		for _, item := range t {
			switch x := item.(type) {
			case nil:
				// wildcard position
			case string:
				if key := normalizeGetLogsKey(x); key != "" {
					keys = append(keys, key)
				}
			case []any:
				for _, sub := range x {
					s, ok := sub.(string)
					if !ok {
						continue
					}
					if key := normalizeGetLogsKey(s); key != "" {
						keys = append(keys, key)
					}
				}
			}
		}
		return dedupeKeys(keys)
	default:
		return nil
	}
}

func normalizeGetLogsKey(s string) string {
	if len(s) > maxGetLogsStatKeyBytes {
		return ""
	}
	return strings.ToLower(s)
}

func dedupeKeys(keys []string) []string {
	if len(keys) < 2 {
		return keys
	}
	seen := make(map[string]struct{}, len(keys))
	out := keys[:0]
	for _, key := range keys {
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	return out
}
