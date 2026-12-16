package handler

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/48Club/service_agent/config"
	"github.com/48Club/service_agent/limit"
	"github.com/48Club/service_agent/tools"
	"github.com/48Club/service_agent/types"
	mapset "github.com/deckarep/golang-set/v2"
	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
)

var (
	normalRequestStatus = mapset.NewSet(http.StatusOK, http.StatusNoContent, http.StatusTooManyRequests, http.StatusUnprocessableEntity)
)

func CustomLoggerMiddleware(c *gin.Context) {
	defer func() {
		statusCode := c.Writer.Status()
		if normalRequestStatus.ContainsOne(statusCode) {
			return
		}

		if c.IsWebsocket() && statusCode == http.StatusBadRequest {
			return
		}

		gin.LoggerWithConfig(gin.LoggerConfig{Formatter: func(param gin.LogFormatterParams) string {
			var statusColor, methodColor, resetColor string
			if param.IsOutputColor() {
				statusColor = param.StatusCodeColor()
				methodColor = param.MethodColor()
				resetColor = param.ResetColor()
			}

			if param.Latency > time.Minute {
				param.Latency = param.Latency.Truncate(time.Second)
			}
			return fmt.Sprintf("[GIN] %v | %s(%s%3d%s) | %13v | %15s |%s %-7s %s %#v\n%s",
				param.TimeStamp.Format("2006/01/02 15:04:05"),
				param.Request.Host,
				statusColor, param.StatusCode, resetColor,
				param.Latency,
				param.ClientIP,
				methodColor, param.Method, resetColor,
				param.Path,
				param.ErrorMessage,
			)
		}})(c)
	}()
	c.Next()
}

func CheckHeader(c *gin.Context) {
	if exceptionLimiter, ok := config.GlobalConfig.ExceptionLimiterMap[c.Request.Host]; ok {
		if c.GetHeader("X-48-Token") != exceptionLimiter.XToken {
			c.AbortWithStatus(http.StatusForbidden)
			return
		}
	}
}

func CustomRecoveryMiddleware(c *gin.Context) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("Recovered from panic: %v, req len: %d, resp len: %d, from: %s, resp code: %d", r, c.Request.ContentLength, c.Writer.Size(), c.GetString("ip"), c.Writer.Status())
		}
	}()
	c.Next()
}

const (
	MaxRequestBodySize  = 1 << 20 / 2 // 0.5 MB
	MaxResponseBodySize = 100 << 20   // 100 MB
)

func SetMaxRequestBodySize(c *gin.Context) {
	if c.Request.ContentLength > MaxRequestBodySize { // header check
		c.String(http.StatusRequestEntityTooLarge, "Request body too large")
		c.Abort()
		return
	}
	limitedReader := io.LimitReader(c.Request.Body, MaxRequestBodySize)
	body, err := io.ReadAll(limitedReader)
	if err != nil { // read error (size is bigger than MaxRequestBodySize)
		c.String(http.StatusRequestEntityTooLarge, "Request body too large")
		c.Abort()
		return
	}

	if len(body) > MaxRequestBodySize {
		c.String(http.StatusRequestEntityTooLarge, "Request body too large")
		c.Abort()
		return
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(body))
}

func CheckIPMiddleware(c *gin.Context) {
	userIP, fromCDN := tools.CheckGinIP(c)
	if !fromCDN && config.GlobalConfig.CDNPlatforms == "" {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}

	c.Set("ip", userIP)

	if c.IsWebsocket() && c.Request.Method == http.MethodGet {
		return
	}

	var limitHeader = types.LimitResponse{}
	tooManyRequests, _ := LimitMiddleware(userIP, true, 1, &limitHeader, c.Request.Host)

	limitHeader.AddHeader(c)

	c.Header("X-Powered-By", "https://x.com/48club_official")
	c.Request.Header.Set("X-Forwarded-For", userIP)

	if tooManyRequests {
		c.AbortWithStatus(http.StatusTooManyRequests)
		return
	}
}

func LimitMiddleware(ip string, pass bool, count int, res *types.LimitResponse, hostname string) (bool, func(string)) {
	if exceptionLimiter, ok := config.GlobalConfig.ExceptionLimiterMap[hostname]; ok {
		return exceptionLimiter.Limter.Allow(ip, pass, count, res), exceptionLimiter.Limter.AllowPassCheck
	}
	return limit.Limits.Allow(ip, pass, count, res), limit.Limits.AllowPassCheck
}

func AnyHandler(c *gin.Context) {
	if !tools.IsRpc(c.Request.Host, config.GlobalConfig.Domains) {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}

	var body = []byte{}
	if c.Request.ContentLength != 0 {
		body, _ = io.ReadAll(c.Request.Body)
		defer c.Request.Body.Close()
	}

	switch c.Request.Method {
	case http.MethodHead, http.MethodOptions:
		// Header requests, check rpc status
		c.AbortWithStatus(tools.GetRpcStatus())
	case http.MethodPost:
		rpcHandler(c, body)
	case http.MethodGet:
		if c.Request.URL.Path == "/ws/" && c.IsWebsocket() {
			handleWebSocket(c, fmt.Sprintf("ws://%s", strings.Split(config.GlobalConfig.Sentry, "://")[1]))
		}
		fallthrough
	default:
		proxyHandler(c, body, config.GlobalConfig.Sentry)
	}
}

