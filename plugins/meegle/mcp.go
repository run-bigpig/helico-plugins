package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/run-bigpig/helico-plugins/sdk/source"
)

const maxReply = 5 * 1024 * 1024

type mcpSession struct {
	host, token string
	client      *http.Client
	sessionID   string
	nextID      int
}

type retryable struct{ message string }

func (r *retryable) Error() string { return r.message }

type unknownField struct{ field, message string }

func (f *unknownField) Error() string { return f.message }
func (f *unknownField) Unwrap() error { return fault("invalid-settings", f.message) }

type request struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcReply struct {
	Error *struct {
		Code    int
		Message string
	}
	Result *struct {
		Content []struct{ Text string }
		IsError bool
	}
}

func (s *mcpSession) post(ctx context.Context, method string, params any, notification bool) ([]byte, http.Header, error) {
	frame := request{JSONRPC: "2.0", Method: method, Params: params}
	if !notification {
		s.nextID++
		frame.ID = s.nextID
	}
	body, err := json.Marshal(frame)
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+s.host+"/mcp_server/v1", bytes.NewReader(body))
	if err != nil {
		return nil, nil, fault("request-failed", "飞书项目的 MCP 地址无效")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("X-Mcp-Token", s.token)
	if s.sessionID != "" {
		req.Header.Set("Mcp-Session-Id", s.sessionID)
	}
	response, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, fault("request-failed", "无法连接 "+s.host+"，请检查网络和代理")
	}
	defer response.Body.Close()
	code := response.StatusCode
	switch {
	case code == http.StatusNotFound && s.sessionID != "":
		s.sessionID = ""
		return nil, nil, &retryable{"飞书项目的 MCP 会话已失效"}
	case code == http.StatusTooManyRequests || code >= 500:
		return nil, nil, &retryable{fmt.Sprintf("飞书项目暂时不可用（HTTP %d）", code)}
	case code == http.StatusUnauthorized:
		return nil, nil, fault("auth-failed", "MCP Token 无效或已被重置，请在 "+configPage(s.host)+" 重新复制")
	case code == http.StatusForbidden:
		return nil, nil, fault("forbidden", "飞书项目拒绝访问，请检查 MCP 配置页里的数据权限")
	case code < 200 || code >= 300:
		return nil, nil, fault("request-failed", fmt.Sprintf("飞书项目请求失败（HTTP %d）", code))
	}
	if response.ContentLength > maxReply {
		return nil, nil, fault("response-too-large", "飞书项目返回内容过大")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxReply+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, fault("request-failed", "读取飞书项目响应失败")
	}
	if len(data) > maxReply {
		return nil, nil, fault("response-too-large", "飞书项目返回内容过大")
	}
	return data, response.Header, nil
}

func (s *mcpSession) open(ctx context.Context) error {
	_, headers, err := s.post(ctx, "initialize", map[string]any{
		"protocolVersion": "2025-03-26", "capabilities": map[string]any{},
		"clientInfo": map[string]string{"name": "helico-plugin-meegle", "version": "0.1.0"},
	}, false)
	if err != nil {
		return err
	}
	s.sessionID = headers.Get("Mcp-Session-Id")
	if s.sessionID == "" {
		return fault("request-failed", "飞书项目没有建立 MCP 会话")
	}
	_, _, _ = s.post(ctx, "notifications/initialized", nil, true)
	return nil
}

func parseFrame(body []byte) (rpcReply, bool) {
	var result rpcReply
	if bytes.HasPrefix(bytes.TrimSpace(body), []byte("{")) && json.Unmarshal(body, &result) == nil {
		return result, true
	}

	var pending bytes.Buffer
	found := false
	read := func(data []byte) {
		if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
			return
		}
		var frame rpcReply
		if json.Unmarshal(data, &frame) == nil {
			result, found = frame, true
		}
	}
	for line := range bytes.SplitSeq(body, []byte{'\n'}) {
		line = bytes.TrimSuffix(line, []byte{'\r'})
		if bytes.HasPrefix(line, []byte("data:")) {
			data := bytes.TrimPrefix(line[5:], []byte{' '})
			read(data)
			pending.Write(data)
			pending.WriteByte('\n')
		} else if len(line) == 0 {
			read(pending.Bytes())
			pending.Reset()
		} else {
			read(line)
		}
	}
	read(pending.Bytes())
	return result, found
}

var (
	logLine      = regexp.MustCompile(`^log_?id:`)
	logToken     = regexp.MustCompile(`log_?id:\s*(\S+)`)
	trailingLog  = regexp.MustCompile(`\s*log_?id:\s*\S+\s*$`)
	errorCode    = regexp.MustCompile(`error=([A-Za-z0-9_]+)`)
	missingField = regexp.MustCompile(`(?i)attr(ibute)? ?(value)?label not found|attribute not found|3010`)
	fieldLabel   = regexp.MustCompile(`\blabel:([A-Za-z0-9_]+)`)
)

