package gotify

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// maxResponseBodySize 限制读取的错误响应体最大字节数，避免异常响应占用过多内存
	maxResponseBodySize = 4096
)

var httpClient = &http.Client{
	Timeout: 10 * time.Second,
}

// GotifyMessage Gotify 推送消息结构
type GotifyMessage struct {
	Title    string `json:"title,omitempty"`
	Message  string `json:"message"`
	Priority int    `json:"priority"`
}

// ValidateServerURL 校验 Gotify 服务器地址格式（仅允许 http/https 且必须包含主机名）
func ValidateServerURL(serverURL string) error {
	_, err := buildMessageURL(serverURL)
	return err
}

// buildMessageURL 校验并构造 Gotify /message 请求地址
func buildMessageURL(serverURL string) (string, error) {
	trimmed := strings.TrimSpace(serverURL)
	if trimmed == "" {
		return "", fmt.Errorf("invalid server URL: server URL is empty")
	}

	parsedURL, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid server URL: %w", err)
	}

	scheme := strings.ToLower(parsedURL.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("invalid URL scheme: must be http or https, got %q", parsedURL.Scheme)
	}
	if parsedURL.Hostname() == "" {
		return "", fmt.Errorf("invalid server URL: missing host")
	}

	parsedURL.Scheme = scheme
	parsedURL.Path = strings.TrimRight(parsedURL.Path, "/") + "/message"
	parsedURL.RawPath = ""
	parsedURL.RawQuery = ""
	parsedURL.Fragment = ""

	return parsedURL.String(), nil
}

// SendMessage 发送 Gotify 消息
// serverURL: Gotify 服务器地址 (例如: http://your-gotify-server.com 或 https://gotify.example.com)
// token: Gotify 应用 Token（通过 X-Gotify-Key 请求头传递）
// title: 消息标题
// message: 消息内容
// priority: 消息优先级 (0-10，默认为 5)
func SendMessage(serverURL, token, title, message string, priority int) error {
	requestURL, err := buildMessageURL(serverURL)
	if err != nil {
		return err
	}

	token = strings.TrimSpace(token)
	if token == "" {
		return fmt.Errorf("gotify token is empty")
	}

	if priority < 0 || priority > 10 {
		return fmt.Errorf("invalid priority: must be between 0 and 10, got %d", priority)
	}

	msg := GotifyMessage{
		Title:    title,
		Message:  message,
		Priority: priority,
	}

	body, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("failed to encode message: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, requestURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Gotify-Key", token)

	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodySize))
		if readErr != nil {
			return fmt.Errorf("unexpected status code: %d, failed to read response body: %w", resp.StatusCode, readErr)
		}
		return fmt.Errorf("unexpected status code: %d, response: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	// 排空少量响应体以复用 HTTP 连接
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBodySize))
	return nil
}
