package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"

	"github.com/run-bigpig/helico-plugins/sdk/plugin"
	"github.com/run-bigpig/helico-plugins/sdk/source"
)

const (
	inboxLimit              = 200
	concurrentProjects      = 3
	concurrentWorkItemPages = 8
	workItemSearchPath      = workitemsPath + "/search"
)

type named struct {
	ID, Name string
}

type person struct {
	ID          string
	Name        string
	DisplayName string `json:"display_name"`
}

func (user person) label() string {
	return cmp.Or(strings.TrimSpace(user.DisplayName), strings.TrimSpace(user.Name))
}

type workItem struct {
	ID               string
	ShortID          string `json:"short_id"`
	WholeIdentifier  string `json:"whole_identifier"`
	HTMLURL          string `json:"html_url"`
	Title            string
	Description      string
	PublicImageToken string `json:"public_image_token"`
	Project          named
	Type             named
	State            workItemState
	Priority         named
	Assignee         person
	Due              struct{ Date int64 }
	UpdatedAt        int64 `json:"updated_at"`
}

func timestamp(seconds int64) *int64 {
	if seconds <= 0 || seconds > math.MaxInt64/1000 {
		return nil
	}
	millis := seconds * 1000
	return &millis
}

func stateCategory(value string) string {
	switch value {
	case "pending":
		return "todo"
	case "in_progress":
		return "doing"
	case "completed", "closed":
		return "done"
	default:
		return "unknown"
	}
}

func (row workItem) summary() (source.Issue, error) {
	issue := source.Issue{
		Key: row.ID, Title: source.ClipText(row.Title, 200), URL: row.HTMLURL,
		Status: source.ClipText(row.State.Name, 100), StatusCategory: stateCategory(row.State.Type),
		Type: source.ClipText(row.Type.Name, 100), UpdatedAt: timestamp(row.UpdatedAt),
		DueAt: timestamp(row.Due.Date),
		Assignee: &source.Assignee{
			ID:   source.ClipText(strings.TrimSpace(row.Assignee.ID), 160),
			Name: source.ClipText(row.Assignee.label(), 100),
		},
	}
	if row.Priority.Name != "" {
		priority := source.ClipText(row.Priority.Name, 100)
		issue.Priority = &priority
	}
	if row.Project.ID != "" {
		issue.Project = &source.Project{ID: row.Project.ID, Name: source.ClipText(strings.TrimSpace(row.Project.Name), 200)}
	}
	address, err := url.Parse(row.HTMLURL)
	if !itemKey.MatchString(row.ID) || !issue.Valid() || err != nil || !webAddress(address) {
		return issue, fault("request-failed", "PingCode 返回了无效的工作项数据")
	}
	return issue, nil
}

func (client apiClient) listInbox(ctx context.Context, settings map[string]string, request plugin.SourceRequest) (any, error) {
	if deadline, ok := ctx.Deadline(); ok {
		// Leave time to send the structured problem back before the host's RPC deadline.
		reserve := min(time.Second, time.Until(deadline)/4)
		if reserve > 0 {
			listContext, cancel := context.WithDeadline(ctx, deadline.Add(-reserve))
			defer cancel()
			ctx = listContext
		}
	}
	items, err := client.list(ctx, settings, request.Credential.Payload["userId"])
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, fault("request-failed", "PingCode 工作项同步超时，请稍后重试")
	}
	if err != nil {
		return nil, err
	}
	if request.SupportsListProjects {
		return client.inboxList(ctx, items, request.Credential.Payload["projectNames"]), nil
	}
	return items, nil
}

