package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/run-bigpig/helico-plugins/sdk/source"
)

const (
	pageSize       = 50
	maxItems       = 200
	maxDetailPages = 10
)

func (s *mcpSession) account(ctx context.Context) (string, error) {
	var users []struct {
		UserKey string `json:"user_key"`
		NameCN  string `json:"name_cn"`
		NameEN  string `json:"name_en"`
		Email   string
	}
	if err := s.call(ctx, "search_user_info", map[string]any{"user_keys": []string{"current_login_user()"}}, &users); err != nil {
		return "", err
	}
	if len(users) == 0 {
		return "", fault("auth-failed", "飞书项目没有返回当前用户")
	}
	user := users[0]
	return cmp.Or(user.NameCN, user.NameEN, user.Email, user.UserKey, "飞书项目用户"), nil
}

type itemType struct {
	TypeKey string `json:"type_key"`
	APIName string `json:"api_name"`
	Name    string
}

func (s *mcpSession) list(ctx context.Context, project space, types []string, filter string) ([]source.Issue, error) {
	var typeResponse struct{ List []itemType }
	if err := s.call(ctx, "list_workitem_types", map[string]any{"project_key": project.Name}, &typeResponse); err != nil {
		return nil, err
	}
	known := map[string]itemType{}
	var names []string
	for _, entry := range typeResponse.List {
		if _, exists := known[entry.TypeKey]; !exists {
			names = append(names, entry.TypeKey)
		}
		known[entry.TypeKey] = entry
	}
	found := []source.Issue{}
	for _, key := range types {
		info, ok := known[key]
		if !ok {
			return nil, fault("invalid-settings", "空间里没有工作项类型「"+key+"」，可用的有："+strings.Join(names, "、"))
		}
		items, err := s.search(ctx, project, key, filter)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			days := ""
			if item.Updated != nil {
				days = source.ClipText(*item.Updated, 10)
			}
			updated := parseTime(days, time.DateOnly)
			issue := source.Issue{
				Key: item.ID, URL: project.itemURL(cmp.Or(info.APIName, key), item.ID),
				Title: source.ClipText(item.Name, 200), StatusCategory: "unknown",
				Type: source.ClipText(cmp.Or(info.Name, key), 100), UpdatedAt: updated,
				Status: "未知",
			}
			if item.Status != nil {
				issue.Status = source.ClipText(*item.Status, 100)
			}
			if item.Priority != nil {
				priority := source.ClipText(*item.Priority, 100)
				issue.Priority = &priority
			}
			found = append(found, issue)
		}
	}
	timestamp := func(value *int64) int64 {
		if value == nil {
			return 0
		}
		return *value
	}
	slices.SortStableFunc(found, func(a, b source.Issue) int {
		return cmp.Compare(timestamp(b.UpdatedAt), timestamp(a.UpdatedAt))
	})
	return found[:min(maxItems, len(found))], nil
}

func parseTime(value string, layouts ...string) *int64 {
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, value); err == nil {
			stamp := parsed.UnixMilli()
			return &stamp
		}
	}
	return nil
}

func identifier(value string) string { return "`" + value + "`" }

func buildMQL(project, kind, filter string, withPriority bool) string {
	columns := []string{"`work_item_id`", "`name`", "`work_item_status`", "`updated_at`"}
	if withPriority {
		columns = append(columns, "`priority`")
	}
	return "SELECT " + strings.Join(columns, ", ") + " FROM " + identifier(project) + "." + identifier(kind) +
		" WHERE " + filter + " ORDER BY `updated_at` DESC"
}

type mqlLabel struct{ Key, Label *string }

type mqlValue struct {
	Long   any          `json:"long_value"`
	Double *json.Number `json:"double_value"`
	String *string      `json:"string_value"`
	Bool   *bool        `json:"bool_value"`
	Label  *mqlLabel    `json:"key_label_value"`
	Labels []mqlLabel   `json:"key_label_value_list"`
}

func labelText(label mqlLabel) *string {
	if label.Label != nil {
		return label.Label
	}
	return label.Key
}

func (value *mqlValue) text() *string {
	if value == nil {
		return nil
	}
	if value.String != nil {
		return value.String
	}
	switch integer := value.Long.(type) {
	case string:
		return &integer
	case json.Number:
		text := integer.String()
		return &text
	}
	if value.Double != nil {
		text := value.Double.String()
		return &text
	}
	if value.Label != nil {
		return labelText(*value.Label)
	}
	if value.Labels != nil {
		var labels []string
		for _, part := range value.Labels {
			if label := labelText(part); label != nil && *label != "" {
				labels = append(labels, *label)
			}
		}
		if len(labels) != 0 {
			text := strings.Join(labels, "、")
			return &text
		}
		return nil
	}
	if value.Bool != nil {
		text := strconv.FormatBool(*value.Bool)
		return &text
	}
	return nil
}

type mqlItem struct {
	ID, Name                  string
	Status, Priority, Updated *string
}

type mqlGroup struct {
	Count  *int
	Groups []struct {
		ID string `json:"group_id"`
	} `json:"group_infos"`
}

