package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/run-bigpig/helico-plugins/sdk/plugin"
	"github.com/run-bigpig/helico-plugins/sdk/source"
)

type attachment struct {
	Name   string `json:"name"`
	Base64 []byte `json:"base64"`
}

type issueDetail struct {
	source.Issue
	Markdown       string               `json:"markdown"`
	Images         []attachment         `json:"images"`
	ImagesDeferred int                  `json:"imagesDeferred,omitempty"`
	CommentState   *plugin.CommentState `json:"commentState,omitempty"`
}

func (client apiClient) fetchIssue(ctx context.Context, key string, images bool) (issueDetail, error) {
	repository, address, err := issuePath(key)
	if err != nil {
		return issueDetail{}, err
	}
	var row issueRow
	if err := client.get(ctx, address, fullJSON, &row); err != nil {
		return issueDetail{}, err
	}
	summary, ok := row.summary(repository)
	if !ok || summary.Key != key || row.Comments < 0 {
		return issueDetail{}, fault("request-failed", "GitHub answered with a mismatched issue")
	}
	comments, err := client.recentCommentRows(ctx, address, row.Comments)
	if err != nil {
		return issueDetail{}, err
	}
	structured := make([]plugin.Comment, 0, len(comments))
	for _, comment := range comments {
		if converted, ok := comment.structured(summary.URL); ok {
			structured = append(structured, converted)
		}
	}
	result := issueDetail{Issue: summary, Images: []attachment{}}
	if len(structured) == len(comments) {
		state := plugin.LatestCommentState(structured)
		result.CommentState = &state
	}
	latest := comments[max(0, len(comments)-20):]
	references := collectImages(row.Body, summary.URL, row.BodyHTML)
	for _, comment := range latest {
		base := comment.HTMLURL
		if base == "" {
			base = summary.URL
		}
		references = append(references, collectImages(comment.Body, base, comment.BodyHTML)...)
	}
	distinct := references[:0]
	indexes := map[string]int{}
	for _, reference := range references {
		if index, found := indexes[reference.id]; found {
			distinct[index] = reference
			continue
		}
		indexes[reference.id] = len(distinct)
		distinct = append(distinct, reference)
	}
	wanted := distinct[:min(20, len(distinct))]
	if images {
		result.Images = client.downloadMany(ctx, wanted)
		if err := ctx.Err(); err != nil {
			return issueDetail{}, err
		}
	} else {
		result.ImagesDeferred = len(wanted)
	}
	note := ""
	switch {
	case !images && len(wanted) > 0:
		note = fmt.Sprintf("（%d 张图片稍后下载）", len(wanted))
	case images && len(distinct) > 0:
		note = fmt.Sprintf("（已下载 %d 张图片）", len(result.Images))
		if lost := len(distinct) - len(result.Images); lost > 0 {
			note = fmt.Sprintf("（已下载 %d 张图片；另有 %d 张图片未能下载或超出数量、大小限制，原链接保留在正文中）", len(result.Images), lost)
		}
	}
	result.Markdown = snapshot(repository, row, latest, note)
	return result, nil
}

func (client apiClient) downloadMany(ctx context.Context, wanted []imageReference) []attachment {
	downloads, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	result := []attachment{}
	total := 0
	const maxBytes = 50 * 1024 * 1024
	for begin := 0; begin < len(wanted) && total < maxBytes && downloads.Err() == nil; begin += 3 {
		batch := wanted[begin:min(begin+3, len(wanted))]
		got := make([][]byte, len(batch))
		var jobs sync.WaitGroup
		for i, image := range batch {
			jobs.Go(func() { got[i], _ = client.download(downloads, image.address) })
		}
		jobs.Wait()
		for i, image := range batch {
			data := got[i]
			if len(data) != 0 && total+len(data) <= maxBytes {
				result = append(result, attachment{Name: image.name, Base64: data})
				total += len(data)
			}
		}
	}
	return result
}

func snapshot(repository string, row issueRow, recent []commentRow, note string) string {
	author := userLogin(row.User)
	if author == "" {
		author = "未知"
	}
	metadata := []string{"仓库：" + repository, "作者：" + author}
	if labels := row.labels(); len(labels) != 0 {
		metadata = append(metadata, "标签："+strings.Join(labels, "、"))
	}
	metadata = append(metadata, "链接："+row.HTMLURL)
	sections := []string{strings.Join(metadata, "\n")}
	if row.Body != "" {
		sections = append(sections, row.Body)
	}
	var comments []string
	for _, comment := range recent {
		if comment.Body == "" {
			continue
		}
		name := userLogin(comment.User)
		if name == "" {
			name = "匿名"
		}
		byline := "**" + name + "**"
		if created, err := time.Parse(time.RFC3339Nano, comment.CreatedAt); err == nil {
			byline += " · " + created.Local().Format("2006-01-02 15:04")
		}
		comments = append(comments, byline+"\n\n"+comment.Body)
	}
	if len(comments) != 0 {
		sections = append(sections, "## 评论")
		if earlier := row.Comments - len(recent); earlier > 0 {
			sections = append(sections, fmt.Sprintf("（这里是最近 %d 条，更早的 %d 条在 GitHub 上）", len(recent), earlier))
		}
		sections = append(sections, comments...)
	}
	text := strings.Join(sections, "\n\n")
	suffix := ""
	if note != "" {
		suffix = "\n\n" + note
	}
	limit := 50_000 - len([]rune(suffix))
	if source.ClipText(text, limit) != text {
		marker := "\n\n……（内容过长，后面的部分请在 GitHub 上查看）"
		text = source.ClipText(text, limit-len([]rune(marker))) + marker
	}
	return text + suffix
}

