package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/semaphore"
)

const (
	workitemsPath    = "/pjm/workitems"
	projectsPath     = "/pjm/projects"
	commentsPath     = "/comments"
	attachmentsPath  = "/attachments"
	maxResponseBytes = 8 * 1024 * 1024
	pageSize         = 100
	maxPages         = 100
)

type apiClient struct {
	base         string
	projectIDs   []string
	token        personalAccessToken
	http         *http.Client
	listRequests *semaphore.Weighted
}

func newGET(ctx context.Context, address, accept string) (*http.Request, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, fault("request-failed", "无效的 PingCode 请求地址")
	}
	request.Header.Set("Accept", accept)
	return request, nil
}

func (client apiClient) send(request *http.Request) (*http.Response, error) {
	response, err := client.http.Do(request)
	if err != nil {
		if request.Context().Err() != nil {
			return nil, request.Context().Err()
		}
		return nil, fault("request-failed", "无法连接 PingCode，请检查地址和网络")
	}
	return response, nil
}

func responseBytes(ctx context.Context, response *http.Response, limit int64) ([]byte, error) {
	defer response.Body.Close()
	if response.ContentLength > limit {
		return nil, fault("response-too-large", "PingCode 返回的内容过大")
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fault("request-failed", "无法读取 PingCode 响应")
	}
	if int64(len(body)) > limit {
		return nil, fault("response-too-large", "PingCode 返回的内容过大")
	}
	return body, nil
}

func retryAfter(header http.Header) (int64, bool) {
	for _, name := range []string{"X-RateLimit-Retry-After", "X-PC-Retry-After", "Retry-After"} {
		if seconds, err := strconv.ParseInt(strings.TrimSpace(header.Get(name)), 10, 64); err == nil && seconds >= 0 {
			return seconds, true
		}
	}
	return 0, false
}

func apiFailure(response *http.Response) error {
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusBadRequest:
		var detail struct {
			Code string `json:"code"`
		}
		if json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&detail) == nil && detail.Code == "100025" {
			return fault("request-failed", "PingCode 未收到个人访问令牌，请检查 API 地址和代理是否转发 Authorization 请求头")
		}
		return fault("bad-query", "PingCode 拒绝了查询，请检查项目和筛选 ID")
	case http.StatusUnauthorized:
		return fault("auth-failed", "PingCode 个人访问令牌无效、已过期或已撤销，请重新登录")
	case http.StatusForbidden:
		return fault("forbidden", "请检查令牌的 pcp:read:pjm:workitem 作用域和项目查看权限")
	case http.StatusNotFound:
		return fault("not-found", "PingCode 找不到资源，请检查 API 地址、项目或工作项")
	case http.StatusTooManyRequests:
		if seconds, valid := retryAfter(response.Header); valid && seconds > 0 {
			return fault("request-failed", fmt.Sprintf("PingCode 请求过于频繁（HTTP 429），请在 %d 秒后重试", seconds))
		}
		return fault("request-failed", "PingCode 请求过于频繁（HTTP 429），请稍后重试")
	default:
		return fault("request-failed", fmt.Sprintf("PingCode 请求失败（HTTP %d）", response.StatusCode))
	}
}

func (client apiClient) get(ctx context.Context, path string, query url.Values, result any) error {
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	return client.read(ctx, http.MethodGet, path, nil, result)
}

// read retries read-only operations, including POST work-item searches.
func (client apiClient) read(ctx context.Context, method, path string, body []byte, result any) error {
	if !client.token.valid() {
		return fault("not-configured", "请先登录 PingCode")
	}
	if client.listRequests != nil {
		if err := client.listRequests.Acquire(ctx, 1); err != nil {
			return err
		}
		defer client.listRequests.Release(1)
	}
	for attempt := 0; ; attempt++ {
		request, err := http.NewRequestWithContext(ctx, method, client.base+path, bytes.NewReader(body))
		if err != nil {
			return fault("request-failed", "无效的 PingCode 请求地址")
		}
		request.Header.Set("Accept", "application/json")
		if body != nil {
			request.Header.Set("Content-Type", "application/json")
		}
		request.Header.Set("Authorization", "Bearer "+string(client.token))
		response, err := client.send(request)
		if err != nil {
			return err
		}
		if response.StatusCode >= 200 && response.StatusCode < 300 {
			body, err := responseBytes(ctx, response, maxResponseBytes)
			if err != nil {
				return err
			}
			body = bytes.TrimSpace(body)
			if bytes.Equal(body, []byte("null")) || json.Unmarshal(body, result) != nil {
				mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
				if mediaType == "text/html" || bytes.HasPrefix(body, []byte("<")) {
					return fault("request-failed", "PingCode API 返回了网页，请检查 REST API 地址或代理配置")
				}
				return fault("request-failed", "PingCode 返回了无法识别的数据")
			}
			return nil
		}
		delay, retry := getRetryDelay(response, client.listRequests != nil)
		deadline, hasDeadline := ctx.Deadline()
		if attempt > 0 || !retry || hasDeadline && time.Until(deadline) <= delay {
			return apiFailure(response)
		}
		response.Body.Close()
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func getRetryDelay(response *http.Response, listing bool) (time.Duration, bool) {
	switch response.StatusCode {
	case http.StatusTooManyRequests:
		seconds, valid := retryAfter(response.Header)
		if valid && seconds <= 5 {
			return time.Duration(seconds) * time.Second, true
		}
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		if listing {
			return 250 * time.Millisecond, true
		}
	}
	return 0, false
}

type page[T any] struct {
	Index  *int `json:"page_index"`
	Size   int  `json:"page_size"`
	Total  *int `json:"total"`
	Values []T  `json:"values"`
}

func (reply page[T]) last() bool {
	return (*reply.Index+1)*reply.Size >= *reply.Total
}

func readPage[T any](ctx context.Context, client apiClient, path string, query url.Values, index, size int) (page[T], error) {
	query.Set("page_index", strconv.Itoa(index))
	query.Set("page_size", strconv.Itoa(size))
	var reply page[T]
	if err := client.get(ctx, path, query, &reply); err != nil {
		return reply, err
	}
	return reply, reply.validate(index)
}

func (reply page[T]) validate(index int) error {
	if reply.Index == nil || *reply.Index != index || reply.Total == nil || *reply.Total < 0 ||
		reply.Size < 1 || reply.Size > pageSize || reply.Values == nil || len(reply.Values) > reply.Size ||
		len(reply.Values) == 0 && !reply.last() {
		return fault("request-failed", "PingCode 返回了无效的分页数据")
	}
	return nil
}

func eachPage[T any](ctx context.Context, client apiClient, path string, query url.Values, collect func([]T) error) error {
	size := pageSize
	for index := 0; index < maxPages; index++ {
		reply, err := readPage[T](ctx, client, path, query, index, size)
		if err != nil {
			return err
		}
		if size != reply.Size && index > 0 {
			return fault("request-failed", "PingCode 返回的分页大小在查询过程中发生了变化")
		}
		if err := collect(reply.Values); err != nil {
			return err
		}
		if reply.last() {
			return nil
		}
		size = reply.Size
	}
	return fault("response-too-large", "PingCode 返回的记录过多，请缩小同步范围")
}