type mqlRow struct {
	Fields []struct {
		Key   string
		Value *mqlValue
	} `json:"moql_field_list"`
}

type mqlPage struct {
	SessionID string `json:"session_id"`
	List      []mqlGroup
	Data      map[string][]mqlRow
}

func (page mqlPage) rows() ([]mqlItem, error) {
	items := []mqlItem{}
	for _, group := range slices.Sorted(maps.Keys(page.Data)) {
		for _, row := range page.Data[group] {
			fields := map[string]*mqlValue{}
			for _, field := range row.Fields {
				fields[field.Key] = field.Value
			}
			id := fields["work_item_id"].text()
			if id == nil || !numericID.MatchString(*id) {
				return nil, fault("request-failed", "飞书项目返回了无效的工作项 ID")
			}
			item := mqlItem{
				ID: *id, Name: "#" + *id, Status: fields["work_item_status"].text(),
				Priority: fields["priority"].text(), Updated: fields["updated_at"].text(),
			}
			if name := fields["name"].text(); name != nil {
				item.Name = *name
			}
			items = append(items, item)
		}
	}
	return items, nil
}

func (s *mcpSession) search(ctx context.Context, project space, kind, filter string) ([]mqlItem, error) {
	items, err := s.query(ctx, project, buildMQL(project.Name, kind, filter, true))
	var missing *unknownField
	if errors.As(err, &missing) && missing.field == "priority" {
		return s.query(ctx, project, buildMQL(project.Name, kind, filter, false))
	}
	return items, err
}

func (s *mcpSession) query(ctx context.Context, project space, query string) ([]mqlItem, error) {
	var first mqlPage
	if err := s.call(ctx, "search_by_mql", map[string]any{"project_key": project.Name, "mql": query}, &first); err != nil {
		return nil, err
	}
	items, err := first.rows()
	if err != nil {
		return nil, err
	}
	count, groupID := len(items), "1"
	if len(first.List) != 0 {
		group := first.List[0]
		if group.Count != nil {
			count = *group.Count
		}
		if len(group.Groups) != 0 {
			groupID = cmp.Or(group.Groups[0].ID, groupID)
		}
	}
	lastPage := min(maxItems/pageSize, (min(count, maxItems)+pageSize-1)/pageSize)
	for page := 2; page <= lastPage && first.SessionID != ""; page++ {
		var reply mqlPage
		if err := s.call(ctx, "search_by_mql", map[string]any{
			"project_key": project.Name, "session_id": first.SessionID,
			"group_pagination_list": []map[string]any{{"group_id": groupID, "page_num": page}},
		}, &reply); err != nil {
			return nil, err
		}
		next, err := reply.rows()
		if err != nil {
			return nil, err
		}
		if len(next) == 0 {
			break
		}
		items = append(items, next...)
	}
	return items, nil
}

type named struct{ Key, Name string }

type briefField struct {
	Key, Name string
	Value     any
}

type brief struct {
	Attributes *struct {
		Name string `json:"work_item_name"`
		Type struct {
			named
			APIName string `json:"api_name"`
		} `json:"work_item_type"`
		Project struct {
			named
			SimpleName string `json:"simple_name"`
		} `json:"owned_project"`
		Status  named  `json:"work_item_status"`
		Created string `json:"create_time"`
		Updated string `json:"update_time"`
		Aborted bool   `json:"is_aborted"`
		Roles   []struct {
			named
			Members []any
		} `json:"role_members"`
	} `json:"work_item_attribute"`
	Nodes      []struct{ Name string } `json:"work_item_current_node"`
	Fields     []briefField            `json:"work_item_fields"`
	Pagination struct {
		HasMore bool   `json:"has_more"`
		Next    string `json:"next_page_token"`
	}
}

func (s *mcpSession) brief(ctx context.Context, project space, id string) (brief, error) {
	var item brief
	token := ""
	seen := map[string]bool{}
	for page := 0; page < maxDetailPages; page++ {
		args := map[string]any{"project_key": project.Name, "work_item_id": id, "fields": []string{"_all"}, "page_size": 200}
		if token != "" {
			args["page_token"] = token
		}
		var part brief
		if err := s.call(ctx, "get_workitem_brief", args, &part); err != nil {
			return brief{}, err
		}
		if part.Attributes == nil {
			return brief{}, fault("request-failed", "飞书项目返回的工作项详情格式无法识别")
		}
		if page == 0 {
			item = part
		} else {
			item.Fields = append(item.Fields, part.Fields...)
		}
		token = part.Pagination.Next
		if !part.Pagination.HasMore || token == "" {
			break
		}
		if seen[token] {
			return brief{}, fault("request-failed", "飞书项目的详情分页重复")
		}
		seen[token] = true
	}
	return item, nil
}

var htmlComment = regexp.MustCompile(`(?s)<!--.*?-->`)

func cleanDescription(text string) string {
	return strings.TrimSpace(htmlComment.ReplaceAllString(text, ""))
}

