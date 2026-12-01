package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/run-bigpig/helico-plugins/sdk/plugin"
)

const noAccess = "禅道账号没有访问该数据的权限，请在禅道为账号开通对应执行 / 产品的查看权限"

type apiClient struct {
	base, token string
	http        *http.Client
}

func fault(code, message string) *plugin.Problem {
	return &plugin.Problem{Code: code, Message: message}
}

func (client apiClient) get(ctx context.Context, endpoint string, result any) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, client.base+endpoint, nil)
	if err != nil {
		return err
	}
	request.Header.Set("Token", client.token)
	request.Header.Set("Accept", "application/json")
	response, err := client.http.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fault("request-failed", "无法连接禅道，请检查 API 地址和网络")
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		code := "request-failed"
		switch response.StatusCode {
		case http.StatusUnauthorized:
			code = "auth-failed"
		case http.StatusNotFound:
			code = "not-found"
		case http.StatusForbidden:
			return fault("forbidden", noAccess)
		}
		return fault(code, fmt.Sprintf("禅道请求失败（HTTP %d）", response.StatusCode))
	}
	const maxBody = 5 * 1024 * 1024
	if response.ContentLength > maxBody {
		return fault("response-too-large", "禅道返回内容过大")
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBody+1))
	if err != nil {
		return err
	}
	if len(body) > maxBody {
		return fault("response-too-large", "禅道返回内容过大")
	}
	var envelope struct {
		Error  json.RawMessage
		Status string
	}
	if json.Unmarshal(body, &envelope) == nil {
		switch string(envelope.Error) {
		case `"Access not allowed"`:
			return fault("forbidden", noAccess)
		case "", "null", "false", `""`, "0":
			if envelope.Status == "fail" {
				return fault("request-failed", "禅道未能完成请求，请检查账号权限和 API 地址")
			}
		default:
			return fault("request-failed", "禅道未能完成请求，请检查账号权限和 API 地址")
		}
	}
	if !json.Valid(body) {
		return fault("request-failed", "禅道没有返回 JSON，请确认 RESTful API v1 地址")
	}
	if json.Unmarshal(body, result) != nil {
		return fault("request-failed", "禅道返回了无法识别的数据，请确认使用 RESTful API v1")
	}
	return nil
}

type profile struct{ Account, Realname string }

func (client apiClient) profile(ctx context.Context) (profile, error) {
	var envelope struct{ Profile profile }
	if err := client.get(ctx, "/user", &envelope); err != nil {
		return profile{}, err
	}
	if envelope.Profile.Account == "" {
		return profile{}, fault("request-failed", "禅道没有返回有效账号")
	}
	return envelope.Profile, nil
}

func getNumber(raw json.RawMessage) string {
	var value json.Number
	if json.Unmarshal(raw, &value) == nil {
		return value.String()
	}
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return ""
	}
	return text
}

func number(raw json.RawMessage) (int, bool) {
	if string(raw) == "0" || string(raw) == `"0"` {
		return 0, true
	}
	value, err := strconv.Atoi(getNumber(raw))
	return value, err == nil
}

func date(raw string) *int64 {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05", "2006-01-02T15:04:05", "2006-01-02"} {
		parsed, err := time.ParseInLocation(layout, raw, time.Local)
		if err == nil && parsed.Year() > 0 {
			millis := parsed.UnixMilli()
			return &millis
		}
	}
	return nil
}
