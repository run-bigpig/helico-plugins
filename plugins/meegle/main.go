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
	"slices"
	"strings"
	"time"

	"github.com/run-bigpig/helico-plugins/sdk/plugin"
	pluginv1 "github.com/run-bigpig/helico-plugins/sdk/plugin/v1"
	"github.com/run-bigpig/helico-plugins/sdk/source"
)

//go:embed manifest.json
var manifestJSON []byte

const defaultFilter = "array_contains(all_participate_persons(), current_login_user())"
const oldFilter = defaultFilter + " AND `archiving_status` = false"

var (
	spaceName    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)
	typeKey      = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)
	numericID    = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
	urlItemID    = regexp.MustCompile(`/detail/([1-9][0-9]{0,18})(?:[/?#]|$)`)
	tokenPattern = regexp.MustCompile(`^m-[A-Za-z0-9_.-]{8,200}$`)
	mqlReserved  = regexp.MustCompile(`(?i);|\b(select|from|order\s+by|limit)\b`)
	mqlQuoted    = regexp.MustCompile("'(?:[^']|'')*'|`[^`]*`")
)

type space struct{ Host, Name string }

func (s space) address() string { return "https://" + s.Host + "/" + s.Name }

func (s space) itemURL(route, id string) string {
	return "https://" + s.Host + "/" + url.PathEscape(s.Name) + "/" + url.PathEscape(route) + "/detail/" + id
}

func configPage(host string) string { return "https://" + host + "/b/mcp" }

func fault(code, message string) *plugin.Problem {
	return &plugin.Problem{Code: code, Message: message}
}

func parseSpace(value string) (space, error) {
	address, err := url.Parse(strings.TrimSpace(value))
	if err != nil || address.Host == "" {
		return space{}, fault("invalid-settings", "请粘贴飞书项目或 Meegle 空间的网页地址")
	}
	host := strings.ToLower(address.Hostname())
	if host == "www.meegle.com" {
		host = "meegle.com"
	}
	if address.Scheme != "https" || address.User != nil || (address.Port() != "" && address.Port() != "443") ||
		host != "project.feishu.cn" && host != "project.larksuite.com" && host != "meegle.com" {
		return space{}, fault("invalid-settings", "空间地址应以 https://project.feishu.cn、https://project.larksuite.com 或 https://meegle.com 开头")
	}
	parts := strings.FieldsFunc(address.EscapedPath(), func(r rune) bool { return r == '/' })
	if len(parts) > 0 && parts[0] == "meego" {
		parts = parts[1:]
	}
	if len(parts) == 0 || !spaceName.MatchString(parts[0]) || slices.Contains([]string{
		"b", "workbench", "list", "setting", "settings", "chart", "user-gantt", "userGantt",
		"multiProjectView", "project-overview", "mcp_server", "open_api", "goapi",
	}, parts[0]) {
		return space{}, fault("invalid-settings", "地址里找不到空间，请在空间里打开任意页面再复制地址")
	}
	return space{Host: host, Name: parts[0]}, nil
}

func itemID(value string) (string, error) {
	text := strings.TrimSpace(value)
	if parts := urlItemID.FindStringSubmatch(text); parts != nil {
		return parts[1], nil
	}
	id := strings.TrimPrefix(text, "#")
	if numericID.MatchString(id) {
		return id, nil
	}
	return "", fault("not-found", "请输入工作项 ID 或工作项详情页的地址")
}

func normalizeSettings(values map[string]string) (map[string]string, error) {
	project, err := parseSpace(values["space"])
	if err != nil {
		return nil, err
	}
	keys := values["types"]
	if keys == "" {
		keys = "story,issue"
	}
	var types []string
	for part := range strings.SplitSeq(keys, ",") {
		key := strings.TrimSpace(part)
		if key == "" || slices.Contains(types, key) {
			continue
		}
		if !typeKey.MatchString(key) || len(types) == 10 {
			return nil, fault("invalid-settings", "请填写 1 到 10 个工作项类型 key，用逗号分隔，例如 story,issue")
		}
		types = append(types, key)
	}
	if len(types) == 0 {
		return nil, fault("invalid-settings", "请填写 1 到 10 个工作项类型 key，用逗号分隔，例如 story,issue")
	}
	filter := strings.Join(strings.Fields(values["filter"]), " ")
	if filter == "" || filter == oldFilter {
		filter = defaultFilter
	}
	if mqlReserved.MatchString(mqlQuoted.ReplaceAllString(filter, "")) {
		return nil, fault("invalid-settings", "筛选条件只写 WHERE 后面的部分，不要包含 SELECT、FROM、ORDER BY 或 LIMIT")
	}
	if source.ClipText(filter, 2000) != filter {
		return nil, fault("invalid-settings", "筛选条件太长")
	}
	return map[string]string{"space": project.address(), "types": strings.Join(types, ","), "filter": filter}, nil
}

