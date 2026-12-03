package routing_test

import (
	"bytes"
	"testing"

	"sseinspector/client/src/routing"
)

// 模型替换只改变目标字符串，避免重序列化改变正文中的数字、空格或未知字段。
func TestRewriteModelPreservesOtherBytes(t *testing.T) {
	original := []byte("{ \"x\":123456789012345678901234567890, \"nested\":{\"model\":\"untouched\"}, \"model\" : \"client\", \"z\":[1,  2] }")
	model, result, err := routing.RewriteModel(original, "upstream/model")
	if err != nil || model != "client" {
		t.Fatalf("识别模型失败: %q, %v", model, err)
	}
	expected := bytes.Replace(original, []byte(`"model" : "client"`), []byte(`"model" : "upstream/model"`), 1)
	if !bytes.Equal(result, expected) {
		t.Fatalf("模型替换改变了其他字段: %s", result)
	}
	_, unchanged, err := routing.RewriteModel(original, "")
	if err != nil || !bytes.Equal(unchanged, original) {
		t.Fatalf("无替换时正文发生变化: %v", err)
	}
}

func TestRewriteModelRejectsAmbiguousInput(t *testing.T) {
	for _, body := range []string{`{"model":"x","model":"y"}`, `{"model":null}`, `{"model":""}`, `{"input":[]}`, `[]`, `{"model":"x"} {}`} {
		if _, _, err := routing.RewriteModel([]byte(body), "other"); err == nil {
			t.Fatalf("不应接受正文: %s", body)
		}
	}
}
