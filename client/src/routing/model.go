package routing

import (
	"bytes"
	"encoding/json"
	"errors"
)

// RewriteModel 仅读取顶层 model，改写时保留其余 JSON 字节的原始形式。
// 调用方负责先确认请求的编码、签名和转换策略允许修改正文。
func RewriteModel(body []byte, replacement string) (string, []byte, error) {
	if !json.Valid(body) {
		return "", nil, errors.New("请求正文不是有效 JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	open, err := decoder.Token()
	if err != nil || open != json.Delim('{') {
		return "", nil, errors.New("请求正文必须是 JSON 对象")
	}
	var model string
	var start, end int
	found := false
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return "", nil, errors.New("请求字段无效")
		}
		name, ok := key.(string)
		if !ok {
			return "", nil, errors.New("请求字段名称无效")
		}
		position := int(decoder.InputOffset())
		for position < len(body) && isJSONSpace(body[position]) {
			position++
		}
		if position == len(body) || body[position] != ':' {
			return "", nil, errors.New("请求字段分隔符无效")
		}
		position++
		for position < len(body) && isJSONSpace(body[position]) {
			position++
		}
		var value json.RawMessage
		if err = decoder.Decode(&value); err != nil {
			return "", nil, errors.New("请求字段内容无效")
		}
		if name != "model" {
			continue
		}
		if found {
			return "", nil, errors.New("请求包含重复的模型字段")
		}
		found = true
		if len(value) == 0 || value[0] != '"' || json.Unmarshal(value, &model) != nil || model == "" {
			return "", nil, errors.New("请求模型必须是非空字符串")
		}
		start, end = position, int(decoder.InputOffset())
	}
	if !found {
		return "", nil, errors.New("请求缺少模型字段")
	}
	if replacement == "" || replacement == model {
		return model, body, nil
	}
	encoded, err := json.Marshal(replacement)
	if err != nil {
		return "", nil, errors.New("模型别名无效")
	}
	out := make([]byte, 0, len(body)-end+start+len(encoded))
	out = append(out, body[:start]...)
	out = append(out, encoded...)
	out = append(out, body[end:]...)
	return model, out, nil
}

func isJSONSpace(b byte) bool { return b == ' ' || b == '\t' || b == '\r' || b == '\n' }
