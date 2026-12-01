package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"

	"github.com/run-bigpig/helico-plugins/sdk/plugin"
	pluginv1 "github.com/run-bigpig/helico-plugins/sdk/plugin/v1"
)

//go:embed manifest.json
var manifestJSON []byte

const defaultQuery = "assignee:@me is:open"

type githubPlugin struct {
	base string
	http *http.Client
}

func (provider githubPlugin) Invoke(ctx context.Context, operation pluginv1.Operation, raw json.RawMessage, host plugin.Host) (json.RawMessage, error) {
	var request plugin.SourceRequest
	if json.Unmarshal(raw, &request) != nil || request.Source != "github" {
		return nil, fault("request-failed", "invalid GitHub source request")
	}
	switch operation {
	case pluginv1.Operation_OPERATION_NORMALIZE_SETTINGS:
		query := strings.Join(strings.Fields(request.Settings["query"]), " ")
		if query == "" {
			query = defaultQuery
		}
		return json.Marshal(map[string]string{"query": query})
	case pluginv1.Operation_OPERATION_NORMALIZE_KEY:
		return json.Marshal(strings.TrimSpace(request.Key))
	case pluginv1.Operation_OPERATION_ENV_CREDENTIAL:
		token := os.Getenv("HELICOPLUGIN_GITHUB_TOKEN")
		if token == "" {
			return json.RawMessage("null"), nil
		}
		return json.Marshal(plugin.TokenCredential(token))
	case pluginv1.Operation_OPERATION_LOGIN:
		return provider.login(ctx, host)
	}
	token := request.Credential.Payload["token"]
	if request.Credential.Kind != "token" || token == "" {
		return nil, fault("not-configured", "the saved GitHub credential is incomplete; sign in again")
	}
	client := apiClient{token: token, base: provider.base, http: provider.http}
	var result any
	var err error
	switch operation {
	case pluginv1.Operation_OPERATION_LIST:
		query := request.Settings["query"]
		if query == "" {
			query = defaultQuery
		}
		result, err = client.search(ctx, query)
	case pluginv1.Operation_OPERATION_FETCH:
		result, err = client.fetchIssue(ctx, request.Key, request.Images == nil || *request.Images)
	case pluginv1.Operation_OPERATION_COMMENTS:
		result, err = client.comments(ctx, request.Key, request.Checkpoint, request.Continuation)
	case pluginv1.Operation_OPERATION_IMAGE:
		result, err = client.commentImage(ctx, request.Key, request.ID)
	default:
		return nil, fault("request-failed", "unsupported GitHub source operation")
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

func (provider githubPlugin) login(ctx context.Context, host plugin.Host) (json.RawMessage, error) {
	for attempt := 1; attempt <= 3; attempt++ {
		translations := map[string]string{
			"hint": "Needs access to your account and issues in accessible repositories. Your token stays on this computer and is never shared with Agents.",
		}
		prompt := map[string]any{
			"kind": "secret", "label": "Personal access token",
			"hint":         "需要读取账号和可访问仓库的 issue。token 只保存在本机，不会交给 Agent。",
			"translations": map[string]any{"en": translations},
			"link": map[string]any{"url": "https://github.com/settings/personal-access-tokens", "label": "在 GitHub 设置里创建",
				"translations": map[string]any{"en": map[string]string{"label": "Create in GitHub settings"}}},
		}
		if attempt > 1 {
			prompt["error"] = "Personal access token 不对，请重新输入"
			translations["error"] = "Personal access token is invalid. Try again"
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
			return nil, fault("login-cancelled", "no GitHub token was entered")
		}
		token = strings.TrimSpace(token)
		client := apiClient{token: token, base: provider.base, http: provider.http}
		var account githubUser
		err = client.get(ctx, "/user", "", &account)
		if err == nil && account.Login != "" {
			return json.Marshal(map[string]any{"credential": plugin.TokenCredential(token), "account": account.Login})
		}
		if err == nil {
			return nil, fault("request-failed", "GitHub did not return an account")
		}
		var issue *plugin.Problem
		if !errors.As(err, &issue) || issue.Code != "auth-failed" || attempt == 3 {
			return nil, err
		}
	}
	return nil, fault("auth-failed", "GitHub token was rejected")
}

func main() {
	var manifest struct{ ID, Version string }
	if err := json.Unmarshal(manifestJSON, &manifest); err != nil {
		panic(err)
	}
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("GitHub API redirected") },
	}
	plugin.Serve(plugin.Identity{ID: manifest.ID, Version: manifest.Version, Sources: []string{"github"}},
		githubPlugin{base: "https://api.github.com", http: client})
}
