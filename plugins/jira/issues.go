package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/run-bigpig/helico-plugins/sdk/plugin"
	"github.com/run-bigpig/helico-plugins/sdk/source"
)

const (
	summaryFields = "summary,status,priority,issuetype,updated"
	issueFields   = summaryFields + ",description,attachment"
	maxImages     = 20
	imageBudget   = 50 * 1024 * 1024
)

type named struct{ Name string }

type issueFieldsData struct {
	Summary string
	Status  struct {
		Name           string
		StatusCategory struct{ Key string }
	}
	Priority    *named
	IssueType   named
	Updated     string
	Description json.RawMessage
	Attachment  []attachment
}

type issueRow struct {
	Key    string
	Fields *issueFieldsData
}

type attachment struct {
	ID       json.RawMessage
	Filename string
	MimeType string
	Size     int64
}

func (a attachment) id() string {
	var id string
	if json.Unmarshal(a.ID, &id) == nil {
		return id
	}
	var number json.Number
	if json.Unmarshal(a.ID, &number) == nil {
		return number.String()
	}
	return ""
}

func (a attachment) isImage() bool {
	switch strings.ToLower(a.MimeType) {
	case "image/png", "image/jpeg", "image/jpg", "image/gif", "image/webp":
		return true
	}
	switch strings.ToLower(path.Ext(a.Filename)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return true
	default:
		return false
	}
}

func timestamp(value string) *int64 {
	for _, format := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999-0700", time.DateOnly} {
		if parsed, err := time.Parse(format, value); err == nil {
			ms := parsed.UnixMilli()
			return &ms
		}
	}
	return nil
}

func (c *apiClient) summarize(row issueRow) (source.Issue, bool) {
	if !issueKey.MatchString(row.Key) || row.Fields == nil {
		return source.Issue{}, false
	}
	fields := row.Fields
	category := "unknown"
	switch fields.Status.StatusCategory.Key {
	case "new":
		category = "todo"
	case "indeterminate":
		category = "doing"
	case "done":
		category = "done"
	}
	result := source.Issue{
		Key: row.Key, Title: fields.Summary, URL: c.site + "/browse/" + row.Key, Status: fields.Status.Name,
		StatusCategory: category, Type: fields.IssueType.Name, UpdatedAt: timestamp(fields.Updated),
	}
	if fields.Priority != nil {
		result.Priority = &fields.Priority.Name
	}
	return result, true
}

func (c *apiClient) search(ctx context.Context, jql string) ([]source.Issue, error) {
	issues := []source.Issue{}
	query := url.Values{"jql": {jql}, "fields": {summaryFields}, "maxResults": {"100"}}
	seen := map[string]bool{}
	for len(issues) < 200 {
		var page struct {
			Issues        []issueRow
			NextPageToken string
			IsLast        bool
		}
		if err := c.get(ctx, "/rest/api/3/search/jql?"+query.Encode(), &page); err != nil {
			return nil, err
		}
		if page.Issues == nil {
			return nil, fault("request-failed", "unexpected reply from Jira")
		}
		for _, row := range page.Issues {
			if issue, ok := c.summarize(row); ok {
				issues = append(issues, issue)
			}
		}
		if page.IsLast || page.NextPageToken == "" || len(issues) >= 200 {
			break
		}
		if seen[page.NextPageToken] {
			return nil, fault("request-failed", "Jira repeated a search page token")
		}
		seen[page.NextPageToken] = true
		query.Set("nextPageToken", page.NextPageToken)
	}
	return issues[:min(200, len(issues))], nil
}

type jiraComment struct {
	ID               string
	Author           struct{ DisplayName string }
	Created, Updated string
	Body             json.RawMessage
}

type commentReply struct {
	Comments []jiraComment
	Total    *int
}

func issuePath(key string) (string, error) {
	if !issueKey.MatchString(key) {
		return "", fault("not-found", "Invalid Jira issue key")
	}
	return "/rest/api/3/issue/" + key, nil
}

func (c *apiClient) readComments(ctx context.Context, path string, query url.Values) (commentReply, error) {
	var response commentReply
	err := c.get(ctx, path+"/comment?"+query.Encode(), &response)
	if err == nil && response.Comments == nil {
		err = fault("request-failed", "unexpected reply from Jira")
	}
	return response, err
}

func mediaLabel(name string, files []attachment) (string, *attachment) {
	for index := range files {
		if name != "" && files[index].Filename == name && files[index].isImage() {
			return "（图片：" + escapeLinkText(name) + "）", &files[index]
		}
	}
	if name == "" {
		name = "文件"
	}
	return "（附件：" + escapeLinkText(name) + "）", nil
}

