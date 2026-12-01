package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/base"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/commonmark"

	"github.com/run-bigpig/helico-plugins/sdk/plugin"
	"github.com/run-bigpig/helico-plugins/sdk/source"
)

const malformedRow = "禅道返回了无法识别的数据，请确认使用 RESTful API v1"

type issueRow struct {
	ID, Pri, AssignedTo, Deleted, Actions  json.RawMessage
	Name, Title, Desc, Steps, Spec, Verify *string
	Status                                 string
	LastEditedDate, EditedDate, OpenedDate *string
}

var (
	titles     = map[string]string{"task": "任务", "bug": "Bug", "story": "需求"}
	statusName = map[string]map[string]string{
		"task":  {"wait": "未开始", "doing": "进行中", "done": "已完成", "pause": "已暂停", "cancel": "已取消", "closed": "已关闭"},
		"bug":   {"active": "激活", "resolved": "已解决", "closed": "已关闭"},
		"story": {"draft": "草稿", "reviewing": "评审中", "active": "激活", "changing": "变更中", "closed": "已关闭"},
	}
	markdownConverter = converter.NewConverter(converter.WithPlugins(base.NewBasePlugin(),
		commonmark.NewCommonmarkPlugin(commonmark.WithHeadingStyle(commonmark.HeadingStyleATX),
			commonmark.WithCodeBlockFence("```"), commonmark.WithBulletListMarker("*"), commonmark.WithEmDelimiter("_"))))
)

func account(raw json.RawMessage) string {
	var name string
	if json.Unmarshal(raw, &name) == nil {
		return name
	}
	var person struct{ Account string }
	_ = json.Unmarshal(raw, &person)
	return person.Account
}

func first(values ...*string) string {
	for _, value := range values {
		if value != nil {
			return *value
		}
	}
	return ""
}

func category(kind, state string) string {
	switch state {
	case "closed", "cancel", "canceled", "done":
		return "done"
	case "resolved":
		if kind == "bug" {
			return "done"
		}
	case "doing", "pause", "changing", "developing", "testing":
		return "doing"
	case "wait", "active", "draft", "reviewing", "changed":
		return "todo"
	}
	return "unknown"
}

func (row issueRow) summary(kind, id, baseURL string) source.Issue {
	title := first(row.Name, row.Title)
	if row.Name == nil && row.Title == nil {
		title = titles[kind] + " " + id
	}
	status := statusName[kind][row.Status]
	if status == "" {
		status = row.Status
	}
	issue := source.Issue{
		Key: kind + "-" + id, Title: source.ClipText(title, 200),
		URL:    strings.TrimSuffix(baseURL, "api.php/v1") + "index.php?m=" + kind + "&f=view&" + kind + "ID=" + id,
		Status: source.ClipText(status, 100), StatusCategory: category(kind, row.Status), Type: titles[kind],
		UpdatedAt: date(first(row.LastEditedDate, row.EditedDate, row.OpenedDate)),
	}
	if priority := getNumber(row.Pri); priority != "" && priority != "0" {
		value := source.ClipText("P"+priority, 100)
		issue.Priority = &value
	}
	return issue
}

func scopeTooLarge(kind string) error {
	if kind == "task" {
		return fault("bad-query", "执行下任务过多，请把「指派给」设为 @me，或把状态范围设为「未完成」")
	}
	return fault("bad-query", "同步范围过大或分页异常，请缩小产品范围")
}

