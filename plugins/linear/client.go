package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	endpoint    = "https://api.linear.app/graphql"
	issueFields = "identifier title url updatedAt priority priorityLabel state { name type } labels { nodes { name } }"
	listQuery   = `query HelicoIssues($filter: IssueFilter, $after: String) {
	  issues(first: 50, after: $after, orderBy: updatedAt, filter: $filter) {
	    nodes { ` + issueFields + ` }
	    pageInfo { hasNextPage endCursor }
	  }
	}`
	detailQuery = `query HelicoIssue($id: String!) {
	  issue(id: $id) {
	    ` + issueFields + `
	    description creator { name } assignee { name }
	    comments(first: 20, orderBy: createdAt) { nodes { id body createdAt updatedAt url user { name } } }
	  }
	}`
	commentsQuery = `query HelicoComments($id: String!, $after: String) {
	  issue(id: $id) {
	    identifier url
	    comments(first: 100, after: $after, orderBy: createdAt) {
	      nodes { id body createdAt updatedAt url user { name } }
	      pageInfo { hasNextPage endCursor }
	    }
	  }
	}`
)

type apiClient struct {
	token string
	http  *http.Client
}

type graphError struct {
	Message    string
	Extensions struct{ Code, Type string }
}

var (
	forbiddenType    = regexp.MustCompile(`(?i)forbidden|permission`)
	forbiddenMessage = regexp.MustCompile(`(?i)invalid scope|scope .*required|permission`)
	notFoundType     = regexp.MustCompile(`(?i)not.?found`)
)

func (client apiClient) query(ctx context.Context, query string, variables map[string]any, result any) error {
	body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", client.token)
	response, err := client.http.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fault("request-failed", "无法连接 Linear，请检查网络或重试")
	}
	defer response.Body.Close()
	ok := response.StatusCode >= 200 && response.StatusCode < 300
	if !ok && response.StatusCode != http.StatusBadRequest {
		return httpFailure(response.StatusCode)
	}
	const maxBody = 5 * 1024 * 1024
	if response.ContentLength > maxBody {
		return fault("response-too-large", "Linear 返回内容过大")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxBody+1))
	if err != nil {
		return err
	}
	if len(data) > maxBody {
		return fault("response-too-large", "Linear 返回内容过大")
	}
	var envelope struct {
		Data   json.RawMessage
		Errors []graphError
	}
	if json.Unmarshal(data, &envelope) != nil {
		if !ok {
			return httpFailure(response.StatusCode)
		}
		return fault("request-failed", "Linear 没有返回 JSON")
	}
	if len(envelope.Errors) > 0 {
		return graphFailure(envelope.Errors)
	}
	if !ok {
		return httpFailure(response.StatusCode)
	}
	if len(envelope.Data) == 0 || json.Unmarshal(envelope.Data, result) != nil {
		return fault("request-failed", "Linear 返回了无法识别的数据")
	}
	return nil
}

func httpFailure(status int) error {
	code := "request-failed"
	switch status {
	case http.StatusUnauthorized:
		code = "auth-failed"
	case http.StatusForbidden:
		code = "forbidden"
	case http.StatusNotFound:
		code = "not-found"
	case http.StatusTooManyRequests:
		return fault(code, "Linear 请求频率超限，请稍后重试")
	}
	return fault(code, fmt.Sprintf("Linear 请求失败（HTTP %d）", status))
}

func graphFailure(failures []graphError) error {
	var codes, messages []string
	for _, item := range failures {
		codes = append(codes, item.Extensions.Code, item.Extensions.Type)
		messages = append(messages, item.Message)
	}
	types := strings.ToUpper(strings.Join(codes, " "))
	message := strings.ToLower(strings.Join(messages, " "))
	code := "request-failed"
	switch {
	case forbiddenType.MatchString(types) || forbiddenMessage.MatchString(message):
		code = "forbidden"
	case strings.Contains(types, "AUTHENTICATION") || strings.Contains(types, "UNAUTHENTICATED"):
		code = "auth-failed"
	case notFoundType.MatchString(types) || strings.Contains(message, "entity not found"):
		code = "not-found"
	case strings.Contains(types, "RATELIMITED"):
		return fault(code, "Linear 请求频率超限，请稍后重试")
	case strings.Contains(types, "BAD_USER_INPUT") || strings.Contains(types, "GRAPHQL_VALIDATION"):
		code = "bad-query"
	}
	return fault(code, "Linear 未能完成查询，请检查账号权限和筛选条件")
}

type person struct{ ID, Name, Email string }

func (client apiClient) viewer(ctx context.Context) (person, error) {
	var result struct{ Viewer *person }
	if err := client.query(ctx, "query HelicoViewer { viewer { id name email } }", map[string]any{}, &result); err != nil {
		return person{}, err
	}
	if result.Viewer == nil || result.Viewer.ID == "" {
		return person{}, fault("request-failed", "Linear 返回了无法识别的账号")
	}
	return *result.Viewer, nil
}

func date(value string) *int64 {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return nil
	}
	millis := parsed.UnixMilli()
	return &millis
}
