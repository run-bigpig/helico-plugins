package main

import (
	"cmp"
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/run-bigpig/helico-plugins/sdk/source"
)

const (
	maxImages          = 20
	maxAttachmentBytes = 10 * 1024 * 1024
	imageBudget        = 50 * 1024 * 1024
)

type attachment struct {
	ID, Title, Type string
	Size            int64
	FileType        string `json:"file_type"`
	DownloadURL     string `json:"download_url"`
}

func (file attachment) label() string {
	return source.ClipText(cmp.Or(file.Title, file.ID, "文件"), 120)
}

func (file attachment) isImage() bool {
	return itemKey.MatchString(file.ID) && file.Type == "file" && file.FileType == "image"
}

type imageData struct {
	Name   string `json:"name"`
	Base64 []byte `json:"base64"`
}

func (client apiClient) attachments(ctx context.Context, itemID, commentID string) ([]attachment, error) {
	query := workitemPrincipal(itemID)
	if commentID != "" {
		query.Set("comment_id", commentID)
	}
	var files []attachment
	err := eachPage(ctx, client, attachmentsPath, query, func(rows []attachment) error {
		if len(files)+len(rows) > 1000 {
			return fault("response-too-large", "PingCode 返回的附件过多")
		}
		files = append(files, rows...)
		return nil
	})
	return files, err
}

func (client apiClient) commentImage(ctx context.Context, key, ref string) (imageData, error) {
	commentID, attachmentID, ok := strings.Cut(ref, ".")
	if !ok || !itemKey.MatchString(commentID) || !itemKey.MatchString(attachmentID) {
		return imageData{}, fault("not-found", "无效的 PingCode 评论附件 ID")
	}
	item, err := client.workItem(ctx, key)
	if err != nil {
		return imageData{}, err
	}
	if !itemKey.MatchString(item.ID) {
		return imageData{}, fault("request-failed", "PingCode 返回了无效的工作项 ID")
	}
	query := workitemPrincipal(item.ID)
	query.Set("comment_id", commentID)
	var file attachment
	if err := client.get(ctx, attachmentsPath+"/"+url.PathEscape(attachmentID), query, &file); err != nil {
		return imageData{}, err
	}
	if file.ID != attachmentID || !file.isImage() {
		return imageData{}, fault("not-found", "PingCode 评论附件不是图片")
	}
	return client.downloadImage(ctx, file, maxAttachmentBytes)
}

func origin(address *url.URL) string {
	port := address.Port()
	if port == "" {
		if address.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return address.Scheme + "://" + strings.ToLower(address.Hostname()) + ":" + port
}

func (client apiClient) downloadImage(ctx context.Context, file attachment, limit int64) (imageData, error) {
	if file.Size > limit {
		return imageData{}, fault("response-too-large", "PingCode 图片附件过大")
	}
	base, _ := url.Parse(client.base)
	address, err := base.Parse(file.DownloadURL)
	if file.DownloadURL == "" || err != nil {
		return imageData{}, fault("request-failed", "PingCode 图片地址无效")
	}
	authorized := true
	for redirects := 0; redirects <= 3; redirects++ {
		if !webAddress(address) || base.Scheme == "https" && address.Scheme != "https" {
			return imageData{}, fault("request-failed", "PingCode 图片地址无效")
		}
		authorized = authorized && origin(address) == origin(base)
		response, err := client.request(ctx, address.String(), "image/*", authorized)
		if err != nil {
			return imageData{}, err
		}
		switch response.StatusCode {
		case http.StatusOK:
			body, err := responseBytes(ctx, response, limit)
			if err != nil {
				return imageData{}, err
			}
			if !strings.HasPrefix(http.DetectContentType(body), "image/") {
				return imageData{}, fault("request-failed", "PingCode 附件内容不是图片")
			}
			return imageData{Name: file.label(), Base64: body}, nil
		case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			next, err := response.Location()
			response.Body.Close()
			if err != nil {
				return imageData{}, fault("request-failed", "PingCode 图片重定向地址无效")
			}
			address = next
		default:
			response.Body.Close()
			return imageData{}, pingcodeFailure(response)
		}
	}
	return imageData{}, fault("request-failed", "PingCode 图片重定向次数过多")
}

func (client apiClient) snapshotAttachments(ctx context.Context, detail *issueDetail, files []attachment, images bool) []string {
	imageContext, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	left := int64(imageBudget)
	attempts := 0
	seen := map[string]bool{}
	var lines []string
	for _, file := range files {
		if seen[file.ID] {
			continue
		}
		seen[file.ID] = true
		label := "- " + plainMarkdown(file.label())
		if file.isImage() {
			switch {
			case attempts >= maxImages || left <= 0 || file.Size > min(left, maxAttachmentBytes):
				label += "（超出图片大小或数量限制）"
			case !images:
				attempts++
				detail.ImagesDeferred++
				left -= max(0, file.Size)
				label += "（可加载图片）"
			default:
				attempts++
				image, err := client.downloadImage(imageContext, file, min(left, maxAttachmentBytes))
				if err != nil {
					label += "（图片未能下载）"
				} else {
					detail.Images = append(detail.Images, image)
					left -= int64(len(image.Base64))
				}
			}
		}
		lines = append(lines, label)
	}
	return lines
}
