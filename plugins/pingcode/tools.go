package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/run-bigpig/helico-plugins/sdk/plugin"
	"github.com/run-bigpig/helico-plugins/sdk/source"
)

func (client apiClient) toolScopes(ctx context.Context) ([]plugin.ToolScope, error) {
	projects, err := client.projects(ctx)
	if err != nil {
		return nil, err
	}
	result := []plugin.ToolScope{}
	for _, project := range projects {
		if slices.Contains(client.projectIDs, project.ID) {
			result = append(result, plugin.ToolScope{ID: project.ID, Name: source.ClipText(project.label(), 200)})
		}
	}
	return result, nil
}

func (client apiClient) callTool(ctx context.Context, request plugin.ToolRequest) (plugin.ToolResult, error) {
	item, err := client.workItem(ctx, request.Key, false)
	if err != nil {
		return plugin.ToolResult{}, err
	}
	if request.OperationID == "" || request.ScopeID != item.Project.ID || !itemKey.MatchString(item.ID) {
		return plugin.ToolResult{}, fault("write-forbidden", "当前工作项不在允许写入的 PingCode 项目中")
	}
	var arguments struct{ Body, State, Assignee string }
	if json.Unmarshal(request.Arguments, &arguments) != nil {
		return plugin.ToolResult{}, fault("invalid-arguments", "无效的 PingCode 工具参数")
	}
	switch request.Tool {
	case "add_comment":
		return client.addComment(ctx, item, arguments.Body)
	case "set_state":
		return client.setState(ctx, item, arguments.State)
	case "set_assignee":
		return client.setAssignee(ctx, item, arguments.Assignee)
	default:
		return plugin.ToolResult{}, fault("tool-unavailable", "PingCode 不支持该工具")
	}
}

func (client apiClient) addComment(ctx context.Context, item workItem, body string) (plugin.ToolResult, error) {
	if strings.TrimSpace(body) == "" || source.ClipText(body, commentTextLimit) != body {
		return plugin.ToolResult{}, fault("invalid-arguments", "评论正文不能为空或超过 8000 个字符")
	}
	var reply struct{ ID string }
	if err := client.write(ctx, http.MethodPost, commentsPath, map[string]string{
		"principal_type": "workitem", "principal_id": item.ID, "content": body,
	}, &reply); err != nil {
		return plugin.ToolResult{}, err
	}
	if !itemKey.MatchString(reply.ID) {
		return plugin.ToolResult{}, unknownWrite()
	}
	return toolResult("已发表 PingCode 评论", map[string]string{"commentId": reply.ID, "url": item.HTMLURL})
}

type toolChoice struct {
	ID, Name, Alias string
}

