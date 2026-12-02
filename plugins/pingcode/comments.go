package main

import (
	"cmp"
	"context"
	"net/url"
	"strings"

	"github.com/run-bigpig/helico-plugins/sdk/plugin"
	"github.com/run-bigpig/helico-plugins/sdk/source"
)

const (
	commentTextLimit    = 8_000
	commentHistoryBytes = 32 * 1024 * 1024
)

type commentRow struct {
	ID              string
	Content         string
	CreatedAt       int64  `json:"created_at"`
	UpdatedAt       int64  `json:"updated_at"`
	CreatedBy       person `json:"created_by"`
	Deleted         int    `json:"is_deleted"`
	AttachmentCount int    `json:"attachment_count"`
	Attachments     []attachment
	Reply           *struct {
		Content string
		Deleted int `json:"is_deleted"`
	} `json:"reply_comment"`
}

type commentHistory struct {
	comments []plugin.Comment
	files    map[string]commentRow
}

func workitemPrincipal(workItemID string) url.Values {
	return url.Values{"principal_type": {"workitem"}, "principal_id": {workItemID}}
}

func (row commentRow) markdown() string {
	body := richMarkdown(row.Content)
	if row.Reply != nil && row.Reply.Deleted == 0 {
		if quoted := richMarkdown(row.Reply.Content); quoted != "" {
			body = "> " + strings.ReplaceAll(quoted, "\n", "\n> ") + "\n\n" + body
		}
	}
	return body
}

func (client apiClient) readComments(ctx context.Context, item workItem, checkpoint plugin.CommentCheckpoint) (commentHistory, error) {
	history := commentHistory{files: map[string]commentRow{}}
	bytesRead := 0
	err := eachPage(ctx, client, commentsPath, workitemPrincipal(item.ID), func(rows []commentRow) error {
		for _, row := range rows {
			if row.Deleted != 0 {
				continue
			}
			created := timestamp(row.CreatedAt)
			if !itemKey.MatchString(row.ID) || created == nil {
				return fault("request-failed", "PingCode 返回了无效的评论数据")
			}
			if *created < checkpoint.CreatedAt {
				continue
			}
			body := row.markdown()
			text := source.ClipText(body, commentTextLimit)
			bytesRead += len(text)
			for index, file := range row.Attachments {
				row.Attachments[index].DownloadURL = ""
				bytesRead += len(file.Title) + len(file.ID)
			}
			if bytesRead > commentHistoryBytes {
				return fault("response-too-large", "PingCode 返回的评论过多")
			}
			history.comments = append(history.comments, plugin.Comment{
				ID: row.ID, Author: source.ClipText(cmp.Or(row.CreatedBy.label(), "PingCode"), 500),
				CreatedAt: *created, UpdatedAt: timestamp(row.UpdatedAt),
				URL: item.HTMLURL, Markdown: text, Truncated: text != body,
			})
			if row.AttachmentCount > 0 || len(row.Attachments) > 0 {
				history.files[row.ID] = commentRow{Attachments: row.Attachments, AttachmentCount: row.AttachmentCount}
			}
		}
		return nil
	})
	return history, err
}

func (client apiClient) commentAttachments(ctx context.Context, itemID string, comments []plugin.Comment, history commentHistory) error {
	for index := range comments {
		comment := &comments[index]
		row, found := history.files[comment.ID]
		if !found {
			continue
		}
		files := row.Attachments
		if row.AttachmentCount > len(files) {
			var err error
			files, err = client.attachments(ctx, itemID, comment.ID)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				appendCommentText(comment, "未能获取评论附件列表。")
				files = row.Attachments
			}
		}
		seen := map[string]bool{}
		for _, file := range files {
			if seen[file.ID] {
				continue
			}
			seen[file.ID] = true
			appendCommentText(comment, "- 附件："+plainMarkdown(file.label()))
			if len(comment.Images) < maxImages && file.isImage() && file.Size <= maxAttachmentBytes {
				comment.Images = append(comment.Images, plugin.CommentImage{ID: comment.ID + "." + file.ID, Name: file.label()})
			}
		}
	}
	return nil
}

func appendCommentText(comment *plugin.Comment, extra string) {
	body := strings.TrimSpace(comment.Markdown + "\n\n" + extra)
	comment.Markdown = source.ClipText(body, commentTextLimit)
	comment.Truncated = comment.Truncated || comment.Markdown != body
}

func (client apiClient) commentChanges(ctx context.Context, key string, checkpoint plugin.CommentCheckpoint, continuation string) (plugin.CommentPage, error) {
	item, err := client.workItem(ctx, key, false)
	if err != nil {
		return plugin.CommentPage{}, err
	}
	if _, err := item.summary(); err != nil {
		return plugin.CommentPage{}, err
	}
	history, err := client.readComments(ctx, item, checkpoint)
	if err != nil {
		return plugin.CommentPage{}, err
	}
	page, err := plugin.PaginateComments(history.comments, checkpoint, continuation)
	if err != nil {
		return page, err
	}
	return page, client.commentAttachments(ctx, item.ID, page.Comments, history)
}
