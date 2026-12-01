package main

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/run-bigpig/helico-plugins/sdk/plugin"
	"github.com/run-bigpig/helico-plugins/sdk/source"
)

type pageInfo struct {
	HasNextPage bool
	EndCursor   string
}

type issueRow struct {
	Identifier, Title, URL, UpdatedAt, PriorityLabel string
	Priority                                         int
	State                                            struct{ Name, Type string }
	Labels                                           struct{ Nodes []struct{ Name string } }
}

var bugLabel = regexp.MustCompile(`(?i)^(bug|defect|缺陷)$`)

func (row issueRow) summary() source.Issue {
	issue := source.Issue{
		Key: row.Identifier, Title: source.ClipText(row.Title, 200), URL: row.URL, Status: row.State.Name,
		StatusCategory: "unknown", Type: "Issue", UpdatedAt: date(row.UpdatedAt),
	}
	switch row.State.Type {
	case "triage", "backlog", "unstarted":
		issue.StatusCategory = "todo"
	case "started":
		issue.StatusCategory = "doing"
	case "completed", "canceled", "duplicate":
		issue.StatusCategory = "done"
	}
	if row.Priority != 0 {
		priority := source.ClipText(row.PriorityLabel, 100)
		issue.Priority = &priority
	}
	for _, label := range row.Labels.Nodes {
		if bugLabel.MatchString(label.Name) {
			issue.Type = "Bug"
			break
		}
	}
	return issue
}

func (client apiClient) list(ctx context.Context, settings map[string]string) ([]source.Issue, error) {
	filter := map[string]any{}
	equal := func(field, value string) map[string]any { return map[string]any{field: map[string]string{"eq": value}} }
	if team := settings["team"]; team != "" {
		filter["team"] = equal("key", team)
	}
	if project := settings["project"]; project != "" {
		filter["project"] = equal("id", project)
	}
	if assignee := settings["assignee"]; assignee == "@me" {
		viewer, err := client.viewer(ctx)
		if err != nil {
			return nil, err
		}
		filter["assignee"] = equal("id", viewer.ID)
	} else if assignee != "" {
		filter["assignee"] = equal("email", assignee)
	}
	if settings["state"] != "all" {
		filter["state"] = map[string]any{"type": map[string][]string{"nin": {"completed", "canceled", "duplicate"}}}
	}
	var after *string
	seen := map[string]bool{}
	indexes := map[string]int{}
	issues := []source.Issue{}
	for range 4 {
		var result struct {
			Issues struct {
				Nodes    []issueRow
				PageInfo pageInfo
			}
		}
		if err := client.query(ctx, listQuery, map[string]any{"filter": filter, "after": after}, &result); err != nil {
			return nil, err
		}
		if result.Issues.Nodes == nil {
			return nil, fault("request-failed", "Linear 返回了无法识别的事项")
		}
		for _, row := range result.Issues.Nodes {
			issue := row.summary()
			if !issue.Valid() {
				return nil, fault("request-failed", "Linear 返回了无法识别的事项")
			}
			if index, found := indexes[issue.Key]; found {
				issues[index] = issue
			} else {
				indexes[issue.Key] = len(issues)
				issues = append(issues, issue)
			}
		}
		if !result.Issues.PageInfo.HasNextPage {
			break
		}
		cursor := result.Issues.PageInfo.EndCursor
		if cursor == "" || seen[cursor] {
			return nil, fault("request-failed", "Linear 返回了无效的分页游标")
		}
		seen[cursor] = true
		after = &cursor
	}
	return issues[:min(200, len(issues))], nil
}

type commentRow struct {
	ID, Body, URL, CreatedAt, UpdatedAt string
	User                                *person
}

func author(user *person, fallback string) string {
	if user != nil {
		return user.Name
	}
	return fallback
}

func (row commentRow) structured(address string) (plugin.Comment, bool) {
	created := date(row.CreatedAt)
	if row.URL != "" {
		address = row.URL
	}
	if created == nil || *created < 0 || row.ID == "" || !source.WebURL(address, 4000) {
		return plugin.Comment{}, false
	}
	body := source.ClipText(row.Body, 50_000)
	return plugin.Comment{ID: row.ID, CreatedAt: *created, UpdatedAt: date(row.UpdatedAt), Author: author(row.User, ""),
		URL: address, Markdown: body, Truncated: body != row.Body}, true
}