func (client apiClient) list(ctx context.Context, settings map[string]string) ([]source.Issue, error) {
	kind, scope, owner := settings["kind"], settings["scopeId"], settings["assignee"]
	status := ""
	mine := false
	if owner == "@me" || kind == "task" && owner != "" {
		current, err := client.profile(ctx)
		if err != nil {
			return nil, err
		}
		if owner == "@me" {
			owner = current.Account
		}
		mine = kind == "task" && owner != "" && owner == current.Account
	}
	endpoint := "/products/" + scope + "/" + items[kind]
	if kind == "task" {
		endpoint = "/executions/" + scope + "/tasks"
		if mine {
			status = "&status=assignedtome"
		} else if settings["state"] != "all" {
			status = "&status=undone"
		}
	}
	seen := map[string]bool{}
	result := []source.Issue{}
	deadline := time.Now().Add(15 * time.Second)
	for page := 1; page <= 20; page++ {
		if page > 1 && time.Now().After(deadline) {
			return nil, scopeTooLarge(kind)
		}
		address := fmt.Sprintf("%s?page=%d&limit=100&order=id_desc%s", endpoint, page, status)
		var reply map[string]json.RawMessage
		if err := client.get(ctx, address, &reply); err != nil {
			return nil, err
		}
		index, pOK := number(reply["page"])
		limit, lOK := number(reply["limit"])
		total, tOK := number(reply["total"])
		var rows []issueRow
		if !pOK || !lOK || !tOK || index != page || limit <= 0 || total < 0 ||
			json.Unmarshal(reply[items[kind]], &rows) != nil || rows == nil {
			return nil, fault("request-failed", "禅道返回了无效的分页信息")
		}
		for _, row := range rows {
			id := getNumber(row.ID)
			if !positive.MatchString(id) || row.Status == "" {
				return nil, fault("request-failed", malformedRow)
			}
			if seen[id] {
				continue
			}
			seen[id] = true
			deleted := string(row.Deleted)
			if deleted == "true" || deleted == "1" || deleted == `"1"` || owner != "" && !mine && account(row.AssignedTo) != owner {
				continue
			}
			issue := row.summary(kind, id, client.base)
			if settings["state"] == "all" || issue.StatusCategory != "done" {
				result = append(result, issue)
			}
		}
		if len(result) >= 200 || total == 0 || page >= 1+(total-1)/limit {
			break
		}
		if len(rows) == 0 || page == 20 {
			return nil, scopeTooLarge(kind)
		}
	}
	slices.SortStableFunc(result, func(a, b source.Issue) int {
		return cmp.Compare(timestamp(b.UpdatedAt), timestamp(a.UpdatedAt))
	})
	return result[:min(200, len(result))], nil
}

func timestamp(value *int64) int64 {
	if value != nil {
		return *value
	}
	return 0
}

type action struct {
	ID, Actor     json.RawMessage
	Comment, Date string
	identity      string
}

func parseActions(data json.RawMessage) ([]action, error) {
	switch {
	case len(data) == 0 || bytes.Equal(data, []byte("null")):
		return nil, nil
	case data[0] == '[':
		var actions []action
		err := json.Unmarshal(data, &actions)
		return actions, err
	}
	reader := json.NewDecoder(bytes.NewReader(data))
	token, err := reader.Token()
	if err != nil || token != json.Delim('{') {
		return nil, fault("request-failed", malformedRow)
	}
	var actions []action
	for reader.More() {
		key, err := reader.Token()
		if err != nil {
			return nil, err
		}
		var entry action
		if err := reader.Decode(&entry); err != nil {
			return nil, err
		}
		entry.identity, _ = key.(string)
		actions = append(actions, entry)
	}
	_, err = reader.Token()
	slices.SortStableFunc(actions, func(a, b action) int {
		aID, aErr := strconv.ParseUint(a.identity, 10, 32)
		bID, bErr := strconv.ParseUint(b.identity, 10, 32)
		switch {
		case aErr == nil && bErr == nil:
			return cmp.Compare(aID, bID)
		case aErr == nil:
			return -1
		case bErr == nil:
			return 1
		default:
			return 0
		}
	})
	return actions, err
}

func toMarkdown(source string) string {
	result, err := markdownConverter.ConvertString(source)
	if err != nil {
		return ""
	}
	return result
}