func (client apiClient) list(ctx context.Context, settings map[string]string, userID string) ([]source.Issue, error) {
	client.listRequests = semaphore.NewWeighted(concurrentWorkItemPages)
	// Legacy explicit filters apply only to their configured project.
	needsUserID := settings["assigneeId"] == "" || slices.ContainsFunc(client.projectIDs, func(id string) bool {
		return id != settings["projectId"]
	})
	if needsUserID && !itemKey.MatchString(userID) {
		var err error
		userID, err = client.currentUserID(ctx)
		if err != nil {
			return nil, err
		}
	}

	defaultSearch := inboxSearch{assigneeID: userID}
	legacySearch := inboxSearch{
		assigneeID: cmp.Or(settings["assigneeId"], userID),
		typeID:     settings["typeId"], stateID: settings["stateId"],
	}
	for _, projectID := range client.projectIDs {
		if projectID == settings["projectId"] && (legacySearch.assigneeID != userID || legacySearch.typeID != "" || legacySearch.stateID != "") {
			legacySearch.projectIDs = append(legacySearch.projectIDs, projectID)
		} else {
			defaultSearch.projectIDs = append(defaultSearch.projectIDs, projectID)
		}
	}
	var results [2][]source.Issue
	group, listContext := errgroup.WithContext(ctx)
	for index, search := range []inboxSearch{defaultSearch, legacySearch} {
		if len(search.projectIDs) == 0 {
			continue
		}
		group.Go(func() error {
			items, err := client.searchInbox(listContext, search)
			results[index] = items
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	result := []source.Issue{}
	seen := map[string]bool{}
	for _, items := range results {
		for _, issue := range items {
			if !seen[issue.Key] {
				result = append(result, issue)
				seen[issue.Key] = true
			}
		}
	}
	return inboxIssues(result), nil
}

type inboxSearch struct {
	projectIDs                  []string
	assigneeID, typeID, stateID string
}

type searchMatch struct {
	In []string `json:"in"`
}

func (client apiClient) searchInbox(ctx context.Context, search inboxSearch) ([]source.Issue, error) {
	// State IDs come from each project's workflows and are shared across its work-item types.
	statesByProject := make([][]string, len(search.projectIDs))
	group, discoveryContext := errgroup.WithContext(ctx)
	group.SetLimit(concurrentProjects)
	for index, projectID := range search.projectIDs {
		group.Go(func() error {
			states, err := client.openStateIDs(discoveryContext, projectID, search.typeID, search.stateID)
			statesByProject[index] = states
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	var projects, states []string
	for index, ids := range statesByProject {
		if len(ids) > 0 {
			projects = append(projects, search.projectIDs[index])
			states = append(states, ids...)
		}
	}
	if len(states) == 0 {
		return nil, nil
	}
	slices.Sort(states)
	filter := map[string]searchMatch{
		"project.id":  {In: projects},
		"assignee.id": {In: []string{search.assigneeID}},
		"state.id":    {In: slices.Compact(states)},
	}
	if search.typeID != "" {
		filter["type.id"] = searchMatch{In: []string{search.typeID}}
	}
	return client.readWorkItemPages(ctx, filter)
}

func openWorkItemSummaries(rows []workItem, filter map[string]searchMatch) ([]source.Issue, error) {
	result := make([]source.Issue, 0, len(rows))
	for _, row := range rows {
		if !slices.Contains(filter["project.id"].In, row.Project.ID) {
			return nil, fault("request-failed", "PingCode 返回的工作项不属于已配置的项目")
		}
		if !slices.Contains(filter["assignee.id"].In, row.Assignee.ID) || !slices.Contains(filter["state.id"].In, row.State.ID) {
			continue
		}
		if !row.State.open() {
			continue
		}
		issue, err := row.summary()
		if err != nil {
			return nil, err
		}
		result = append(result, issue)
	}
	return result, nil
}

func inboxIssues(result []source.Issue) []source.Issue {
	value := func(at *int64) int64 {
		if at != nil {
			return *at
		}
		return 0
	}
	slices.SortFunc(result, func(first, second source.Issue) int {
		firstDue, secondDue := value(first.DueAt), value(second.DueAt)
		if firstDue == 0 {
			firstDue = math.MaxInt64
		}
		if secondDue == 0 {
			secondDue = math.MaxInt64
		}
		if order := cmp.Compare(firstDue, secondDue); order != 0 {
			return order
		}
		return cmp.Or(cmp.Compare(value(second.UpdatedAt), value(first.UpdatedAt)), cmp.Compare(first.Key, second.Key))
	})
	return result[:min(inboxLimit, len(result))]
}

func (client apiClient) searchWorkItemPage(ctx context.Context, filter map[string]searchMatch, index, size int) (page[workItem], error) {
	type payload struct {
		Filter map[string]searchMatch `json:"filter"`
		Index  int                    `json:"page_index"`
		Size   int                    `json:"page_size"`
	}
	var reply page[workItem]
	body, err := json.Marshal(struct {
		Mode    string  `json:"mode"`
		Payload payload `json:"payload"`
	}{Mode: "query", Payload: payload{Filter: filter, Index: index, Size: size}})
	if err != nil {
		return reply, err
	}
	if err := client.read(ctx, http.MethodPost, workItemSearchPath, body, &reply); err != nil {
		return reply, err
	}
	return reply, reply.validate(index)
}

func (client apiClient) readWorkItemPages(ctx context.Context, filter map[string]searchMatch) ([]source.Issue, error) {
	first, err := client.searchWorkItemPage(ctx, filter, 0, pageSize)
	if err != nil {
		return nil, err
	}
	pageCount := max(1, (*first.Total-1)/first.Size+1)
	if pageCount > maxPages {
		return nil, fault("response-too-large", "PingCode 返回的工作项过多，请缩小同步范围")
	}
	pages := make([][]source.Issue, pageCount)
	pages[0], err = openWorkItemSummaries(first.Values, filter)
	if err != nil || pageCount == 1 {
		return pages[0], err
	}

	// Each completed page frees a slot for the next one. Keep results in page order for deduplication.
	group, pageContext := errgroup.WithContext(ctx)
	group.SetLimit(concurrentWorkItemPages)
	for index := 1; index < pageCount && pageContext.Err() == nil; index++ {
		group.Go(func() error {
			reply, err := client.searchWorkItemPage(pageContext, filter, index, first.Size)
			if err != nil {
				return err
			}
			if reply.Size != first.Size {
				return fault("request-failed", "PingCode 返回的分页大小在查询过程中发生了变化")
			}
			pages[index], err = openWorkItemSummaries(reply.Values, filter)
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var items []source.Issue
	for _, entries := range pages {
		items = append(items, entries...)
	}
	return items, nil
}

func (client apiClient) workItem(ctx context.Context, key string, descriptionImages bool) (workItem, error) {
	var row workItem
	if !itemKey.MatchString(key) {
		return row, fault("invalid-key", "请输入有效的 PingCode 工作项编号或 ID")
	}
	var query url.Values
	if descriptionImages {
		query = url.Values{"include_public_image_token": {"description"}}
	}
	if err := client.get(ctx, workitemsPath+"/"+url.PathEscape(key), query, &row); err != nil {
		return row, err
	}
	if !slices.Contains(client.projectIDs, row.Project.ID) {
		return row, fault("not-found", "该 PingCode 工作项不属于已配置的项目")
	}
	if key != row.ID && key != row.ShortID && (row.WholeIdentifier == "" || !strings.EqualFold(key, row.WholeIdentifier)) {
		return row, fault("request-failed", "PingCode 返回的工作项与请求编号不符")
	}
	return row, nil
}

type issueDetail struct {
	source.Issue
	Markdown       string              `json:"markdown"`
	InlineMarkdown string              `json:"inlineMarkdown,omitempty"`
	Images         []imageData         `json:"images"`
	ImagesDeferred int                 `json:"imagesDeferred,omitempty"`
	CommentState   plugin.CommentState `json:"commentState"`
}

func (client apiClient) fetch(ctx context.Context, key string, images bool) (issueDetail, error) {
	row, err := client.workItem(ctx, key, images)
	if err != nil {
		return issueDetail{}, err
	}
	summary, err := row.summary()
	if err != nil {
		return issueDetail{}, err
	}
	comments, err := client.readComments(ctx, row, plugin.CommentCheckpoint{})
	if err != nil {
		return issueDetail{}, err
	}
	state := plugin.LatestCommentState(comments.comments)
	if err := client.commentAttachments(ctx, row.ID, state.Comments, comments); err != nil {
		return issueDetail{}, err
	}

	files, err := client.attachments(ctx, row.ID, "")
	if err != nil {
		if ctx.Err() != nil {
			return issueDetail{}, ctx.Err()
		}
		// A failed attachment list still leaves the work item and its comments usable.
	}
	detail := issueDetail{Issue: summary, Images: []imageData{}, CommentState: state}
	description, inlineFiles := client.describe(row)
	fileLines := client.snapshotAttachments(ctx, &detail, append(inlineFiles, files...), images)
	if ctx.Err() != nil {
		return issueDetail{}, ctx.Err()
	}
	if err != nil {
		fileLines = append(fileLines, "未能获取附件列表。")
	}
	if len(inlineFiles) > 0 {
		detail.InlineMarkdown = snapshot(row, description, fileLines, state.Comments)
		description = richMarkdown(row.Description)
	}
	detail.Markdown = snapshot(row, description, fileLines, state.Comments)
	return detail, nil
}

func snapshot(row workItem, description string, files []string, comments []plugin.Comment) string {
	var sections []string
	if row.WholeIdentifier != "" {
		sections = append(sections, "**工作项编号** "+plainMarkdown(row.WholeIdentifier))
	}
	if assignee := row.Assignee.label(); assignee != "" {
		sections = append(sections, "**负责人** "+plainMarkdown(assignee))
	}
	if description != "" {
		sections = append(sections, description)
	}
	if len(files) > 0 {
		sections = append(sections, "## 附件\n\n"+strings.Join(files, "\n"))
	}
	if len(comments) > 0 {
		sections = append(sections, "## 最近评论")
		for _, comment := range comments {
			sections = append(sections, fmt.Sprintf("### %s\n\n%s", plainMarkdown(comment.Author), comment.Markdown))
		}
	}
	return source.ClipText(strings.Join(sections, "\n\n"), 50_000)
}
