package handler

import (
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/48Club/service_agent/config"
	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
)

// Needs a config.json in this directory (config.init reads it), e.g.
//
//	{"sentry":"http://127.0.0.1:1","max_batch_query":40,"skip_limit_methods":["eth_sendRawTransaction","eth_getTransactionCount"]}

// gethLikeSentry answers like geth's rpc/http.go: 415 unless the media type is a
// JSON one. It records the Content-Type it saw.
func gethLikeSentry(t *testing.T, seen *string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*seen = r.Header.Get("Content-Type")
		mt, _, _ := mime.ParseMediaType(*seen)
		switch mt {
		case "application/json", "application/json-rpc", "application/jsonrequest":
		default:
			http.Error(w, "invalid content type, only application/json is supported", http.StatusUnsupportedMediaType)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x38"}` + "\n"))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func newSimpleRequestAgent(t *testing.T, sentry string) string {
	t.Helper()
	config.GlobalConfig.Sentry = sentry
	config.GlobalConfig.CDNPlatforms = "X-Test-Client-IP"
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.TrustedPlatform = "X-Test-Client-IP"
	r.Use(cors.New(CORSConfig()), CheckHeader, SetMaxRequestBodySize, CheckIPMiddleware)
	r.NoRoute(AnyHandler)
	r.NoMethod(AnyHandler)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv.URL
}

func doReq(t *testing.T, method, url, ct string, hdr map[string]string, body string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url+"/", strings.NewReader(body))
	req.Host = "rpc.48.club"
	req.Header.Set("X-Test-Client-IP", "198.51.100.7")
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

const chainID = `{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}`

// A browser simple request (POST, text/plain, no custom headers) is served and
// reaches the sentry as application/json.
func TestTextPlainPostIsForwardedAsJSON(t *testing.T) {
	var seen string
	agent := newSimpleRequestAgent(t, gethLikeSentry(t, &seen))
	for _, ct := range []string{"text/plain;charset=UTF-8", "text/plain", "TEXT/PLAIN; charset=utf-8"} {
		resp, body := doReq(t, http.MethodPost, agent, ct, map[string]string{"Origin": "https://x.example"}, chainID)
		if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"0x38"`) {
			t.Fatalf("%q: got %d %q, want 200 with result", ct, resp.StatusCode, body)
		}
		if seen != "application/json" {
			t.Fatalf("%q: sentry saw Content-Type %q, want application/json", ct, seen)
		}
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
			t.Fatalf("%q: Access-Control-Allow-Origin %q, want *", ct, got)
		}
	}
}

// Other content types are passed through unchanged (geth keeps answering 415),
// and application/json is untouched.
func TestOtherContentTypesUnchanged(t *testing.T) {
	var seen string
	agent := newSimpleRequestAgent(t, gethLikeSentry(t, &seen))
	if resp, _ := doReq(t, http.MethodPost, agent, "application/x-www-form-urlencoded", nil, chainID); resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("form-urlencoded: got %d, want 415 from sentry", resp.StatusCode)
	}
	if seen != "application/x-www-form-urlencoded" {
		t.Fatalf("form-urlencoded: sentry saw %q, want it unchanged", seen)
	}
	// only POST is relaxed: a text/plain GET with a body reaches geth unchanged (415)
	if resp, _ := doReq(t, http.MethodGet, agent, "text/plain", map[string]string{"Origin": "https://x.example"}, chainID); resp.StatusCode != http.StatusUnsupportedMediaType || resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("text/plain GET: got %d ACAO %q, want 415 with ACAO *", resp.StatusCode, resp.Header.Get("Access-Control-Allow-Origin"))
	}
	if resp, _ := doReq(t, http.MethodPost, agent, "application/json; charset=utf-8", nil, chainID); resp.StatusCode != http.StatusOK || seen != "application/json; charset=utf-8" {
		t.Fatalf("application/json: got %d, sentry saw %q", resp.StatusCode, seen)
	}
}

// Preflight answers carry a 2-hour Max-Age.
func TestPreflightMaxAge(t *testing.T) {
	var seen string
	agent := newSimpleRequestAgent(t, gethLikeSentry(t, &seen))
	resp, _ := doReq(t, http.MethodOptions, agent, "", map[string]string{
		"Origin":                         "https://x.example",
		"Access-Control-Request-Method":  "POST",
		"Access-Control-Request-Headers": "content-type",
	}, "")
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("preflight status %d, want 204", resp.StatusCode)
	}
	if got := resp.Header.Get("Access-Control-Max-Age"); got != "7200" {
		t.Fatalf("Access-Control-Max-Age %q, want 7200", got)
	}
}
