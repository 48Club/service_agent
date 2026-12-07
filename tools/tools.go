package tools

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/48Club/service_agent/config"
	"github.com/48Club/service_agent/types"
	mapset "github.com/deckarep/golang-set/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/gin-gonic/gin"
)

func GetRpcStatus() int {
	ec, err := ethclient.Dial(config.GlobalConfig.Sentry)
	if err != nil {
		return http.StatusInternalServerError
	}
	defer ec.Close()

	block, err := ec.HeaderByNumber(context.Background(), nil)
	if err != nil {
		return http.StatusInternalServerError
	}
	// 区块不是 20 秒内的, 认为 RPC 不可用
	if time.Since(time.Unix(int64(block.Time), 0)) > 20*time.Second {
		return http.StatusInternalServerError
	}

	return http.StatusNoContent
}

func IsRpc(host string, d mapset.Set[string]) bool {
	// 判断 域名后缀是否包含 .48.club 或 .bsc-rpc.com
	return d.ContainsOne(host) || strings.HasSuffix(host, ".48.club") || strings.HasSuffix(host, ".bsc-rpc.com")
}

func CheckJOSNType(body []byte) byte {
	for _, v := range body {
		if v != 32 {
			return v
		}
	}
	return 0
}

var BadBatchRequest = errors.New("bad batch request")

// buildRespByAgent: 是否需要由 agent 构建响应
// resp: 由 agent 构建的响应
// batchCount: skipLimit 为 false 时是要计入限速的请求条数（batch 里扣掉 skip_limit_methods），
// skipLimit 为 true 时是发交易类请求的条数（单条为 1）
// sikpLimit: 是否跳过限制器
func DecodeRequestBody(host string, body []byte) (resp gin.H, buildRespByAgent bool, batchCount int, skipLimit bool) {
	batchCount = 1
	switch CheckJOSNType(body) {
	case 123: // {
		var web3Req types.Web3ClientRequest
		err := json.Unmarshal(body, &web3Req)
		if err != nil {
			return
		}

		if web3Req.Method == "eth_getLogs" {
			observeGetLogs(host, web3Req.Params)
		}

		// 方法名不合法 (含字母、数字、下划线以外的字符, 或下划线多于一次) 时, 直接由 agent 返回 method not available, 不再转发给后端
		if !isValidMethodName(web3Req.Method) {
			resp, buildRespByAgent = methodNotAvailable(web3Req), true
			return
		}

		if config.GlobalConfig.SkipLimitMethods.ContainsOne(web3Req.Method) {
			skipLimit = true
			return
		}

		var _tmp string
		switch web3Req.Method {
		case "eth_gasPrice":
			_tmp, buildRespByAgent = set1weiGasPrice(host)
		case "eth_call":
			_tmp, buildRespByAgent = decodeEthCall(web3Req.Params)
		}
		if buildRespByAgent {
			resp = buildGethResponse(web3Req, _tmp)
		}
	case 91: // [
		var web3Reqs types.Web3ClientRequests
		err := json.Unmarshal(body, &web3Reqs)
		if err != nil {
			return
		}

		reqCount := len(web3Reqs)
		txCount := 0

		for _, v := range web3Reqs {
			if v.Method == "eth_getLogs" {
				observeGetLogs(host, v.Params)
			}
			if config.GlobalConfig.SkipLimitMethods.ContainsOne(v.Method) {
				txCount++
			}
		}

		if txCount == reqCount {
			skipLimit = true
			batchCount = reqCount // 全是发交易类方法：batchCount 是交易条数（例外 Host 按它扣额度）
			return
		}

		batchCount = reqCount - txCount
	}

	return
}

// isValidMethodName 检查 JSON-RPC 方法名是否仅包含 ASCII 字母、数字和下划线, 且下划线最多出现一次
func isValidMethodName(m string) bool {
	seenUnderscore := false
	for i := 0; i < len(m); i++ {
		c := m[i]
		if c == '_' {
			if seenUnderscore {
				return false
			}
			seenUnderscore = true
			continue
		}
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}

func methodNotAvailable(i types.Web3ClientRequest) gin.H {
	return buildGethResponse(i, gin.H{
		"code":    -32601,
		"message": "the method " + i.Method + " does not exist/is not available",
	})
}

func set1weiGasPrice(h string) (string, bool) {
	if h == "0.48.club" {
		return "0x1", true
	}
	return "", false
}

func buildGethResponse(i types.Web3ClientRequest, result any) gin.H {
	return gin.H{
		"jsonrpc": i.JsonRPC,
		"id":      i.Id,
		"result":  result,
	}
}

// 如果用户请求特定的方法，我们可以直接返回 0x30 作为响应
func decodeEthCall(p []any) (s string, b bool) {
	if len(p) > 2 {
		return
	}
	v, ok := p[0].(map[string]any)
	if !ok {
		return
	}

	if value, ok := v["value"].(string); !ok || hexutil.EncodeBig(big.NewInt(48)) != value {
		return
	}

	if to, ok := v["to"].(string); !ok || common.HexToAddress("0x48") != common.HexToAddress(to) {
		return
	}
	return "0x30", true
}