func addLimitBatchReq(ip string, reqCount int, h string) bool {
	if _, ok := config.GlobalConfig.ExceptionLimiterMap[h]; !ok && reqCount > config.GlobalConfig.MaxBatchQuery {
		return true
	}
	b, _ := LimitMiddleware(ip, false, reqCount, nil, h)
	return b
}

func rpcHandler(c *gin.Context, body []byte) {
	resp, buildRespByAgent, batchCount, skipLimit := tools.DecodeRequestBody(c.Request.Host, body)
	if !skipLimit {
		// 统计限速
		if batchCount > 0 {
			// 统计批量请求中非 eth_sendRawTransaction 的请求数量
			if addLimitBatchReq(c.GetString("ip"), batchCount, c.Request.Host) {
				c.AbortWithStatus(http.StatusTooManyRequests)
				return
			}
		}
	}
	if buildRespByAgent {
		c.JSON(http.StatusOK, resp)
		return
	}

	proxyHandler(c, body, config.GlobalConfig.Sentry)
}

func proxyHandler(c *gin.Context, body []byte, toHost string) {
	if c.IsWebsocket() {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}

	target, _ := url.Parse(toHost)
	proxy := &httputil.ReverseProxy{
		Transport: httpTransport,
		Rewrite: func(r *httputil.ProxyRequest) {
			req := r.Out
			req.URL = target
			req.Host = c.Request.Host
			req.URL.Path = c.Request.URL.Path
			req.URL.RawQuery = c.Request.URL.RawQuery

			req.Header = http.Header{}
			for k, v := range r.In.Header {
				if strings.HasPrefix(strings.ToLower(k), "cf-") {
					continue
				}
				req.Header[k] = v
			}

			if target.Scheme == "https" {
				req.Header.Set("X-Forwarded-Proto", "https")
			} else {
				req.Header.Set("X-Forwarded-Proto", "http")
			}

			if c.Request.Method == http.MethodPost && isTextPlain(c.Request.Header.Get("Content-Type")) {
				// 浏览器简单请求：text/plain 的 JSON-RPC 以 application/json 交给 geth（geth 只认 JSON 类型，否则 415）
				req.Header.Set("Content-Type", "application/json")
			}

			req.ContentLength = int64(len(body))
			req.Body = io.NopCloser(bytes.NewReader(body))
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Body = http.MaxBytesReader(nil, resp.Body, MaxResponseBodySize)
			resp.Header.Del("Access-Control-Allow-Origin")
			if resp.ContentLength <= 0 {
				resp.Header.Del("Content-Length")
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			c.AbortWithStatus(http.StatusBadGateway)
		},
	}

	proxy.ServeHTTP(c.Writer, c.Request)
}

var (
	httpTransport = http.DefaultTransport.(*http.Transport)
)

func init() {
	httpTransport.DisableCompression = true
	httpTransport.DisableKeepAlives = false
	httpTransport.MaxIdleConns = 120
	httpTransport.IdleConnTimeout = 65 * time.Second
}

// CORSConfig 是入口的 CORS 设置（main.go 使用；单独导出便于测试）。
//
// MaxAge 7200 秒：浏览器对同一页面两小时内最多预检一次（与 comptoir 一致；
// Chromium 上限 2 小时，WebKit 自己截到 10 分钟）。未设置时不回 Max-Age，
// Chromium 默认只缓存 5 秒，几乎每次发 application/json 都要多一次 OPTIONS。
func CORSConfig() cors.Config {
	return cors.Config{
		AllowOrigins: []string{"*"},
		AllowMethods: []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowHeaders: []string{"Accept", "Authorization", "Cache-Control", "Content-Type", "DNT", "If-Modified-Since", "Keep-Alive", "Origin", "User-Agent", "X-Requested-With"},
		MaxAge:       2 * time.Hour,
	}
}

// isTextPlain 报告 Content-Type 的媒体类型是不是 text/plain（忽略 charset 等参数、大小写）。
//
// 浏览器简单请求（2026-12：OKX 想让 App 内网页广播交易省掉 CORS 预检）：
// POST + Content-Type text/plain + 不带自定义头时浏览器不发 OPTIONS，冷连接上少一次往返。
// 浏览器给字符串 body 的默认值就是 text/plain;charset=UTF-8。这类请求的 body 仍是 JSON-RPC，
// 按 JSON-RPC 限速与处理；只有 POST 放宽，其余类型照旧由 geth 回 415。与 comptoir 的做法一致。
func isTextPlain(ct string) bool {
	if ct == "" {
		return false
	}
	mt, _, err := mime.ParseMediaType(ct)
	return err == nil && mt == "text/plain"
}
