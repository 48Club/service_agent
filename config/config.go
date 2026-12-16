package config

import (
	"encoding/json"
	"os"
	"time"

	"github.com/48Club/service_agent/limit"
	"github.com/48Club/service_agent/stats"
	mapset "github.com/deckarep/golang-set/v2"
)

type Config struct {
	Sentry                 string                       `json:"sentry"` // 哨兵节点
	CDNPlatforms           string                       `json:"cdn_platforms"`
	DomainsHelper          []string                     `json:"domains"` // 域名列表
	Domains                mapset.Set[string]           `json:"-"`       // 域名列表, 用于快速查找
	ExceptionLimiter       []exceptionLimiter           `json:"exception_limiter"`
	ExceptionLimiterMap    map[string]*exceptionLimiter `json:"-"` // 异常限制器, 用于快速查找
	SkipLimitMethodsHelper []string                     `json:"skip_limit_methods"`
	SkipLimitMethods       mapset.Set[string]           `json:"-"` // 跳过限制的方法, 用于快速查找
	MaxBatchQuery          int                          `json:"max_batch_query"`
	GetLogsWatch           GetLogsWatchConfig           `json:"get_logs_watch"`
}

// GetLogsWatchConfig controls the eth_getLogs range statistics collector.
// It is disabled unless Enabled is true.
type GetLogsWatchConfig struct {
	Enabled   bool             `json:"enabled"`
	File      string           `json:"file"`
	Interval  int              `json:"interval"`  // seconds between snapshots
	Threshold uint64           `json:"threshold"` // minimum block range (exclusive)
	TopN      int              `json:"top_n"`
	MaxKeys   int              `json:"max_keys"` // capacity of each heavy-hitter list
	Collector *stats.Collector `json:"-"`
}

// exceptionLimiter 是按 Host 的例外项。自 2026-12 起限速不再看 Host（发交易不限频、
// 其它方法走全局额度，见 handler.chargeRequest），Window / Limit 仍可解析但不再生效；
// 只有 XToken（x-48-token）仍被 handler.CheckHeader 校验。
type exceptionLimiter struct {
	Domain string                    `json:"domain"`
	Window time.Duration             `json:"window"`
	Limit  int                       `json:"limit"`
	XToken string                    `json:"x-48-token"`
	Limter limit.IPBasedRateLimiters `json:"-"`
}

var GlobalConfig = Config{}

func init() {
	file, err := os.ReadFile("config.json")
	if err != nil {
		panic(err)
	}

	err = json.Unmarshal(file, &GlobalConfig)
	if err != nil {
		panic(err)
	}

	GlobalConfig.ExceptionLimiterMap = map[string]*exceptionLimiter{}
	for _, exception := range GlobalConfig.ExceptionLimiter {
		exception.Limter = limit.IPBasedRateLimiters{limit.NewIPBasedRateLimiter(exception.Limit, exception.Window*time.Second)}
		GlobalConfig.ExceptionLimiterMap[exception.Domain] = &exception
	}

	GlobalConfig.Domains = mapset.NewSet(GlobalConfig.DomainsHelper...)
	GlobalConfig.SkipLimitMethods = mapset.NewSet(GlobalConfig.SkipLimitMethodsHelper...)

	watch := &GlobalConfig.GetLogsWatch
	if watch.Interval <= 0 {
		watch.Interval = 60
	}
	if watch.Threshold == 0 {
		watch.Threshold = stats.DefaultThreshold
	}
	if watch.TopN <= 0 {
		watch.TopN = stats.DefaultTopN
	}
	if watch.MaxKeys <= 0 {
		watch.MaxKeys = stats.DefaultMaxKeys
	}
	if watch.File == "" {
		watch.File = "getlogs_stats.json"
	}
	if watch.Enabled {
		watch.Collector = stats.NewCollector(stats.Options{
			Threshold: watch.Threshold,
			TopN:      watch.TopN,
			MaxKeys:   watch.MaxKeys,
		})
	}
}
