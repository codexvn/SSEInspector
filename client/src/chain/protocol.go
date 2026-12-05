// Package chain 定义客户端之间交换的链路版本和标识，不承担身份认证。
package chain

import (
	"net/http"
	"strconv"
	"strings"
)

const (
	VersionHeader = "X-Ssei-Protocol"
	TraceHeader   = "X-Ssei-Trace"
	HopHeader     = "X-Ssei-Hop"
	NodeHeader    = "X-Ssei-Node"
	Version       = "1"
	ClientNode    = "client"
	ServerNode    = "server"
)

// Request 包含一次业务请求携带的链路身份和发送方的段序号。
type Request struct {
	Trace string
	Hop   int
}

// ParseRequest 只接受明确支持的协议及单值头；非法标识不能被用作记录关联。
func ParseRequest(header http.Header) (Request, bool) {
	version, trace, hop := header.Values(VersionHeader), header.Values(TraceHeader), header.Values(HopHeader)
	if len(version) != 1 || version[0] != Version || len(trace) != 1 || !ValidTrace(trace[0]) || len(hop) != 1 {
		return Request{}, false
	}
	// 服务端用 JavaScript 数字处理段序号，必须保证两端整数表达一致。
	index, err := strconv.ParseInt(hop[0], 10, 54)
	if err != nil || index < 0 || strconv.FormatInt(index, 10) != hop[0] {
		return Request{}, false
	}
	return Request{Trace: trace[0], Hop: int(index)}, true
}

// ValidTrace 检查随机链路 ID；WebSocket 轮次以冒号与正整数后缀区分。
func ValidTrace(trace string) bool {
	id, sequence, hasSequence := strings.Cut(trace, ":")
	if len(id) != 32 {
		return false
	}
	for _, char := range id {
		if !(char >= '0' && char <= '9' || char >= 'a' && char <= 'f') {
			return false
		}
	}
	if hasSequence {
		if len(sequence) == 0 || sequence[0] < '1' || sequence[0] > '9' {
			return false
		}
		for _, char := range sequence[1:] {
			if char < '0' || char > '9' {
				return false
			}
		}
	}
	return true
}

// ClearHeaders 移除链路私有头，避免业务响应或普通请求携带旧状态。
func ClearHeaders(header http.Header) {
	for _, name := range []string{VersionHeader, TraceHeader, HopHeader, NodeHeader} {
		header.Del(name)
	}
}