func plain(value any, depth int) string {
	switch value := value.(type) {
	case string:
		return value
	case json.Number:
		return value.String()
	case bool:
		return strconv.FormatBool(value)
	}
	if depth > 2 {
		return ""
	}
	switch value := value.(type) {
	case []any:
		parts := make([]string, 0, len(value))
		for _, item := range value {
			if text := plain(item, depth+1); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "、")
	case map[string]any:
		for _, key := range []string{"label", "name_cn", "name", "name_en", "email", "value", "key", "user_key"} {
			if text := plain(value[key], depth+1); text != "" {
				return text
			}
		}
	}
	return ""
}

type issueDetail struct {
	source.Issue
	Markdown string `json:"markdown"`
}

func (s *mcpSession) issue(ctx context.Context, project space, id string) (issueDetail, error) {
	item, err := s.brief(ctx, project, id)
	if err != nil {
		return issueDetail{}, err
	}
	attributes := item.Attributes
	fields := map[string]briefField{}
	var ordered []string
	for _, field := range item.Fields {
		if _, exists := fields[field.Key]; !exists {
			ordered = append(ordered, field.Key)
		}
		fields[field.Key] = field
	}

	title := cmp.Or(attributes.Name, plain(fields["name"].Value, 0), "#"+id)
	status := source.ClipText(cmp.Or(attributes.Status.Name, attributes.Status.Key, "未知"), 100)
	priority := plain(fields["priority"].Value, 0)
	category := "unknown"
	if attributes.Aborted {
		category = "done"
	}
	project.Name = cmp.Or(attributes.Project.SimpleName, project.Name)
	kind := attributes.Type
	issue := source.Issue{
		Key: id, URL: project.itemURL(cmp.Or(kind.APIName, kind.Key, "story"), id),
		Title: source.ClipText(title, 200), Status: status, StatusCategory: category,
		Type:      source.ClipText(cmp.Or(kind.Name, kind.Key, "工作项"), 100),
		UpdatedAt: parseTime(attributes.Updated, time.RFC3339Nano, "2006-01-02T15:04:05.999999999-0700", "2006-01-02 15:04:05", time.DateOnly),
	}
	summary := []string{"状态：" + status, "类型：" + issue.Type}
	if priority != "" {
		label := source.ClipText(priority, 100)
		issue.Priority = &label
		summary = append(summary, "优先级："+priority)
	}
	var nodes []string
	for _, node := range item.Nodes {
		if node.Name != "" {
			nodes = append(nodes, node.Name)
		}
	}
	if len(nodes) != 0 {
		summary = append(summary, "当前节点："+strings.Join(nodes, "、"))
	}
	if owner := plain(fields["current_status_operator"].Value, 0); owner != "" {
		summary = append(summary, "当前负责人："+owner)
	}
	for _, role := range attributes.Roles {
		if members := plain(role.Members, 0); members != "" {
			summary = append(summary, cmp.Or(role.Name, role.Key, "角色")+"："+members)
		}
	}
	if attributes.Created != "" {
		summary = append(summary, "创建时间："+attributes.Created)
	}
	if attributes.Updated != "" {
		summary = append(summary, "更新时间："+attributes.Updated)
	}
	description := cmp.Or(cleanDescription(plain(fields["description"].Value, 0)), "（无）")
	sections := []string{"# " + title, strings.Join(summary, "\n"), "## 描述", description}
	var extra []string
	shown := []string{"name", "description", "priority", "current_status_operator", "work_item_status", "owner", "created_at", "updated_at", "template", "work_item_type_key"}
	for _, key := range ordered {
		if !slices.Contains(shown, key) {
			field := fields[key]
			if value := source.ClipText(plain(field.Value, 0), 500); value != "" {
				extra = append(extra, "- "+cmp.Or(field.Name, key)+"："+value)
			}
		}
	}
	if len(extra) != 0 {
		sections = append(sections, "## 字段", strings.Join(extra, "\n"))
	}
	comments, err := s.snapshotComments(ctx, project, id)
	if err != nil {
		return issueDetail{}, err
	}
	sections = append(sections, comments)
	return issueDetail{Issue: issue, Markdown: source.ClipText(strings.Join(sections, "\n\n"), 50_000)}, nil
}

type comment struct {
	Content   string
	Creator   any
	CreatedAt any `json:"created_at"`
}

func (s *mcpSession) snapshotComments(ctx context.Context, project space, id string) (string, error) {
	var reply struct{ Comments, List, Items []comment }
	if err := s.call(ctx, "list_workitem_comments", map[string]any{
		"project_key": project.Name, "work_item_id": id, "page_num": 1,
	}, &reply); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "## 最近评论\n\n（评论未能获取）", nil
	}
	comments := reply.Comments
	if comments == nil {
		comments = reply.List
	}
	if comments == nil {
		comments = reply.Items
	}
	if len(comments) == 0 {
		return "", nil
	}
	thread := []string{"## 最近评论"}
	for _, row := range comments[:min(len(comments), 20)] {
		thread = append(thread, fmt.Sprintf("### %s · %s\n\n%s", cmp.Or(plain(row.Creator, 0), "未知用户"),
			plain(row.CreatedAt, 0), cleanDescription(row.Content)))
	}
	return strings.Join(thread, "\n\n"), nil
}
