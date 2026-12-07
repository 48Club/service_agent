package handler

import (
	"bytes"
	"fmt"
	"io"
	"log"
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

	c.Header("X-Powered-By", "https://x.com/48club_official")
	c.Request.Header.Set("X-Forwarded-For", userIP)

	// 例外 Host（fast / privacy）上的 JSON-RPC POST 不在这里预检：
	// 用哪套额度要看请求里的方法，交给 rpcHandler 的 chargeRequest 决定。
	if isExceptionHost(c.Request.Host) && c.Request.Method == http.MethodPost {
		return
	}

	var limitHeader = types.LimitResponse{}
	tooManyRequests, _ := LimitMiddleware(userIP, true, 1, &limitHeader, c.Request.Host)

	limitHeader.AddHeader(c)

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

func isExceptionHost(host string) bool {
	_, ok := config.GlobalConfig.ExceptionLimiterMap[host]
	return ok
}

// chargeRequest 按请求里的方法扣限速额度，返回 true 表示应回 429。
//
//   - 全是 skip_limit_methods（发交易类）的请求：普通 Host 不计数（与以前相同）；
//     例外 Host（exception_limiter，如 fast / privacy）按条数扣该 Host 的例外额度——
//     这是例外 Host 唯一被放宽的地方。
//   - 含其它方法（读请求）的请求：不论 Host，都按非交易方法的条数扣全局额度
//     （80 / 5 s + 720 / 60 s），batch 超过 max_batch_query 直接拒。
//     以前例外 Host 上的读请求也走例外额度、不受 batch 上限，被用来绕开普通限速。
//
// batchCount 的含义见 tools.DecodeRequestBody。res 非空时填入实际使用的额度。
func chargeRequest(ip, host string, batchCount int, skipLimit bool, res *types.LimitResponse) bool {
	if skipLimit {
		if ex, ok := config.GlobalConfig.ExceptionLimiterMap[host]; ok {
			return ex.Limter.Allow(ip, false, batchCount, res)
		}
		return false
	}
	if batchCount <= 0 {
		return false
	}
	if batchCount > config.GlobalConfig.MaxBatchQuery {
		return true
	}
	return limit.Limits.Allow(ip, false, batchCount, res)
}

func rpcHandler(c *gin.Context, body []byte) {
	resp, buildRespByAgent, batchCount, skipLimit := tools.DecodeRequestBody(c.Request.Host, body)
	var limitHeader *types.LimitResponse
	if isExceptionHost(c.Request.Host) {
		// CheckIPMiddleware 对例外 Host 的 POST 没有预检、也没写限速头，这里补上
		limitHeader = &types.LimitResponse{}
	}
	tooMany := chargeRequest(c.GetString("ip"), c.Request.Host, batchCount, skipLimit, limitHeader)
	if limitHeader != nil {
		limitHeader.AddHeader(c)
	}
	if tooMany {
		c.AbortWithStatus(http.StatusTooManyRequests)
		return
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