func (s *mcpSession) scrub(text string) string {
	if s.token == "" {
		return text
	}
	return strings.ReplaceAll(text, s.token, "***")
}

func (s *mcpSession) toolFailure(text, logID string) error {
	code := ""
	if match := errorCode.FindStringSubmatch(text); match != nil {
		code = match[1]
	}
	message := text
	retryAt := strings.LastIndex(text, ",retriable=")
	if _, detail, exists := strings.Cut(text, "message="); exists {
		message = detail
		if retryAt > strings.Index(text, "message=")+len("message=") {
			message = text[strings.Index(text, "message=")+len("message=") : retryAt]
		}
	}
	message = strings.TrimSpace(message)
	trace := ""
	if logID != "" {
		trace = "（log_id " + s.scrub(logID) + "）"
	}
	if code == "MCPPersonalPreferenceDisabled" {
		return fault("auth-failed", "飞书项目的 MCP 功能没有开启：请在 "+configPage(s.host)+" 打开个人偏好里的 MCP 开关")
	}
	if retryAt >= 0 && strings.HasPrefix(strings.TrimSpace(text[retryAt+len(",retriable="):]), "true") ||
		code == "RPCError" && strings.Contains(message, "1606") {
		return &retryable{"飞书项目暂时繁忙：" + code + trace}
	}
	detail := message
	if code != "" {
		detail = code + "：" + detail
	}
	detail = source.ClipText(s.scrub(detail), 300)
	switch code := strings.ToLower(code); {
	case strings.Contains(code, "nopermission"), strings.Contains(code, "forbidden"):
		return fault("forbidden", "没有权限："+detail+trace)
	case strings.Contains(code, "notfound"):
		return fault("not-found", "找不到："+detail+trace)
	case missingField.MatchString(message):
		field := ""
		note := "查询里有空间不认识的字段或选项，请检查筛选条件"
		if match := fieldLabel.FindStringSubmatch(message); match != nil {
			field = match[1]
			note = "空间里没有字段「" + field + "」，请检查筛选条件"
		}
		return &unknownField{field: field, message: note + "：" + detail + trace}
	default:
		return fault("request-failed", "飞书项目返回错误 "+detail+trace)
	}
}

func (s *mcpSession) tool(ctx context.Context, name string, args map[string]any) (json.RawMessage, error) {
	body, _, err := s.post(ctx, "tools/call", map[string]any{"name": name, "arguments": args}, false)
	if err != nil {
		return nil, err
	}
	reply, ok := parseFrame(body)
	if !ok || reply.Result == nil && reply.Error == nil {
		return nil, fault("request-failed", "飞书项目返回了无法识别的数据")
	}
	if service := reply.Error; service != nil {
		message := service.Message
		if message == "" {
			message = fmt.Sprint(service.Code)
		}
		return nil, fault("request-failed", s.scrub("飞书项目拒绝了 "+name+" 调用："+message))
	}
	if reply.Result.IsError {
		message, logID := "", ""
		for _, content := range reply.Result.Content {
			value := strings.TrimSpace(content.Text)
			if logID == "" {
				if match := logToken.FindStringSubmatch(value); match != nil {
					logID = match[1]
				}
			}
			if message == "" && !logLine.MatchString(value) {
				message = value
			}
		}
		return nil, s.toolFailure(message, logID)
	}
	for _, content := range reply.Result.Content {
		text := strings.TrimSpace(content.Text)
		if !strings.HasPrefix(text, "{") && !strings.HasPrefix(text, "[") {
			continue
		}
		if !json.Valid([]byte(text)) {
			text = strings.TrimSpace(trailingLog.ReplaceAllString(text, ""))
		}
		if json.Valid([]byte(text)) {
			return json.RawMessage(text), nil
		}
	}
	return nil, fault("request-failed", "飞书项目的 "+name+" 没有返回可读的结果")
}

func (s *mcpSession) call(ctx context.Context, name string, args map[string]any, result any) error {
	delays := []time.Duration{time.Second, 3 * time.Second}
	for attempt := 0; ; attempt++ {
		var err error
		if s.sessionID == "" {
			err = s.open(ctx)
		}
		if err == nil {
			var data json.RawMessage
			data, err = s.tool(ctx, name, args)
			if err == nil {
				decoder := json.NewDecoder(bytes.NewReader(data))
				decoder.UseNumber()
				if decoder.Decode(result) != nil {
					return fault("request-failed", "飞书项目返回的 "+name+" 数据格式无法识别")
				}
				return nil
			}
		}
		var retry *retryable
		if !errors.As(err, &retry) {
			return err
		}
		if attempt >= len(delays) {
			return fault("request-failed", retry.message)
		}
		timer := time.NewTimer(delays[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
