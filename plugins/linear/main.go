package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"regexp"
	"strings"

	"github.com/run-bigpig/helico-plugins/sdk/plugin"
	pluginv1 "github.com/run-bigpig/helico-plugins/sdk/plugin/v1"
)

//go:embed manifest.json
var manifestJSON []byte

var (
	teamKey   = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	issueKey  = regexp.MustCompile(`^[A-Z][A-Z0-9_]*-[1-9][0-9]*$`)
	projectID = regexp.MustCompile(`(?i)^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	email     = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)
)

type linearPlugin struct{ http *http.Client }

func fault(code, message string) *plugin.Problem {
	return &plugin.Problem{Code: code, Message: message}
}

func normalizeSettings(input map[string]string) (map[string]string, error) {
	team := strings.ToUpper(strings.TrimSpace(input["team"]))
	project := strings.TrimSpace(input["project"])
	assignee, found := input["assignee"]
	if !found {
		assignee = "@me"
	}
	assignee = strings.TrimSpace(assignee)
	state := input["state"]
	if state == "" {
		state = "active"
	}
	switch {
	case team != "" && !teamKey.MatchString(team):
		return nil, fault("invalid-settings", "请填写团队短标识，例如 ENG")
	case project != "" && !projectID.MatchString(project):
		return nil, fault("invalid-settings", "项目 ID 必须是 UUID")
	case assignee != "" && assignee != "@me" && !email.MatchString(assignee):
		return nil, fault("invalid-settings", "指派给需要填写 @me、邮箱或留空")
	case state != "active" && state != "all":
		return nil, fault("invalid-settings", "不支持的状态范围")
	}
	return map[string]string{"team": team, "project": project, "assignee": assignee, "state": state}, nil
}

func normalizedKey(value string) (string, error) {
	key := strings.ToUpper(strings.TrimSpace(value))
	if len(key) > 160 || !issueKey.MatchString(key) {
		return "", fault("not-found", "请输入 Linear 事项编号，例如 ENG-123")
	}
	return key, nil
}

func (provider linearPlugin) Invoke(ctx context.Context, operation pluginv1.Operation, data json.RawMessage, host plugin.Host) (json.RawMessage, error) {
	var request plugin.SourceRequest
	if json.Unmarshal(data, &request) != nil || request.Source != "linear" {
		return nil, fault("request-failed", "invalid Linear source request")
	}
	switch operation {
	case pluginv1.Operation_OPERATION_NORMALIZE_SETTINGS:
		settings, err := normalizeSettings(request.Settings)
		if err != nil {
			return nil, err
		}
		return json.Marshal(settings)
	case pluginv1.Operation_OPERATION_NORMALIZE_KEY:
		key, err := normalizedKey(request.Key)
		if err != nil {
			return nil, err
		}
		return json.Marshal(key)
	case pluginv1.Operation_OPERATION_ENV_CREDENTIAL:
		if token := os.Getenv("HELICOPLUGIN_LINEAR_TOKEN"); token != "" {
			return json.Marshal(plugin.TokenCredential(token))
		}
		return json.RawMessage("null"), nil
	case pluginv1.Operation_OPERATION_LOGIN:
		return provider.login(ctx, host)
	}
	if token := request.Credential.Payload["token"]; request.Credential.Kind == "token" && token != "" {
		client := apiClient{token: token, http: provider.http}
		var result any
		var err error
		switch operation {
		case pluginv1.Operation_OPERATION_LIST:
			result, err = client.list(ctx, request.Settings)
		case pluginv1.Operation_OPERATION_FETCH:
			key, keyErr := normalizedKey(request.Key)
			if keyErr != nil {
				return nil, keyErr
			}
			result, err = client.issue(ctx, key)
		case pluginv1.Operation_OPERATION_COMMENTS:
			key, keyErr := normalizedKey(request.Key)
			if keyErr != nil {
				return nil, keyErr
			}
			result, err = client.comments(ctx, key, request.Checkpoint, request.Continuation)
		default:
			return nil, fault("request-failed", "unsupported Linear source operation")
		}
		if err != nil {
			return nil, err
		}
		return json.Marshal(result)
	}
	return nil, fault("not-configured", "请先登录 Linear")
}

func (provider linearPlugin) login(ctx context.Context, host plugin.Host) (json.RawMessage, error) {
	retry := ""
	for attempt := 1; attempt <= 3; attempt++ {
		prompt := map[string]any{
			"kind": "secret", "label": "Linear API Key", "hint": "创建具有 Read 权限的个人 API Key，可限制为指定团队。",
			"link":         map[string]string{"url": "https://linear.app/settings/account/security", "label": "创建 API Key"},
			"translations": map[string]any{"en": map[string]string{"hint": "Create a personal API key with Read access. You can restrict it to specific teams."}},
		}
		if retry != "" {
			prompt["error"] = retry
		}
		form, err := json.Marshal(prompt)
		if err != nil {
			return nil, err
		}
		reply, err := host.Prompt(ctx, form)
		if err != nil {
			return nil, err
		}
		var token string
		if json.Unmarshal(reply, &token) != nil {
			return nil, fault("login-cancelled", "Linear 登录取消")
		}
		token = strings.TrimSpace(token)
		if token == "" {
			retry = "API Key 不能为空"
			continue
		}
		account, err := (apiClient{token: token, http: provider.http}).viewer(ctx)
		if err == nil {
			name := account.Email
			if name == "" {
				name = account.Name
			}
			return json.Marshal(map[string]any{"credential": plugin.TokenCredential(token), "account": name})
		}
		var problem *plugin.Problem
		if !errors.As(err, &problem) || problem.Code != "auth-failed" || attempt == 3 {
			return nil, err
		}
		retry = "API Key 无效，请重新输入"
	}
	return nil, fault("auth-failed", "Linear 登录失败")
}

func main() {
	var manifest struct{ ID, Version string }
	if err := json.Unmarshal(manifestJSON, &manifest); err != nil {
		panic(err)
	}
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("Linear API redirected") },
	}
	plugin.Serve(plugin.Identity{ID: manifest.ID, Version: manifest.Version, Sources: []string{"linear"}}, linearPlugin{http: client})
}
