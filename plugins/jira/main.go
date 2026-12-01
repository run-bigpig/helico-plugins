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
	"time"

	"github.com/run-bigpig/helico-plugins/sdk/plugin"
	pluginv1 "github.com/run-bigpig/helico-plugins/sdk/plugin/v1"
)

//go:embed manifest.json
var manifestJSON []byte

const defaultJQL = "assignee = currentUser() AND statusCategory != Done ORDER BY updated DESC"

var (
	issueKey  = regexp.MustCompile(`^[A-Z][A-Z0-9_]*-[1-9][0-9]*$`)
	urlScheme = regexp.MustCompile(`(?i)^[a-z]+://`)
)

type jiraPlugin struct{ http *http.Client }

func fault(code, message string) *plugin.Problem {
	return &plugin.Problem{Code: code, Message: message}
}

func normalizeSettings(values map[string]string) (map[string]string, error) {
	address := strings.TrimSpace(values["site"])
	if !urlScheme.MatchString(address) {
		address = "https://" + address
	}
	site, err := url.Parse(address)
	if err != nil || site.Hostname() == "" {
		return nil, fault("invalid-settings", "not a site address: "+values["site"])
	}
	hostname := strings.ToLower(site.Hostname())
	if site.Scheme != "https" && !(site.Scheme == "http" && (hostname == "localhost" || hostname == "127.0.0.1")) {
		return nil, fault("invalid-settings", "the Jira site must use https")
	}
	host := strings.ToLower(site.Host)
	if (site.Scheme == "https" && site.Port() == "443") || (site.Scheme == "http" && site.Port() == "80") {
		host = strings.TrimSuffix(host, ":"+site.Port())
	}
	jql := strings.TrimSpace(values["jql"])
	if jql == "" {
		jql = defaultJQL
	}
	return map[string]string{"site": site.Scheme + "://" + host, "jql": jql}, nil
}

func basicCredential(email, token string) plugin.SourceCredential {
	return plugin.SourceCredential{Kind: "basic", Payload: map[string]string{"email": email, "token": token}}
}

func (provider jiraPlugin) Invoke(ctx context.Context, operation pluginv1.Operation, data json.RawMessage, host plugin.Host) (json.RawMessage, error) {
	var request plugin.SourceRequest
	if json.Unmarshal(data, &request) != nil || request.Source != "jira" {
		return nil, fault("request-failed", "invalid Jira source request")
	}
	switch operation {
	case pluginv1.Operation_OPERATION_NORMALIZE_KEY:
		return json.Marshal(strings.ToUpper(strings.TrimSpace(request.Key)))
	case pluginv1.Operation_OPERATION_ENV_CREDENTIAL:
		email, token := os.Getenv("HELICOPLUGIN_JIRA_EMAIL"), os.Getenv("HELICOPLUGIN_JIRA_TOKEN")
		if email != "" && token != "" {
			return json.Marshal(basicCredential(email, token))
		}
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
		return provider.login(ctx, host, settings["site"])
	}

	email, token := request.Credential.Payload["email"], request.Credential.Payload["token"]
	if request.Credential.Kind != "basic" || email == "" || token == "" {
		return nil, fault("not-configured", "the saved Jira credential is incomplete; sign in again")
	}
	client := &apiClient{site: settings["site"], email: email, token: token, http: provider.http}
	var result any
	switch operation {
	case pluginv1.Operation_OPERATION_LIST:
		result, err = client.search(ctx, settings["jql"])
	case pluginv1.Operation_OPERATION_FETCH:
		result, err = client.fetch(ctx, request.Key, request.Images == nil || *request.Images)
	case pluginv1.Operation_OPERATION_COMMENTS:
		result, err = client.commentChanges(ctx, request.Key, request.Checkpoint, request.Continuation)
	case pluginv1.Operation_OPERATION_IMAGE:
		var body []byte
		body, err = client.download(ctx, request.ID, maxAttachmentBytes)
		result = imageData{Base64: body}
	default:
		return nil, fault("request-failed", "unsupported Jira source operation")
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

func (provider jiraPlugin) login(ctx context.Context, host plugin.Host, site string) (json.RawMessage, error) {
	email := ""
	for attempt := 1; attempt <= 3; attempt++ {
		english := map[string]string{"label": "Sign-in email"}
		form := map[string]any{
			"kind": "text", "label": "登录邮箱", "placeholder": "you@company.com",
			"translations": map[string]any{"en": english},
		}
		if email != "" {
			form["defaultValue"] = email
		}
		if attempt > 1 {
			form["error"] = "邮箱或 API token 不对，请重新输入"
			english["error"] = "Email or API token is invalid. Try again"
		}
		var err error
		email, err = prompt(ctx, host, form)
		if err != nil {
			return nil, err
		}
		token, err := prompt(ctx, host, map[string]any{
			"kind": "secret", "label": "API token",
			"hint":         "同步只需要读权限。token 只保存在本机，不会交给 Agent。",
			"translations": map[string]any{"en": map[string]string{"hint": "Read permission is enough for syncing. Your token stays on this computer and is never shared with Agents."}},
			"link": map[string]any{
				"url":          "https://id.atlassian.com/manage-profile/security/api-tokens",
				"label":        "在 Atlassian 账号设置里创建",
				"translations": map[string]any{"en": map[string]string{"label": "Create in Atlassian account settings"}},
			},
		})
		if err != nil {
			return nil, err
		}
		client := &apiClient{site: site, email: email, token: token, http: provider.http}
		var account struct{ DisplayName *string }
		err = client.get(ctx, "/rest/api/3/myself", &account)
		if err == nil {
			if account.DisplayName == nil {
				return nil, fault("request-failed", "unexpected reply from Jira")
			}
			return json.Marshal(map[string]any{"credential": basicCredential(email, token), "account": *account.DisplayName})
		}
		var problem *plugin.Problem
		if !errors.As(err, &problem) || problem.Code != "auth-failed" || attempt == 3 {
			return nil, err
		}
	}
	return nil, fault("auth-failed", "Jira 登录失败")
}

func prompt(ctx context.Context, host plugin.Host, form any) (string, error) {
	body, err := json.Marshal(form)
	if err != nil {
		return "", err
	}
	reply, err := host.Prompt(ctx, body)
	if err != nil {
		return "", err
	}
	var value *string
	if json.Unmarshal(reply, &value) != nil || value == nil {
		return "", fault("login-cancelled", "Jira 登录取消")
	}
	return strings.TrimSpace(*value), nil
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
	plugin.Serve(plugin.Identity{ID: manifest.ID, Version: manifest.Version, Sources: []string{"jira"}}, jiraPlugin{http: client})
}