type meeglePlugin struct{ http *http.Client }

func (provider meeglePlugin) Invoke(ctx context.Context, operation pluginv1.Operation, data json.RawMessage, host plugin.Host) (json.RawMessage, error) {
	var request plugin.SourceRequest
	if json.Unmarshal(data, &request) != nil || request.Source != "meegle" {
		return nil, fault("request-failed", "invalid Meegle source request")
	}
	switch operation {
	case pluginv1.Operation_OPERATION_NORMALIZE_SETTINGS:
		settings, err := normalizeSettings(request.Settings)
		if err != nil {
			return nil, err
		}
		return json.Marshal(settings)
	case pluginv1.Operation_OPERATION_NORMALIZE_KEY:
		id, err := itemID(request.Key)
		if err != nil {
			return nil, err
		}
		return json.Marshal(id)
	case pluginv1.Operation_OPERATION_ENV_CREDENTIAL:
		if token := os.Getenv("HELICOPLUGIN_MEEGLE_TOKEN"); token != "" {
			return json.Marshal(plugin.TokenCredential(strings.TrimSpace(token)))
		}
		return json.RawMessage("null"), nil
	}

	project, err := parseSpace(request.Settings["space"])
	if err != nil {
		return nil, err
	}
	if operation == pluginv1.Operation_OPERATION_LOGIN {
		return provider.login(ctx, host, project.Host)
	}
	token := request.Credential.Payload["token"]
	boundHost := request.Credential.Payload["host"]
	if request.Credential.Kind != "token" || token == "" {
		return nil, fault("not-configured", "请先登录飞书项目")
	}
	if boundHost != "" && boundHost != project.Host {
		return nil, fault("not-configured", "空间换了站点，请重新登录")
	}
	session := mcpSession{host: project.Host, token: token, client: provider.http}
	var result any
	switch operation {
	case pluginv1.Operation_OPERATION_LIST:
		settings, err := normalizeSettings(request.Settings)
		if err != nil {
			return nil, err
		}
		result, err = session.list(ctx, project, strings.Split(settings["types"], ","), settings["filter"])
		if err != nil {
			return nil, err
		}
	case pluginv1.Operation_OPERATION_FETCH:
		id, err := itemID(request.Key)
		if err != nil {
			return nil, err
		}
		result, err = session.issue(ctx, project, id)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fault("request-failed", "unsupported Meegle source operation")
	}
	return json.Marshal(result)
}

func (provider meeglePlugin) login(ctx context.Context, host plugin.Host, hostname string) (json.RawMessage, error) {
	retry := ""
	for attempt := 0; attempt < 3; attempt++ {
		prompt := map[string]any{
			"kind": "secret", "label": "MCP Token", "placeholder": "m-…",
			"hint": "在 MCP 配置页打开个人偏好里的 MCP 开关，数据权限勾选「允许查看数据信息」。然后复制 Token。",
			"link": map[string]any{
				"url": configPage(hostname), "label": "打开 MCP 配置页",
				"translations": map[string]any{"en": map[string]string{"label": "Open MCP settings"}},
			},
			"translations": map[string]any{"en": map[string]string{
				"label": "MCP token", "hint": "On the MCP settings page, turn on MCP in your personal preferences and allow viewing data. Then copy the token.",
			}},
		}
		if retry != "" {
			prompt["error"] = retry
		}
		body, err := json.Marshal(prompt)
		if err != nil {
			return nil, err
		}
		reply, err := host.Prompt(ctx, body)
		if err != nil {
			return nil, err
		}
		var token *string
		if json.Unmarshal(reply, &token) != nil || token == nil {
			return nil, fault("login-cancelled", "飞书项目登录取消")
		}
		*token = strings.TrimSpace(*token)
		if !tokenPattern.MatchString(*token) {
			retry = "Token 应以 m- 开头，请从 MCP 配置页复制"
			continue
		}
		session := mcpSession{host: hostname, token: *token, client: provider.http}
		account, err := session.account(ctx)
		if err == nil {
			credential := plugin.TokenCredential(*token)
			credential.Payload["host"] = hostname
			return json.Marshal(map[string]any{"credential": credential, "account": account})
		}
		var problem *plugin.Problem
		if !errors.As(err, &problem) || problem.Code != "auth-failed" || attempt == 2 {
			return nil, err
		}
		retry = problem.Message
	}
	return nil, fault("auth-failed", "飞书项目登录失败")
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
	plugin.Serve(plugin.Identity{ID: manifest.ID, Version: manifest.Version, Sources: []string{"meegle"}}, meeglePlugin{http: client})
}
