package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"github.com/run-bigpig/helico-plugins/sdk/plugin"
)

const personalAccessTokenDoc = "https://open.pingcode.com/#api-%E4%BD%BF%E7%94%A8%E4%B8%AA%E4%BA%BA%E8%AE%BF%E9%97%AE%E4%BB%A4%E7%89%8C"

type personalAccessToken string

func (token personalAccessToken) valid() bool {
	return token != "" && strings.IndexFunc(string(token), func(r rune) bool { return r <= ' ' || r >= 127 }) == -1
}

func parseTokenInput(input string) personalAccessToken {
	value := strings.TrimSpace(input)
	header, content, found := strings.Cut(value, ":")
	hasHeader := found && strings.EqualFold(strings.TrimSpace(header), "Authorization")
	if hasHeader {
		value = strings.TrimSpace(content)
	}
	scheme, token, found := strings.Cut(value, " ")
	if found && strings.EqualFold(scheme, "Bearer") {
		return personalAccessToken(strings.TrimSpace(token))
	}
	if hasHeader {
		return ""
	}
	return personalAccessToken(value)
}

func (client apiClient) login(ctx context.Context, host plugin.Host) (json.RawMessage, error) {
	english := map[string]string{
		"label": "PingCode personal access token",
		"hint":  "Create a token in PingCode personal settings and grant the pcp:read:pjm:workitem scope.",
	}
	prompt := map[string]any{
		"kind":         "secret",
		"label":        "PingCode 个人访问令牌",
		"hint":         "在 PingCode 个人设置创建令牌，设置有效期并授予 pcp:read:pjm:workitem 作用域。",
		"translations": map[string]any{"en": english},
		"link": map[string]any{
			"url":          personalAccessTokenDoc,
			"label":        "使用个人访问令牌",
			"translations": map[string]any{"en": map[string]string{"label": "Personal access token guide"}},
		},
	}
	for attempt := 0; attempt < 3; attempt++ {
		form, err := json.Marshal(prompt)
		if err != nil {
			return nil, err
		}
		reply, err := host.Prompt(ctx, form)
		if err != nil {
			return nil, err
		}
		var answer *string
		if json.Unmarshal(reply, &answer) != nil || answer == nil {
			return nil, fault("login-cancelled", "已取消 PingCode 登录")
		}
		client.token = parseTokenInput(*answer)
		if !client.token.valid() {
			prompt["error"] = "请输入有效的个人访问令牌"
			english["error"] = "Enter a valid personal access token."
			continue
		}
		if err := client.verifyWorkItemAccess(ctx); err != nil {
			var problem *plugin.Problem
			if !errors.As(err, &problem) || problem.Code != "auth-failed" || attempt == 2 {
				return nil, err
			}
			prompt["error"] = problem.Message
			english["error"] = "PingCode rejected this token. Check whether it has expired or was revoked."
			continue
		}
		return json.Marshal(struct {
			Credential plugin.SourceCredential `json:"credential"`
			Account    string                  `json:"account"`
		}{Credential: plugin.TokenCredential(string(client.token)), Account: "PingCode"})
	}
	return nil, fault("auth-failed", "请输入有效的 PingCode 个人访问令牌")
}

func (client apiClient) verifyWorkItemAccess(ctx context.Context) error {
	query := url.Values{"project_id": {client.projectID}}
	reply, err := readPage[workItem](ctx, client, workitemsPath, query, 0, 1)
	if err != nil {
		return err
	}
	for _, item := range reply.Values {
		if item.Project.ID != client.projectID || !itemKey.MatchString(item.ID) {
			return fault("request-failed", "PingCode 返回的工作项与配置的项目不符")
		}
	}
	return nil
}
