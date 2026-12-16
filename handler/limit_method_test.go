package handler

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/48Club/service_agent/config"
	"github.com/48Club/service_agent/limit"
	mapset "github.com/deckarep/golang-set/v2"
	"github.com/gin-gonic/gin"
)

const (
	testExceptionHost = "fast.bsc-rpc.com"
	testNormalHost    = "rpc.48.club"
)

// Run with a config.json in this directory (config.init reads it), e.g.
//
//	{"sentry":"http://127.0.0.1:1","exception_limiter":[{"domain":"fast.bsc-rpc.com","x-48-token":"","window":5,"limit":400}],
//	 "max_batch_query":40,"skip_limit_methods":["eth_sendRawTransaction","eth_getTransactionCount"]}
//
// setupLimits gives every test fresh limiter state: global 80 / 5 s + 720 / 60 s,
// one exception host at 400 / 5 s, batch cap 40, and the production skip list.
func setupLimits(t *testing.T) {
	t.Helper()
	limit.Limits = limit.IPBasedRateLimiters{
		limit.NewIPBasedRateLimiter(80, 5*time.Second),
		limit.NewIPBasedRateLimiter(720, time.Minute),
	}
	ex, ok := config.GlobalConfig.ExceptionLimiterMap[testExceptionHost]
	if !ok {
		t.Fatalf("test config.json must declare an exception_limiter for %s", testExceptionHost)
	}
	ex.Limter = limit.IPBasedRateLimiters{limit.NewIPBasedRateLimiter(400, 5*time.Second)}
	config.GlobalConfig.MaxBatchQuery = 40
	config.GlobalConfig.SkipLimitMethods = mapset.NewSet("eth_sendRawTransaction", "eth_getTransactionCount")
	config.GlobalConfig.CDNPlatforms = "X-Test-Client-IP"
}

// countUntil429 sends n requests and returns how many passed before the first 429 (or n).
func countUntil429(n int, send func() int) int {
	for i := 0; i < n; i++ {
		if send() == http.StatusTooManyRequests {
			return i
		}
	}
	return n
}

// testAgent runs the agent behind a real HTTP server (the reverse proxy needs a
// real ResponseWriter) in front of a stub sentry.
type testAgent struct{ url string }

func newTestEngine(t *testing.T) *testAgent {
	t.Helper()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
	}))
	t.Cleanup(backend.Close)
	config.GlobalConfig.Sentry = backend.URL
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.TrustedPlatform = "X-Test-Client-IP"
	r.Use(CheckHeader, SetMaxRequestBodySize, CheckIPMiddleware)
	r.NoRoute(AnyHandler)
	r.NoMethod(AnyHandler)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return &testAgent{url: srv.URL}
}

type result struct{ Code int }

func post(a *testAgent, host, ip, body string) result {
	req, _ := http.NewRequest(http.MethodPost, a.url+"/", strings.NewReader(body))
	req.Host = host
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-Client-IP", ip)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return result{Code: -1}
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return result{Code: resp.StatusCode}
}

func rpc(method string) string {
	params := `[]`
	switch method {
	case "eth_call":
		params = `[{"to":"0x55d398326f99059ff775485246999027b3197955","data":"0x18160ddd"},"latest"]`
	case "eth_sendRawTransaction":
		params = `["0x00"]`
	}
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)
}

func batch(method string, n int) string {
	items := make([]json.RawMessage, n)
	for i := range items {
		items[i] = json.RawMessage(rpc(method))
	}
	b, _ := json.Marshal(items)
	return string(b)
}

// Reads use the global limit on every host, including exception hosts:
// 79 per 5 s (the limiter admits used+count < limit), not the old 400 / 5 s.
func TestReadsUseGlobalLimitEverywhere(t *testing.T) {
	setupLimits(t)
	r := newTestEngine(t)
	for i, host := range []string{testExceptionHost, testNormalHost} {
		ip := fmt.Sprintf("203.0.113.%d", 10+i)
		if got := countUntil429(200, func() int { return post(r, host, ip, rpc("eth_call")).Code }); got != 79 {
			t.Fatalf("eth_call on %s: %d passed before 429, want 79 (global 80/5s)", host, got)
		}
	}
}

// Transaction-only requests are never limited, on any host, and are not
// blocked once the IP has used up its read quota.
func TestTransactionsNeverLimited(t *testing.T) {
	for i, host := range []string{testExceptionHost, testNormalHost} {
		setupLimits(t)
		r := newTestEngine(t)
		ip := fmt.Sprintf("203.0.113.%d", 20+i)
		if reads := countUntil429(200, func() int { return post(r, host, ip, rpc("eth_call")).Code }); reads != 79 {
			t.Fatalf("setup on %s: reads passed %d, want 79", host, reads)
		}
		if got := countUntil429(1000, func() int { return post(r, host, ip, rpc("eth_sendRawTransaction")).Code }); got != 1000 {
			t.Fatalf("eth_sendRawTransaction on %s after reads exhausted quota: blocked after %d, want never", host, got)
		}
		// a large all-transaction batch is not limited either
		if c := post(r, host, ip, batch("eth_sendRawTransaction", 500)).Code; c != http.StatusOK {
			t.Fatalf("500-tx batch on %s: got %d, want 200", host, c)
		}
		// reads are still blocked for this IP
		if c := post(r, host, ip, rpc("eth_call")).Code; c != http.StatusTooManyRequests {
			t.Fatalf("eth_call on %s after quota: got %d, want 429", host, c)
		}
	}
}

// Read batches obey max_batch_query on every host; transactions inside a mixed
// batch are not counted.
func TestReadBatchCapEverywhere(t *testing.T) {
	for i, host := range []string{testExceptionHost, testNormalHost} {
		setupLimits(t)
		r := newTestEngine(t)
		if c := post(r, host, fmt.Sprintf("203.0.113.%d", 30+i), batch("eth_call", 41)).Code; c != http.StatusTooManyRequests {
			t.Fatalf("41-call read batch on %s: got %d, want 429", host, c)
		}
		if c := post(r, host, fmt.Sprintf("203.0.113.%d", 40+i), batch("eth_call", 40)).Code; c != http.StatusOK {
			t.Fatalf("40-call read batch on %s: got %d, want 200", host, c)
		}
		// 40 reads + 60 transactions: only the 40 reads count
		mixed := strings.TrimSuffix(batch("eth_call", 40), "]") + "," + strings.TrimPrefix(batch("eth_sendRawTransaction", 60), "[")
		if c := post(r, host, fmt.Sprintf("203.0.113.%d", 50+i), mixed).Code; c != http.StatusOK {
			t.Fatalf("40 reads + 60 tx batch on %s: got %d, want 200", host, c)
		}
	}
}
