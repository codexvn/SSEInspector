package chain_test

import (
	"net/http"
	"testing"

	"sseinspector/client/src/chain"
)

// 版本头只是协议标记；校验身份仍由同步接口负责。
func TestParseRequest(t *testing.T) {
	trace := "0123456789abcdef0123456789abcdef"
	header := http.Header{}
	header.Set(chain.VersionHeader, chain.Version)
	header.Set(chain.TraceHeader, trace+":2")
	header.Set(chain.HopHeader, "1")
	got, ok := chain.ParseRequest(header)
	if !ok || got.Trace != trace+":2" || got.Hop != 1 {
		t.Fatalf("未识别合法链路: %+v %v", got, ok)
	}
	for _, change := range []func(http.Header){
		func(h http.Header) { h.Set(chain.VersionHeader, "2") },
		func(h http.Header) { h.Add(chain.TraceHeader, trace) },
		func(h http.Header) { h.Set(chain.TraceHeader, trace+":0") },
		func(h http.Header) { h.Set(chain.TraceHeader, trace+":1:2") },
		func(h http.Header) { h.Set(chain.HopHeader, "01") },
		func(h http.Header) { h.Set(chain.HopHeader, "-1") },
	} {
		candidate := header.Clone()
		change(candidate)
		if _, ok := chain.ParseRequest(candidate); ok {
			t.Fatal("不支持的协议或无效标识被接受")
		}
	}
	chain.ClearHeaders(header)
	if len(header) != 0 {
		t.Fatal("内部头未清除")
	}
}
