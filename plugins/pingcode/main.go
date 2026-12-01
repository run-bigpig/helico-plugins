package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/run-bigpig/helico-plugins/sdk/plugin"
	pluginv1 "github.com/run-bigpig/helico-plugins/sdk/plugin/v1"
)

//go:embed manifest.json
var manifestJSON []byte

const (
	sourceID       = "pingcode"
	defaultAPIBase = "https://open.pingcode.com/v2"
)

var itemKey = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,159}$`)

type pingcodePlugin struct{ http *http.Client }

func fault(code, message string) *plugin.Problem {
	return &plugin.Problem{Code: code, Message: message}
}

func webAddress(address *url.URL) bool {
	if address == nil || address.Hostname() == "" || address.Opaque != "" || address.User != nil {
		return false
	}
	if address.Scheme == "https" {
		return true
	}
	ip := net.ParseIP(address.Hostname())
	return address.Scheme == "http" && (strings.EqualFold(address.Hostname(), "localhost") || ip.IsLoopback())
}

func normalizeSettings(values map[string]string) (map[string]string, error) {
	base := strings.TrimSpace(values["apiBase"])
	if base == "" {
		base = defaultAPIBase
	}
	address, err := url.Parse(base)
	if err != nil || !webAddress(address) || address.ForceQuery || address.RawQuery != "" || strings.Contains(base, "#") {
		return nil, fault("invalid-settings", "请填写有效的 PingCode REST API 地址")
	}
	address.Path = strings.TrimSuffix(address.Path, "/")
	if (address.Path != "/v2" && address.Path != "/open/v2") || address.RawPath != "" {
		return nil, fault("invalid-settings", "PingCode REST API 地址应以 /v2 或 /open/v2 结尾")
	}
	address.Host = strings.ToLower(address.Host)
	if address.Scheme == "https" && address.Port() == "443" || address.Scheme == "http" && address.Port() == "80" {
		address.Host = strings.TrimSuffix(address.Host, ":"+address.Port())
	}

	settings := map[string]string{"apiBase": address.String()}
	for _, field := range []struct{ key, label string }{
		{"projectId", "项目"}, {"assigneeId", "负责人"}, {"typeId", "工作项类型"}, {"stateId", "状态"},
	} {
		value := strings.TrimSpace(values[field.key])
		if (value != "" || field.key == "projectId") && !itemKey.MatchString(value) {
			return nil, fault("invalid-settings", "请填写有效的 PingCode "+field.label+" ID")
		}
		settings[field.key] = value
	}
	return settings, nil
}

func (provider pingcodePlugin) Invoke(ctx context.Context, operation pluginv1.Operation, raw json.RawMessage, host plugin.Host) (json.RawMessage, error) {
	var request plugin.SourceRequest
	if json.Unmarshal(raw, &request) != nil || request.Source != sourceID {
		return nil, fault("request-failed", "无效的 PingCode 来源请求")
	}
	switch operation {
	case pluginv1.Operation_OPERATION_NORMALIZE_KEY:
		key := strings.TrimSpace(request.Key)
		if !itemKey.MatchString(key) {
			return nil, fault("invalid-key", "请输入有效的 PingCode 工作项编号或 ID")
		}
		return json.Marshal(key)
	case pluginv1.Operation_OPERATION_ENV_CREDENTIAL:
		return json.RawMessage("null"), nil
	}

	settings, err := normalizeSettings(request.Settings)
	if err != nil {
		return nil, err
	}
	switch operation {
	case pluginv1.Operation_OPERATION_NORMALIZE_SETTINGS:
		return json.Marshal(settings)
	case pluginv1.Operation_OPERATION_LOGIN:
		return provider.login(ctx, host, settings)
	}
	token := request.Credential.Payload["token"]
	if request.Credential.Kind != "token" || !validToken(token) {
		return nil, fault("not-configured", "请先登录 PingCode")
	}
	client := apiClient{base: settings["apiBase"], projectID: settings["projectId"], token: token, http: provider.http}
	var result any
	switch operation {
	case pluginv1.Operation_OPERATION_LIST:
		result, err = client.list(ctx, settings)
	case pluginv1.Operation_OPERATION_FETCH:
		result, err = client.fetch(ctx, request.Key, request.Images == nil || *request.Images)
	case pluginv1.Operation_OPERATION_COMMENTS:
		result, err = client.commentChanges(ctx, request.Key, request.Checkpoint, request.Continuation)
	case pluginv1.Operation_OPERATION_IMAGE:
		result, err = client.commentImage(ctx, request.Key, request.ID)
	default:
		return nil, fault("request-failed", "PingCode 不支持该来源操作")
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

func validToken(token string) bool {
	return token != "" && strings.IndexFunc(token, func(r rune) bool { return r <= ' ' || r >= 127 }) == -1
}

func (provider pingcodePlugin) login(ctx context.Context, host plugin.Host, settings map[string]string) (json.RawMessage, error) {
	form := map[string]any{
		"kind":  "secret",
		"label": "PingCode 个人访问令牌",
		"hint":  "在 PingCode 个人设置创建令牌，并授予 pcp:read:pjm:workitem 权限。",
		"translations": map[string]any{"en": map[string]string{
			"label": "PingCode personal access token",
			"hint":  "Create a token in PingCode personal settings with the pcp:read:pjm:workitem scope.",
		}},
		"link": map[string]any{"url": "https://open.pingcode.com/", "label": "PingCode 开放平台",
			"translations": map[string]any{"en": map[string]string{"label": "PingCode Open Platform"}}},
	}
	for attempt := 1; attempt <= 3; attempt++ {
		data, err := json.Marshal(form)
		if err != nil {
			return nil, err
		}
		reply, err := host.Prompt(ctx, data)
		if err != nil {
			return nil, err
		}
		var answer *string
		if json.Unmarshal(reply, &answer) != nil || answer == nil {
			return nil, fault("login-cancelled", "已取消 PingCode 登录")
		}
		token := strings.TrimSpace(*answer)
		if !validToken(token) {
			form["error"] = "请输入有效的个人访问令牌"
			continue
		}
		client := apiClient{base: settings["apiBase"], projectID: settings["projectId"], token: token, http: provider.http}
		if _, err := readPage[workItem](ctx, client, workitemsPath, url.Values{"project_id": {client.projectID}}, 0, 1); err != nil {
			var problem *plugin.Problem
			if !errors.As(err, &problem) || problem.Code != "auth-failed" || attempt == 3 {
				return nil, err
			}
			form["error"] = problem.Message
			continue
		}
		return json.Marshal(map[string]any{"credential": plugin.TokenCredential(token), "account": "PingCode"})
	}
	return nil, fault("auth-failed", "请输入有效的 PingCode 个人访问令牌")
}

func main() {
	var manifest struct{ ID, Version string }
	if err := json.Unmarshal(manifestJSON, &manifest); err != nil {
		panic(err)
	}
	client := &http.Client{
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	plugin.Serve(plugin.Identity{ID: manifest.ID, Version: manifest.Version, Sources: []string{sourceID}}, pingcodePlugin{http: client})
}