func (c *apiClient) structuredComments(key string, raw []jiraComment, files []attachment) ([]plugin.Comment, bool) {
	rows := make([]plugin.Comment, 0, len(raw))
	for _, comment := range raw {
		created := timestamp(comment.Created)
		if created == nil || comment.ID == "" || *created < 0 {
			return nil, false
		}
		images := []plugin.CommentImage{}
		seen := map[string]bool{}
		markdown := adfToMarkdown(comment.Body, func(name string) string {
			label, file := mediaLabel(name, files)
			if file != nil && len(images) < maxImages {
				id := file.id()
				if id != "" && !seen[id] {
					seen[id] = true
					images = append(images, plugin.CommentImage{ID: id, Name: file.Filename})
				}
			}
			return label
		})
		text := source.ClipText(markdown, 50_000)
		rows = append(rows, plugin.Comment{
			ID: comment.ID, Author: comment.Author.DisplayName, CreatedAt: *created, UpdatedAt: timestamp(comment.Updated),
			URL:      c.site + "/browse/" + key + "?focusedCommentId=" + url.QueryEscape(comment.ID),
			Markdown: text, Truncated: text != markdown, Images: images,
		})
	}
	return rows, true
}

func (c *apiClient) commentChanges(ctx context.Context, key string, checkpoint plugin.CommentCheckpoint, continuation string) (plugin.CommentPage, error) {
	path, err := issuePath(key)
	if err != nil {
		return plugin.CommentPage{}, err
	}
	var raw []jiraComment
	bodyBytes := 0
	query := url.Values{"orderBy": {"-created"}, "maxResults": {"100"}}
	for offset := 0; ; offset += 100 {
		query.Set("startAt", strconv.Itoa(offset))
		page, err := c.readComments(ctx, path, query)
		if err != nil {
			return plugin.CommentPage{}, err
		}
		for _, comment := range page.Comments {
			bodyBytes += len(comment.Body) + len(comment.ID) + len(comment.Author.DisplayName) + len(comment.Created) + len(comment.Updated)
		}
		if bodyBytes > 50*1024*1024 {
			return plugin.CommentPage{}, fault("response-too-large", "Comment history is too large")
		}
		raw = append(raw, page.Comments...)
		if len(page.Comments) < 100 || page.Total != nil && offset+len(page.Comments) >= *page.Total ||
			slices.ContainsFunc(page.Comments, func(comment jiraComment) bool {
				created := timestamp(comment.Created)
				return created != nil && *created < checkpoint.CreatedAt
			}) {
			break
		}
		if offset >= 100_000 {
			return plugin.CommentPage{}, fault("response-too-large", "Comment history is too large")
		}
	}
	var files []attachment
	if slices.ContainsFunc(raw, func(comment jiraComment) bool {
		return bytes.Contains(comment.Body, []byte(`"media`))
	}) {
		var row struct{ Fields *issueFieldsData }
		if err := c.get(ctx, path+"?fields=attachment", &row); err != nil {
			return plugin.CommentPage{}, err
		}
		if row.Fields == nil {
			return plugin.CommentPage{}, fault("request-failed", "unexpected reply from Jira")
		}
		files = row.Fields.Attachment
	}
	rows, ok := c.structuredComments(key, raw, files)
	if !ok {
		return plugin.CommentPage{}, fault("request-failed", "unexpected Jira comment")
	}
	return plugin.PaginateComments(rows, checkpoint, continuation)
}

type imageData struct {
	Name   string `json:"name"`
	Base64 []byte `json:"base64"`
}

type issueDetail struct {
	source.Issue
	CommentState   *plugin.CommentState `json:"commentState,omitempty"`
	Markdown       string               `json:"markdown"`
	Images         []imageData          `json:"images"`
	ImagesDeferred int                  `json:"imagesDeferred,omitempty"`
}

func (c *apiClient) fetch(ctx context.Context, key string, images bool) (issueDetail, error) {
	path, err := issuePath(key)
	if err != nil {
		return issueDetail{}, err
	}
	var row issueRow
	query := url.Values{"fields": {issueFields}}
	if err := c.get(ctx, path+"?"+query.Encode(), &row); err != nil {
		return issueDetail{}, err
	}
	summary, ok := c.summarize(row)
	if !ok {
		return issueDetail{}, fault("request-failed", "Jira answered with a malformed issue key")
	}
	query = url.Values{"orderBy": {"-created"}, "maxResults": {"20"}}
	recent, err := c.readComments(ctx, path, query)
	if err != nil {
		return issueDetail{}, err
	}
	files := row.Fields.Attachment
	detail := issueDetail{Issue: summary, Images: []imageData{}}
	if rows, ok := c.structuredComments(key, recent.Comments, files); ok {
		state := plugin.LatestCommentState(rows)
		if len(rows) == 20 && rows[0].CreatedAt == state.Checkpoint.CreatedAt &&
			!slices.ContainsFunc(rows, func(comment plugin.Comment) bool { return comment.CreatedAt != state.Checkpoint.CreatedAt }) {
			page, err := c.commentChanges(ctx, key, plugin.CommentCheckpoint{CreatedAt: state.Checkpoint.CreatedAt}, "")
			if err != nil {
				return issueDetail{}, err
			}
			state.Checkpoint = page.Checkpoint
		}
		detail.CommentState = &state
	}

	selected, notes := selectImages(files)
	if images {
		detail.Images = c.fetchImages(ctx, selected, notes)
		if ctx.Err() != nil {
			return issueDetail{}, ctx.Err()
		}
	} else {
		detail.ImagesDeferred = len(selected)
		for _, file := range selected {
			notes[file.id()] = "图片稍后单独发送"
		}
	}
	detail.Markdown = snapshot(row.Fields.Description, summary.URL, files, recent, notes)
	return detail, nil
}