type detail struct {
	source.Issue
	Markdown     string               `json:"markdown"`
	CommentState *plugin.CommentState `json:"commentState,omitempty"`
}

func (client apiClient) issue(ctx context.Context, key string) (detail, error) {
	var result struct {
		Issue *struct {
			issueRow
			Description       string
			Creator, Assignee *person
			Comments          struct{ Nodes []commentRow }
		}
	}
	if err := client.query(ctx, detailQuery, map[string]any{"id": key}, &result); err != nil {
		return detail{}, err
	}
	issue := result.Issue
	if issue == nil {
		return detail{}, fault("not-found", "Linear 中没有 "+key)
	}
	if !strings.EqualFold(issue.Identifier, key) || !issue.summary().Valid() {
		return detail{}, fault("request-failed", "Linear 返回的事项编号或详情不匹配")
	}
	labels := []string{}
	for _, label := range issue.Labels.Nodes {
		labels = append(labels, label.Name)
	}
	sections := []string{
		"# " + issue.Identifier + " " + issue.Title, "状态：" + issue.State.Name, "创建人：" + author(issue.Creator, ""),
		"指派给：" + author(issue.Assignee, ""), "标签：" + strings.Join(labels, "、"),
		"", issue.Description, "", "## 最近评论（最多 20 条）",
	}
	ordered := slices.Clone(issue.Comments.Nodes)
	slices.SortStableFunc(ordered, func(a, b commentRow) int { return cmp.Compare(commentTime(a.CreatedAt), commentTime(b.CreatedAt)) })
	all := make([]plugin.Comment, 0, len(ordered))
	for _, comment := range ordered {
		sections = append(sections, fmt.Sprintf("### %s · %s\n\n%s", author(comment.User, "Unknown"), comment.CreatedAt, comment.Body))
		if structured, ok := comment.structured(issue.URL); ok {
			all = append(all, structured)
		}
	}
	value := detail{Issue: issue.summary(), Markdown: source.ClipText(strings.Join(sections, "\n\n"), 50_000)}
	if len(all) == len(ordered) {
		state := plugin.LatestCommentState(all)
		if len(all) == 20 && all[0].CreatedAt == state.Checkpoint.CreatedAt {
			full, err := client.comments(ctx, key, plugin.CommentCheckpoint{CreatedAt: state.Checkpoint.CreatedAt}, "")
			if err != nil {
				return detail{}, err
			}
			state.Checkpoint = full.Checkpoint
		}
		value.CommentState = &state
	}
	return value, nil
}

func commentTime(value string) int64 {
	if time := date(value); time != nil {
		return *time
	}
	return 0
}

func (client apiClient) comments(ctx context.Context, key string, checkpoint plugin.CommentCheckpoint, continuation string) (plugin.CommentPage, error) {
	var after *string
	seen := map[string]bool{}
	var comments []plugin.Comment
	for {
		var result struct {
			Issue *struct {
				Identifier, URL string
				Comments        struct {
					Nodes    []commentRow
					PageInfo pageInfo
				}
			}
		}
		if err := client.query(ctx, commentsQuery, map[string]any{"id": key, "after": after}, &result); err != nil {
			return plugin.CommentPage{}, err
		}
		if result.Issue == nil || !strings.EqualFold(result.Issue.Identifier, key) {
			return plugin.CommentPage{}, fault("not-found", "Linear issue not found")
		}
		page := result.Issue.Comments
		beforeCheckpoint := false
		for _, row := range page.Nodes {
			comment, ok := row.structured(result.Issue.URL)
			if !ok {
				return plugin.CommentPage{}, fault("request-failed", "Linear 返回了无法识别的评论")
			}
			comments = append(comments, comment)
			beforeCheckpoint = beforeCheckpoint || comment.CreatedAt < checkpoint.CreatedAt
		}
		if !page.PageInfo.HasNextPage || beforeCheckpoint {
			break
		}
		cursor := page.PageInfo.EndCursor
		if cursor == "" || seen[cursor] || len(page.Nodes) == 0 || len(seen) >= 1000 {
			return plugin.CommentPage{}, fault("request-failed", "invalid Linear comment pagination")
		}
		seen[cursor] = true
		after = &cursor
	}
	return plugin.PaginateComments(comments, checkpoint, continuation)
}
