// Package syncclient 将本地队列事件发送到 SSEInspector 的认证接入端。
package syncclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"

	"sseinspector/client/src/queue"
	"sseinspector/client/src/transport"
)

// Sender 使用独立的服务端访问凭据；不会将其写入模型请求头。
type Sender struct {
	Client  *http.Client
	BaseURL string
	Token   string
}

// Receipt 的确认序号只针对指定队列世代和请求。
type Receipt struct {
	Epoch            string `json:"epoch"`
	RequestID        string `json:"request_id"`
	CommittedThrough int64  `json:"committed_through"`
}

// HTTPError 只包含状态码，不保存服务端返回的正文。
type HTTPError struct{ Status int }

func (e *HTTPError) Error() string { return fmt.Sprintf("同步服务返回 HTTP %d", e.Status) }

// Heartbeat 告知服务端客户端仍在运行；不携带事件，也不产生确认序号。
// 服务端不可达时返回错误，由调用方按故障退避处理。
func (s Sender) Heartbeat(ctx context.Context) error {
	base, err := url.Parse(s.BaseURL)
	if err != nil || (base.Scheme != "https" && base.Scheme != "http") || base.Host == "" || base.User != nil ||
		base.RawQuery != "" || base.Fragment != "" || s.Client == nil || s.Token == "" || strings.ContainsAny(s.Token, "\r\n") {
		return errors.New("同步服务配置无效")
	}
	endpoint := base.JoinPath("client-sync", "v1", "heartbeat")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), http.NoBody)
	if err != nil {
		return fmt.Errorf("创建心跳请求失败: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.Token)
	req.Header.Set("Accept-Encoding", "identity")
	client := *s.Client
	// 同步凭据只发往配置的服务端，不跟随重定向。
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("连接同步服务失败: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return &HTTPError{Status: response.StatusCode}
	}
	return nil
}

type manifest struct {
	Version       int    `json:"version"`
	Epoch         string `json:"epoch"`
	RequestID     string `json:"request_id"`
	Sequence      int64  `json:"sequence"`
	EventID       string `json:"event_id"`
	Kind          string `json:"kind"`
	MetadataJSON  string `json:"metadata_json"`
	PayloadSHA256 string `json:"payload_sha256"`
	PayloadPart   string `json:"payload_part"`
}

// Send 使用流式 multipart 上传一个事件；TLS 由配置的 scheme 决定，成功返回前不修改本地队列。
func (s Sender) Send(ctx context.Context, epoch string, event queue.Event) (Receipt, error) {
	base, err := url.Parse(s.BaseURL)
	if err != nil || (base.Scheme != "https" && base.Scheme != "http") || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return Receipt{}, errors.New("同步服务地址必须是没有凭据和查询参数的 HTTP 或 HTTPS 地址")
	}
	if s.Client == nil || s.Token == "" || strings.ContainsAny(s.Token, "\r\n") ||
		epoch == "" || event.RequestID == "" || event.EventID == "" || event.Sequence < 0 ||
		!json.Valid([]byte(event.Metadata)) || !strings.HasPrefix(strings.TrimSpace(event.Metadata), "{") {
		return Receipt{}, errors.New("同步服务配置或事件无效")
	}
	// 服务可能通过反向代理挂载在路径前缀下，保留用户配置的接入路径。
	endpoint := base.JoinPath("client-sync", "v1", "events:batch")
	reader, writer := io.Pipe()
	encoder, err := transport.NewEncoder(writer, transport.Zstd)
	if err != nil {
		_ = reader.Close()
		_ = writer.CloseWithError(err)
		return Receipt{}, err
	}
	multipartWriter := multipart.NewWriter(encoder)
	done := make(chan error, 1)
	go func() {
		err := writeMultipart(multipartWriter, epoch, event)
		if err == nil {
			err = multipartWriter.Close()
		}
		if closeErr := encoder.Close(); err == nil {
			err = closeErr
		}
		_ = writer.CloseWithError(err)
		done <- err
	}()
	defer reader.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), reader)
	if err != nil {
		return Receipt{}, fmt.Errorf("创建同步请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "multipart/mixed; boundary="+multipartWriter.Boundary())
	req.Header.Set("Content-Encoding", "zstd")
	req.Header.Set("Authorization", "Bearer "+s.Token)
	req.Header.Set("Accept-Encoding", "identity")
	client := *s.Client
	// 同步凭据只发往配置的服务端，不跟随重定向。
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(req)
	if err != nil {
		return Receipt{}, fmt.Errorf("连接同步服务失败: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return Receipt{}, &HTTPError{Status: response.StatusCode}
	}
	// 合法确认只能在服务端接收完整请求后返回；提前响应时解除写入阻塞。
	_ = reader.Close()
	if err = <-done; err != nil {
		return Receipt{}, fmt.Errorf("发送同步事件失败: %w", err)
	}
	var body struct {
		Receipts []Receipt `json:"receipts"`
	}
	decoder := json.NewDecoder(response.Body)
	if err = decoder.Decode(&body); err != nil {
		return Receipt{}, errors.New("同步确认格式无效")
	}
	var trailing any
	if err = decoder.Decode(&trailing); err != io.EOF {
		return Receipt{}, errors.New("同步确认包含多余内容")
	}
	if len(body.Receipts) != 1 || body.Receipts[0].Epoch != epoch ||
		body.Receipts[0].RequestID != event.RequestID || body.Receipts[0].CommittedThrough < -1 {
		return Receipt{}, errors.New("同步确认身份或序号无效")
	}
	return body.Receipts[0], nil
}

func writeMultipart(w *multipart.Writer, epoch string, event queue.Event) error {
	head := textproto.MIMEHeader{}
	head.Set("Content-Type", "application/json")
	head.Set("Content-ID", "manifest")
	part, err := w.CreatePart(head)
	if err != nil {
		return err
	}
	if err = json.NewEncoder(part).Encode(manifest{
		Version: 1, Epoch: epoch, RequestID: event.RequestID, Sequence: event.Sequence,
		EventID: event.EventID, Kind: event.Kind, MetadataJSON: event.Metadata,
		PayloadSHA256: event.SHA256, PayloadPart: "payload",
	}); err != nil {
		return err
	}
	head = textproto.MIMEHeader{}
	head.Set("Content-Type", "application/octet-stream")
	head.Set("Content-ID", "payload")
	part, err = w.CreatePart(head)
	if err != nil {
		return err
	}
	_, err = part.Write(event.Payload)
	return err
}