func (client apiClient) recentCommentRows(ctx context.Context, address string, total int) ([]commentRow, error) {
	if total <= 0 {
		return nil, nil
	}
	page := 1 + (total-1)/100
	if page > 1_000 {
		return nil, fault("response-too-large", "comment history is too large")
	}
	rows, err := client.commentRows(ctx, address, page)
	if err != nil {
		return nil, err
	}
	if len(rows) < 20 && page > 1 {
		page--
		previous, err := client.commentRows(ctx, address, page)
		if err != nil {
			return nil, err
		}
		rows = append(previous, rows...)
	}
	for page > 1 && len(rows) >= 20 && rows[len(rows)-1].CreatedAt != "" {
		newest := rows[len(rows)-1].CreatedAt
		sameTime := true
		for _, row := range rows {
			if row.CreatedAt != newest {
				sameTime = false
				break
			}
		}
		if !sameTime {
			break
		}
		page--
		previous, err := client.commentRows(ctx, address, page)
		if err != nil {
			return nil, err
		}
		rows = append(previous, rows...)
	}
	return rows, nil
}

func (row commentRow) structured(fallback string) (plugin.Comment, bool) {
	var id string
	if json.Unmarshal(row.ID, &id) != nil {
		var number json.Number
		if json.Unmarshal(row.ID, &number) == nil {
			id = number.String()
		}
	}
	created := timestamp(row.CreatedAt)
	address := row.HTMLURL
	if address == "" {
		address = fallback
	}
	if id == "" || created == nil || *created < 0 || !source.WebURL(address, 4000) {
		return plugin.Comment{}, false
	}
	markdown := source.ClipText(row.Body, 50_000)
	result := plugin.Comment{ID: id, Author: source.ClipText(userLogin(row.User), 500), CreatedAt: *created, UpdatedAt: timestamp(row.UpdatedAt),
		URL: address, Markdown: markdown, Truncated: markdown != row.Body}
	for _, image := range collectImages(row.Body, address, row.BodyHTML) {
		result.Images = append(result.Images, plugin.CommentImage{ID: id + ":" + image.id, Name: image.name})
		if len(result.Images) == 20 {
			break
		}
	}
	return result, true
}

func (client apiClient) comments(ctx context.Context, key string, boundary plugin.CommentCheckpoint, cursor string) (plugin.CommentPage, error) {
	_, address, err := issuePath(key)
	if err != nil {
		return plugin.CommentPage{}, err
	}
	var issue issueRow
	if err := client.get(ctx, address, "", &issue); err != nil {
		return plugin.CommentPage{}, err
	}
	pageCount := 1
	if issue.Comments > 0 {
		pageCount = 1 + (issue.Comments-1)/100
	}
	if pageCount > 1_000 {
		return plugin.CommentPage{}, fault("response-too-large", "comment history is too large")
	}
	var comments []plugin.Comment
	for page := pageCount; page > 0; page-- {
		rows, err := client.commentRows(ctx, address, page)
		if err != nil {
			return plugin.CommentPage{}, err
		}
		beforeBoundary := false
		for _, row := range rows {
			comment, ok := row.structured(issue.HTMLURL)
			if !ok {
				return plugin.CommentPage{}, fault("request-failed", "GitHub returned an invalid comment")
			}
			if comment.CreatedAt < boundary.CreatedAt {
				beforeBoundary = true
			}
			comments = append(comments, comment)
		}
		if beforeBoundary {
			break
		}
	}
	return plugin.PaginateComments(comments, boundary, cursor)
}

var commentImageID = regexp.MustCompile(`^([0-9]+):([a-f0-9]{64})$`)

func (client apiClient) commentImage(ctx context.Context, key, id string) (attachment, error) {
	repository, issue, err := issuePath(key)
	if err != nil {
		return attachment{}, err
	}
	match := commentImageID.FindStringSubmatch(id)
	if match == nil {
		return attachment{}, fault("not-found", "invalid GitHub comment image")
	}
	var comment commentRow
	if err := client.get(ctx, "/repos/"+repository+"/issues/comments/"+match[1], fullJSON, &comment); err != nil {
		return attachment{}, err
	}
	parent, err := url.Parse(comment.IssueURL)
	if err != nil || !strings.EqualFold(parent.Path, issue) {
		return attachment{}, fault("not-found", "the comment does not belong to this issue")
	}
	address := comment.HTMLURL
	if address == "" {
		address = "https://github.com/" + strings.Replace(key, "#", "/issues/", 1)
	}
	for _, image := range collectImages(comment.Body, address, comment.BodyHTML) {
		if image.id == match[2] {
			data, err := client.download(ctx, image.address)
			return attachment{Name: image.name, Base64: data}, err
		}
	}
	return attachment{}, fault("not-found", "the image is no longer in the GitHub comment")
}