func (entry action) comment(address string) (plugin.Comment, bool) {
	identity := getNumber(entry.ID)
	if identity == "" {
		identity = entry.identity
	}
	when := date(entry.Date)
	if identity == "" || when == nil || *when < 0 {
		return plugin.Comment{}, false
	}
	body := toMarkdown(entry.Comment)
	text := source.ClipText(body, 50_000)
	return plugin.Comment{ID: identity, Author: account(entry.Actor), CreatedAt: *when,
		URL: address, Markdown: text, Truncated: body != text}, true
}

func (client apiClient) row(ctx context.Context, kind, id string) (issueRow, error) {
	var row issueRow
	if err := client.get(ctx, "/"+items[kind]+"/"+id, &row); err != nil {
		return issueRow{}, err
	}
	if getNumber(row.ID) != id || row.Status == "" {
		return issueRow{}, fault("request-failed", "禅道返回的事项编号不匹配")
	}
	return row, nil
}

type issueDetail struct {
	source.Issue
	Markdown     string               `json:"markdown"`
	CommentState *plugin.CommentState `json:"commentState,omitempty"`
}

func (client apiClient) issue(ctx context.Context, kind, id string) (issueDetail, error) {
	row, err := client.row(ctx, kind, id)
	if err != nil {
		return issueDetail{}, err
	}
	issue := row.summary(kind, id, client.base)
	description := first(row.Desc)
	if kind == "bug" {
		description = first(row.Steps)
	} else if kind == "story" {
		description = first(row.Spec, row.Desc)
	}
	sections := []string{"# " + issue.Key + " " + issue.Title, "状态：" + issue.Status, "指派给：" + account(row.AssignedTo), toMarkdown(description)}
	if verify := first(row.Verify); verify != "" {
		sections = append(sections, "## 验收标准", toMarkdown(verify))
	}
	actions, err := parseActions(row.Actions)
	if err != nil {
		return issueDetail{}, fault("request-failed", malformedRow)
	}
	actions = slices.DeleteFunc(actions, func(entry action) bool { return strings.TrimSpace(entry.Comment) == "" })
	slices.SortStableFunc(actions, func(a, b action) int { return cmp.Compare(timestamp(date(a.Date)), timestamp(date(b.Date))) })
	if len(actions) > 0 {
		sections = append(sections, "## 最近评论")
		for _, entry := range actions[max(0, len(actions)-20):] {
			sections = append(sections, "### "+account(entry.Actor)+" · "+entry.Date+"\n\n"+toMarkdown(entry.Comment))
		}
	}
	result := issueDetail{Issue: issue, Markdown: source.ClipText(strings.Join(sections, "\n\n"), 50_000)}
	if comments, valid := collectComments(actions, issue.URL); valid {
		state := plugin.LatestCommentState(comments)
		result.CommentState = &state
	}
	return result, nil
}

func collectComments(actions []action, address string) ([]plugin.Comment, bool) {
	comments := []plugin.Comment{}
	for _, entry := range actions {
		if strings.TrimSpace(entry.Comment) == "" {
			continue
		}
		comment, valid := entry.comment(address)
		if !valid {
			return nil, false
		}
		comments = append(comments, comment)
	}
	return comments, true
}

func (client apiClient) comments(ctx context.Context, kind, id string, checkpoint plugin.CommentCheckpoint, continuation string) (plugin.CommentPage, error) {
	row, err := client.row(ctx, kind, id)
	if err != nil {
		return plugin.CommentPage{}, err
	}
	actions, err := parseActions(row.Actions)
	if err != nil {
		return plugin.CommentPage{}, fault("request-failed", malformedRow)
	}
	comments, ok := collectComments(actions, row.summary(kind, id, client.base).URL)
	if !ok {
		return plugin.CommentPage{}, fault("request-failed", "禅道没有返回稳定的评论标识，只能更新原文快照")
	}
	return plugin.PaginateComments(comments, checkpoint, continuation)
}
