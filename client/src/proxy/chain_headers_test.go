package proxy

import (
	"net/http"
	"testing"

	"sseinspector/client/src/chain"
)

// 上游开关控制是否暴露客户端链路标识头。
func TestWriteChainHeadersRespectsHide(t *testing.T) {
	outgoing := chain.Request{Trace: "0123456789abcdef0123456789abcdef", Hop: 0}
	visible := http.Header{}
	writeChainHeaders(visible, outgoing, false)
	if visible.Get(chain.VersionHeader) != chain.Version || visible.Get(chain.TraceHeader) != outgoing.Trace ||
		visible.Get(chain.HopHeader) != "0" {
		t.Fatal("未隐藏时必须写入完整链路标识")
	}
	hidden := http.Header{}
	hidden.Set("X-Other", "kept")
	writeChainHeaders(hidden, outgoing, true)
	if hidden.Get(chain.VersionHeader) != "" || hidden.Get(chain.TraceHeader) != "" || hidden.Get(chain.HopHeader) != "" {
		t.Fatal("隐藏后不得残留客户端标识头")
	}
	if hidden.Get("X-Other") != "kept" {
		t.Fatal("隐藏开关不能影响其他请求头")
	}
}
