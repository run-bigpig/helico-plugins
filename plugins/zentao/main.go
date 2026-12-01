package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/run-bigpig/helico-plugins/sdk/plugin"
	pluginv1 "github.com/run-bigpig/helico-plugins/sdk/plugin/v1"
)

//go:embed manifest.json
var manifestJSON []byte

var (
	restPath = regexp.MustCompile(`/api\.php/v1/?$`)
	itemKey  = regexp.MustCompile(`^(task|bug|story)-([1-9][0-9]*)$`)
	positive = regexp.MustCompile(`^[1-9][0-9]*$`)
	items    = map[string]string{"task": "tasks", "bug": "bugs", "story": "stories"}
)

type zentaoPlugin struct{ http *http.Client }

func normalizeBase(value string) (string, error) {
	address, err := url.Parse(strings.TrimSpace(value))
	if err != nil || address.Host == "" {
		return "", fault("invalid-settings", "请填写完整的禅道 REST API 地址")
	}
	if (address.Scheme != "http" && address.Scheme != "https") || address.User != nil || address.RawQuery != "" ||
		address.ForceQuery || address.Fragment != "" || strings.Contains(value, "#") || !restPath.MatchString(address.EscapedPath()) {
		return "", fault("invalid-settings", "API 地址应以 /api.php/v1 结尾，且不能包含账号、密码或查询参数")
	}
	address.Host = strings.ToLower(address.Host)
	if address.Scheme == "http" && address.Port() == "80" {
		address.Host = strings.TrimSuffix(address.Host, ":80")
	}
	if address.Scheme == "https" && address.Port() == "443" {
		address.Host = strings.TrimSuffix(address.Host, ":443")
	}
	return strings.TrimSuffix(address.String(), "/"), nil
}

func normalizeSettings(input map[string]string) (map[string]string, error) {
	base, err := normalizeBase(input["apiBase"])
	if err != nil {
		return nil, err
	}
	kind := input["kind"]
	if kind == "" {
		kind = "task"
	}
	if items[kind] == "" {
		return nil, fault("invalid-settings", "不支持的禅道事项类型")
	}
	scope := strings.TrimSpace(input["scopeId"])
	if !positive.MatchString(scope) {
		return nil, fault("invalid-settings", "请填写有效的执行 / 产品 ID")
	}
	assignee, found := input["assignee"]
	if !found {
		assignee = "@me"
	}
	state := input["state"]
	if state == "" {
		state = "active"
	}
	if state != "active" && state != "all" {
		return nil, fault("invalid-settings", "不支持的状态范围")
	}
	return map[string]string{"apiBase": base, "kind": kind, "scopeId": scope, "assignee": strings.TrimSpace(assignee), "state": state}, nil
}

func (provider zentaoPlugin) Invoke(ctx context.Context, operation pluginv1.Operation, raw json.RawMessage, host plugin.Host) (json.RawMessage, error) {
	var request plugin.SourceRequest
	if json.Unmarshal(raw, &request) != nil || request.Source != "zentao" {
		return nil, fault("request-failed", "invalid ZenTao source request")
	}
	switch operation {
	case pluginv1.Operation_OPERATION_NORMALIZE_SETTINGS:
		settings, err := normalizeSettings(request.Settings)
		if err != nil {
			return nil, err
		}
		return json.Marshal(settings)
	case pluginv1.Operation_OPERATION_NORMALIZE_KEY:
		key := strings.ToLower(strings.TrimSpace(request.Key))
		if len(key) > 160 || !itemKey.MatchString(key) {
			return nil, fault("not-found", "请输入 task-123、bug-123 或 story-123")
		}
		return json.Marshal(key)
	case pluginv1.Operation_OPERATION_ENV_CREDENTIAL:
		if token := os.Getenv("HELICOPLUGIN_ZENTAO_TOKEN"); token != "" {
			return json.Marshal(plugin.TokenCredential(token))
		}
		return json.RawMessage("null"), nil
	}
	base, err := normalizeBase(request.Settings["apiBase"])
	if err != nil {
		return nil, err
	}
	if operation == pluginv1.Operation_OPERATION_LOGIN {
		return provider.login(ctx, host, base)
	}
	token := request.Credential.Payload["token"]
	if request.Credential.Kind != "token" || token == "" {
		return nil, fault("not-configured", "请先登录禅道")
	}
	client := apiClient{base: base, token: token, http: provider.http}
	var result any
	switch operation {
	case pluginv1.Operation_OPERATION_LIST:
		settings, err := normalizeSettings(request.Settings)
		if err != nil {
			return nil, err
		}
		result, err := client.list(ctx, settings)
		if err != nil {
			return nil, err
		}
		return json.Marshal(result)
	case pluginv1.Operation_OPERATION_FETCH, pluginv1.Operation_OPERATION_COMMENTS:
		key := itemKey.FindStringSubmatch(request.Key)
		if key == nil {
			return nil, fault("not-found", "无效的禅道事项编号")
		}
		if operation == pluginv1.Operation_OPERATION_FETCH {
			result, err = client.issue(ctx, key[1], key[2])
		} else {
			result, err = client.comments(ctx, key[1], key[2], request.Checkpoint, request.Continuation)
		}
	default:
		return nil, fault("request-failed", "unsupported ZenTao source operation")
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

func (provider zentaoPlugin) login(ctx context.Context, host plugin.Host, base string) (json.RawMessage, error) {
	retry := ""
	for attempt := 1; attempt <= 3; attempt++ {
		prompt := map[string]any{
			"kind": "secret", "label": "禅道 REST API Token", "hint": "填写该禅道站点的 RESTful API v1 Token，过期后重新登录。",
			"translations": map[string]any{"en": map[string]string{"label": "ZenTao REST API token", "hint": "RESTful API v1 token for this site. Sign in again when it expires."}},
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
			return nil, fault("login-cancelled", "禅道登录取消")
		}
		token = strings.TrimSpace(token)
		if token == "" {
			retry = "Token 不能为空"
			continue
		}
		profile, err := (apiClient{base: base, token: token, http: provider.http}).profile(ctx)
		if err == nil {
			name := profile.Account
			if profile.Realname != "" {
				name = profile.Realname + " (" + profile.Account + ")"
			}
			return json.Marshal(map[string]any{"credential": plugin.TokenCredential(token), "account": name})
		}
		var problem *plugin.Problem
		if !errors.As(err, &problem) || problem.Code != "auth-failed" || attempt == 3 {
			return nil, err
		}
		retry = "Token 无效或已过期，请重新输入"
	}
	return nil, fault("auth-failed", "禅道登录失败")
}

func main() {
	var manifest struct{ ID, Version string }
	if err := json.Unmarshal(manifestJSON, &manifest); err != nil {
		panic(err)
	}
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("ZenTao API redirected") },
	}
	plugin.Serve(plugin.Identity{ID: manifest.ID, Version: manifest.Version, Sources: []string{"zentao"}}, zentaoPlugin{http: client})
}
