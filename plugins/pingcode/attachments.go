package main

import (
	"cmp"
	"context"
	"fmt"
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
	cloudImageHost     = "atlas.pingcode.com"
	publicImagePath    = "/files/public/"
)

type attachment struct {
	ID, Title, Type string
	Size            int64
	FileType        string `json:"file_type"`
	DownloadURL     string `json:"download_url"`
	inline          bool
}

func (file attachment) label() string {
	return source.ClipText(cmp.Or(file.Title, file.ID, "文件"), 120)
}

func (file attachment) isImage() bool {
	return itemKey.MatchString(file.ID) && file.Type == "file" && file.FileType == "image"
}

type imageData struct {
	Name      string `json:"name"`
	Base64    []byte `json:"base64"`
	Reference string `json:"reference,omitempty"`
}

func (client apiClient) descriptionImage(src, title, token string, size int64) (attachment, bool) {
	base, err := url.Parse(client.base)
	if err != nil {
		return attachment{}, false
	}
	origin := &url.URL{Scheme: base.Scheme, Host: base.Host}
	address, err := origin.Parse(strings.TrimSpace(src))
	if err != nil || !webAddress(address) || address.Scheme != base.Scheme || address.RawPath != "" {
		return attachment{}, false
	}
	cloud := client.base == defaultAPIBase && strings.EqualFold(address.Host, cloudImageHost)
	if !cloud && !strings.EqualFold(address.Host, base.Host) {
		return attachment{}, false
	}
	id, found := strings.CutPrefix(strings.TrimSuffix(address.Path, "/origin-url"), publicImagePath)
	if !found || !itemKey.MatchString(id) {
		return attachment{}, false
	}
	imageURL := url.URL{Scheme: address.Scheme, Host: address.Host, Path: publicImagePath + id}
	if token != "" {
		imageURL.RawQuery = url.Values{"token": {token}}.Encode()
	}
	return attachment{ID: id, Title: title, Type: "file", FileType: "image", Size: size, DownloadURL: imageURL.String(), inline: true}, true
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
	item, err := client.workItem(ctx, key, false)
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

func (client apiClient) downloadImage(ctx context.Context, file attachment, limit int64) (imageData, error) {
	if file.Size > limit {
		return imageData{}, fault("response-too-large", "PingCode 图片附件过大")
	}
	base, _ := url.Parse(client.base)
	address, err := base.Parse(file.DownloadURL)
	if file.DownloadURL == "" || err != nil {
		return imageData{}, fault("request-failed", "PingCode 图片地址无效")
	}
	for redirects := 0; redirects <= 3; redirects++ {
		if !webAddress(address) || base.Scheme == "https" && address.Scheme != "https" {
			return imageData{}, fault("request-failed", "PingCode 图片地址无效")
		}
		request, err := newGET(ctx, address.String(), "image/*")
		if err != nil {
			return imageData{}, err
		}
		response, err := client.send(request)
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
			if file.inline && !strings.EqualFold(next.Host, address.Host) {
				if token := address.Query().Get("token"); token != "" && next.Query().Get("token") == token {
					return imageData{}, fault("request-failed", "PingCode 正文图片重定向地址无效")
				}
			}
			address = next
		default:
			response.Body.Close()
			return imageData{}, fault("request-failed", fmt.Sprintf("PingCode 图片下载失败（HTTP %d）", response.StatusCode))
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
		listed := !file.inline
		if file.isImage() {
			switch {
			case attempts >= maxImages || left <= 0 || file.Size > min(left, maxAttachmentBytes):
				listed = true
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
					listed = true
					label += "（图片未能下载）"
				} else {
					if file.inline {
						image.Reference = file.ID
					}
					detail.Images = append(detail.Images, image)
					left -= int64(len(image.Base64))
				}
			}
		}
		if listed {
			lines = append(lines, label)
		}
	}
	return lines
}