func selectToolChoice(input, label string, options []toolChoice) (toolChoice, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return toolChoice{}, fault("invalid-arguments", "请填写"+label)
	}
	var matches []toolChoice
	for _, option := range options {
		if input == option.ID {
			return option, nil
		}
		if strings.EqualFold(input, option.Name) || strings.EqualFold(input, option.Alias) {
			matches = append(matches, option)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	message := "找不到" + label + "。"
	if len(matches) > 1 {
		message = "有多个匹配的" + label + "，请选定后用括号内标识再次调用。"
		options = matches
	}
	for _, option := range options[:min(len(options), 12)] {
		message += "\n" + option.Name + "（" + option.ID + "）"
		if option.Alias != "" && option.Alias != option.Name {
			message += " @" + option.Alias
		}
	}
	return toolChoice{}, fault("choice-required", message)
}

func (client apiClient) setState(ctx context.Context, item workItem, requested string) (plugin.ToolResult, error) {
	var options []toolChoice
	query := url.Values{"project_id": {item.Project.ID}, "workitem_type_id": {item.Type.ID}}
	err := eachPage(ctx, client, "/pjm/workitem/workitem_states", query, func(rows []named) error {
		for _, row := range rows {
			if itemKey.MatchString(row.ID) && strings.TrimSpace(row.Name) != "" {
				options = append(options, toolChoice{ID: row.ID, Name: source.ClipText(row.Name, 100)})
			}
		}
		return nil
	})
	if err != nil {
		return plugin.ToolResult{}, err
	}
	state, err := selectToolChoice(requested, "状态", options)
	if err != nil {
		return plugin.ToolResult{}, err
	}
	if item.State.ID == state.ID {
		return toolResult("工作项已处于该状态", map[string]string{"state": item.State.Name, "stateId": state.ID, "url": item.HTMLURL})
	}
	updated, err := client.patchItem(ctx, item, "state_id", state.ID)
	if err != nil {
		return plugin.ToolResult{}, err
	}
	return toolResult("已修改 PingCode 工作项状态", map[string]string{
		"state": updated.State.Name, "stateId": updated.State.ID, "url": item.HTMLURL,
	})
}

func (client apiClient) setAssignee(ctx context.Context, item workItem, requested string) (plugin.ToolResult, error) {
	type member struct {
		Type string
		User person
	}
	var options []toolChoice
	seen := map[string]bool{}
	path := projectsPath + "/" + url.PathEscape(item.Project.ID) + "/members"
	err := eachPage(ctx, client, path, url.Values{}, func(rows []member) error {
		for _, row := range rows {
			user := row.User
			if row.Type == "user" && itemKey.MatchString(user.ID) && !seen[user.ID] && user.label() != "" {
				options = append(options, toolChoice{ID: user.ID, Name: source.ClipText(user.label(), 100), Alias: source.ClipText(user.Name, 100)})
				seen[user.ID] = true
			}
		}
		return nil
	})
	if err != nil {
		return plugin.ToolResult{}, err
	}
	assignee, err := selectToolChoice(requested, "负责人", options)
	if err != nil {
		return plugin.ToolResult{}, err
	}
	if item.Assignee.ID == assignee.ID {
		return toolResult("工作项已分配给该负责人", map[string]string{"assignee": item.Assignee.label(), "assigneeId": assignee.ID, "url": item.HTMLURL})
	}
	updated, err := client.patchItem(ctx, item, "assignee_id", assignee.ID)
	if err != nil {
		return plugin.ToolResult{}, err
	}
	return toolResult("已修改 PingCode 工作项负责人", map[string]string{
		"assignee": updated.Assignee.label(), "assigneeId": updated.Assignee.ID, "url": item.HTMLURL,
	})
}

func (client apiClient) patchItem(ctx context.Context, item workItem, field, value string) (workItem, error) {
	var updated workItem
	err := client.write(ctx, http.MethodPatch, workitemsPath+"/"+url.PathEscape(item.ID), map[string]string{field: value}, &updated)
	if err != nil {
		return updated, err
	}
	if updated.ID != item.ID || updated.Project.ID != item.Project.ID ||
		field == "state_id" && updated.State.ID != value || field == "assignee_id" && updated.Assignee.ID != value {
		return updated, unknownWrite()
	}
	return updated, nil
}

func toolResult(message string, fields map[string]string) (plugin.ToolResult, error) {
	data, err := json.Marshal(fields)
	return plugin.ToolResult{Message: message, Data: data}, err
}

func unknownWrite() error { return fault("write-unknown", "PingCode 写入结果未知") }

func (client apiClient) write(ctx context.Context, method, path string, fields map[string]string, result any) error {
	data, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, method, client.base+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+string(client.token))
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Content-Type", "application/json")
	response, err := client.http.Do(request)
	if err != nil {
		return unknownWrite()
	}
	switch response.StatusCode {
	case http.StatusOK, http.StatusCreated:
		body, err := responseBytes(ctx, response, maxResponseBytes)
		if err != nil || json.Unmarshal(body, result) != nil {
			return unknownWrite()
		}
		return nil
	case http.StatusBadRequest, http.StatusConflict, http.StatusUnprocessableEntity:
		defer response.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		if fields["state_id"] != "" {
			return fault("state-transition-denied", "PingCode 拒绝了状态更新，请核对当前工作流允许的流转及必填字段")
		}
		return fault("write-rejected", fmt.Sprintf("PingCode 拒绝了写入参数（HTTP %d）", response.StatusCode))
	case http.StatusForbidden:
		response.Body.Close()
		return fault("forbidden", "PingCode 拒绝写入，请检查个人令牌的工作项写入作用域和当前项目权限")
	case http.StatusUnauthorized, http.StatusNotFound, http.StatusTooManyRequests:
		return apiFailure(response)
	default:
		response.Body.Close()
		return unknownWrite()
	}
}