func selectImages(files []attachment) ([]attachment, map[string]string) {
	selected := []attachment{}
	notes := map[string]string{}
	left := int64(imageBudget)
	for _, file := range files {
		if !file.isImage() {
			continue
		}
		size := max(0, file.Size)
		id := file.id()
		if _, seen := notes[id]; seen {
			continue
		}
		if len(selected) >= maxImages || size > maxAttachmentBytes || size > left {
			notes[id] = "图片太大或太多，没有下载"
			continue
		}
		notes[id] = "图片没能下载"
		selected = append(selected, file)
		left -= size
	}
	return selected, notes
}

func (c *apiClient) fetchImages(ctx context.Context, files []attachment, notes map[string]string) []imageData {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	images := []imageData{}
	left := imageBudget
	for batch := range slices.Chunk(files, 3) {
		slots := make([][]byte, len(batch))
		var group sync.WaitGroup
		for index, file := range batch {
			group.Go(func() {
				slots[index], _ = c.download(ctx, file.id(), maxAttachmentBytes)
			})
		}
		group.Wait()
		for index, data := range slots {
			switch {
			case len(data) == 0:
			case len(data) > left:
				notes[batch[index].id()] = "图片太大或太多，没有下载"
			default:
				images = append(images, imageData{Name: batch[index].Filename, Base64: data})
				notes[batch[index].id()] = "图片见下方"
				left -= len(data)
			}
		}
	}
	return images
}

func snapshot(description json.RawMessage, address string, files []attachment, comments commentReply, notes map[string]string) string {
	describe := func(name string) string {
		label, _ := mediaLabel(name, files)
		return label
	}
	var sections []string
	if body := adfToMarkdown(description, describe); body != "" {
		sections = append(sections, body)
	}
	if len(files) != 0 {
		lines := []string{"## 附件"}
		delivered := 0
		for _, file := range files {
			size := fmt.Sprintf("%.0f KB", max(1, math.Round(float64(file.Size)/1024)))
			if file.Size >= 1024*1024 {
				size = fmt.Sprintf("%.1f MB", float64(file.Size)/(1024*1024))
			}
			if note := notes[file.id()]; note != "" {
				size += "，" + note
				if note == "图片见下方" || note == "图片稍后单独发送" {
					delivered++
				}
			}
			lines = append(lines, "- "+escapeLinkText(file.Filename)+"（"+size+"）")
		}
		if delivered < len(files) {
			other := "附件"
			if delivered != 0 {
				other = "其余附件"
			}
			lines = append(lines, "", other+"需要登录 Jira 查看："+address)
		}
		sections = append(sections, strings.Join(lines, "\n"))
	}
	thread := []string{"## 评论"}
	if comments.Total != nil && *comments.Total > len(comments.Comments) {
		thread = append(thread, fmt.Sprintf("（这里是最近 %d 条，更早的 %d 条在 Jira 上）", len(comments.Comments), *comments.Total-len(comments.Comments)))
	}
	headings := len(thread)
	for index := len(comments.Comments) - 1; index >= 0; index-- {
		comment := comments.Comments[index]
		if body := adfToMarkdown(comment.Body, describe); body != "" {
			author := comment.Author.DisplayName
			if author == "" {
				author = "匿名"
			}
			byline := "**" + author + "**"
			if created := timestamp(comment.Created); created != nil {
				byline += " · " + time.UnixMilli(*created).Local().Format("2006-01-02 15:04")
			}
			thread = append(thread, byline+"\n\n"+body)
		}
	}
	if len(thread) > headings {
		sections = append(sections, strings.Join(thread, "\n\n"))
	}
	text := strings.Join(sections, "\n\n")
	if source.ClipText(text, 50_000) != text {
		const marker = "\n\n……（内容过长，后面的部分请在 Jira 上查看）"
		text = source.ClipText(text, 50_000-len([]rune(marker))) + marker
	}
	return text
}
