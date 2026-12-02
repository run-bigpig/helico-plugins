package main

import (
	"context"
	_ "embed"
	"encoding/json"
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
	base, err := normalizeAPIBase(values["apiBase"])
	if err != nil {
		return nil, err
	}
	settings := map[string]string{"apiBase": base}
	// Preserve existing settings so the host can verify upgrades and rollbacks.
	for _, field := range []struct{ key, label string }{
		{"projectId", "项目"}, {"assigneeId", "负责人"}, {"typeId", "工作项类型"}, {"stateId", "状态"},
	} {
		saved, exists := values[field.key]
		if !exists {
			continue
		}
		value := strings.TrimSpace(saved)
		if value != "" && !itemKey.MatchString(value) {
			return nil, fault("invalid-settings", "请填写有效的 PingCode "+field.label+" ID")
		}
		settings[field.key] = value
	}
	return settings, nil
}

func pingCodeCloud(host string) bool {
	return strings.HasSuffix(strings.ToLower(host), ".pingcode.com")
}

func normalizeAPIBase(value string) (string, error) {
	base := strings.TrimSpace(value)
	if base == "" {
		base = defaultAPIBase
	}
	address, err := url.Parse(base)
	if err != nil || !webAddress(address) || address.ForceQuery || address.RawQuery != "" || strings.Contains(base, "#") {
		return "", fault("invalid-settings", "请填写有效的 PingCode REST API 地址")
	}
	if address.RawPath != "" {
		return "", fault("invalid-settings", "请填写有效的 PingCode REST API 地址")
	}
	switch strings.TrimSuffix(address.Path, "/") {
	case "":
		address.Path = "/open/v2"
		if pingCodeCloud(address.Hostname()) {
			return defaultAPIBase, nil
		}
	case "/open", "/open/v2":
		address.Path = "/open/v2"
	case "/v2":
		address.Path = "/v2"
	default:
		return "", fault("invalid-settings", "请输入 PingCode API 根地址，私有部署可填写 https://你的域名/open")
	}
	address.Host = strings.ToLower(address.Host)
	if address.Scheme == "https" && address.Port() == "443" || address.Scheme == "http" && address.Port() == "80" {
		address.Host = strings.TrimSuffix(address.Host, ":"+address.Port())
	}

	return address.String(), nil
}

// Earlier versions allowed a team site with an API path in saved settings.
// Route requests through the cloud API while preserving those settings on upgrade.
func apiEndpoint(savedBase string) string {
	address, err := url.Parse(savedBase)
	if err == nil && pingCodeCloud(address.Hostname()) {
		return defaultAPIBase
	}
	return savedBase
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
	if operation == pluginv1.Operation_OPERATION_NORMALIZE_SETTINGS {
		return json.Marshal(settings)
	}
	client := apiClient{base: apiEndpoint(settings["apiBase"]), http: provider.http}
	if operation == pluginv1.Operation_OPERATION_LOGIN {
		return client.login(ctx, host, settings["projectId"], request.SupportsMultiSelect)
	}
	client.token = personalAccessToken(request.Credential.Payload["token"])
	if request.Credential.Kind != "token" || !client.token.valid() {
		return nil, fault("not-configured", "请先登录 PingCode")
	}
	projects := request.Credential.Payload["projectIds"]
	if projects == "" {
		projects = settings["projectId"]
	}
	if projects == "" {
		return nil, fault("not-configured", "请登录 PingCode 并选择要同步的项目")
	}
	client.projectIDs = strings.Split(projects, ",")
	for _, id := range client.projectIDs {
		if !itemKey.MatchString(id) {
			return nil, fault("invalid-settings", "PingCode 项目配置无效，请重新登录并选择项目")
		}
	}
	var result any
	switch operation {
	case pluginv1.Operation_OPERATION_TOOL_SCOPES:
		result, err = client.toolScopes(ctx)
	case pluginv1.Operation_OPERATION_TOOL_TARGET:
		var item workItem
		item, err = client.workItem(ctx, request.Key, false)
		result = plugin.ToolTarget{ScopeID: item.Project.ID, URL: item.HTMLURL}
	case pluginv1.Operation_OPERATION_CALL_TOOL:
		var call plugin.ToolRequest
		if json.Unmarshal(raw, &call) != nil {
			return nil, fault("invalid-arguments", "无效的 PingCode 工具请求")
		}
		result, err = client.callTool(ctx, call)
	case pluginv1.Operation_OPERATION_LIST:
		items, listErr := client.list(ctx, settings)
		if listErr != nil {
			return nil, listErr
		}
		if request.SupportsListProjects {
			result = client.inboxList(ctx, items, request.Credential.Payload["projectNames"])
		} else {
			result = items
		}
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

func main() {
	var manifest struct{ ID, Version string }
	if err := json.Unmarshal(manifestJSON, &manifest); err != nil {
		panic(err)
	}
	client := &http.Client{
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	plugin.Serve(plugin.Identity{ID: manifest.ID, Version: manifest.Version, Sources: []string{sourceID},
		Tools: []string{"pingcode_add_comment", "pingcode_set_state", "pingcode_set_assignee"}}, pingcodePlugin{http: client})
}
