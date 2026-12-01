package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
	"golang.org/x/net/html"

	"github.com/run-bigpig/helico-plugins/sdk/source"
)

const maxImageReferences = 100

type imageLink struct{ address, name, canonical string }
type imageReference struct{ id, address, name string }

func htmlImages(source []byte, limit int) []imageLink {
	var images []imageLink
	parse := html.NewTokenizer(bytes.NewReader(source))
	for len(images) < limit {
		switch parse.Next() {
		case html.ErrorToken:
			return images
		case html.StartTagToken, html.SelfClosingTagToken:
			tag := parse.Token()
			if tag.Data != "img" {
				continue
			}
			var image imageLink
			for _, attribute := range tag.Attr {
				switch attribute.Key {
				case "src":
					image.address = attribute.Val
				case "alt":
					image.name = attribute.Val
				case "data-canonical-src":
					image.canonical = attribute.Val
				}
			}
			if image.address != "" {
				images = append(images, image)
			}
		}
	}
	return images
}

func markdownImages(source []byte) []imageLink {
	var images []imageLink
	root := goldmark.DefaultParser().Parse(text.NewReader(source))
	_ = ast.Walk(root, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		if len(images) >= maxImageReferences {
			return ast.WalkStop, nil
		}
		switch value := node.(type) {
		case *ast.Image:
			destination := util.URLEscape(value.Destination, true)
			images = append(images, imageLink{address: string(destination), name: string(value.Text(source))})
			return ast.WalkSkipChildren, nil
		case *ast.RawHTML:
			images = append(images, htmlImages(value.Segments.Value(source), maxImageReferences-len(images))...)
		case *ast.HTMLBlock:
			images = append(images, htmlImages(value.Text(source), maxImageReferences-len(images))...)
		}
		return ast.WalkContinue, nil
	})
	return images
}

func secureImageLink(base *url.URL, input string) (*url.URL, bool) {
	target, err := base.Parse(input)
	if err != nil || target.Scheme != "https" || target.User != nil || target.Host == "" ||
		target.Port() != "" && target.Port() != "443" {
		return nil, false
	}
	target.Host = strings.ToLower(target.Hostname())
	if target.Path == "" {
		target.Path = "/"
	}
	target.Fragment, target.RawFragment = "", ""
	return target, true
}

func collectImages(markdown, address string, rendered *string) []imageReference {
	base, err := url.Parse(address)
	if err != nil {
		return nil
	}
	raw := markdownImages([]byte(source.ClipText(markdown, 50_000)))
	links := raw
	if rendered != nil {
		links = htmlImages([]byte(*rendered), maxImageReferences)
	}
	seen := map[string]bool{}
	var found []imageReference
	for index, link := range links {
		remote, ok := secureImageLink(base, link.address)
		if !ok {
			continue
		}
		canonical := link.canonical
		if canonical == "" && len(raw) == len(links) {
			canonical = raw[index].address
		}
		if canonical == "" {
			canonical = link.address
		}
		origin, err := base.Parse(canonical)
		if err != nil {
			continue
		}
		origin.Fragment, origin.RawFragment = "", ""
		origin.Host = strings.ToLower(origin.Host)
		if origin.Scheme == "https" && origin.Port() == "443" || origin.Scheme == "http" && origin.Port() == "80" {
			origin.Host = origin.Hostname()
		}
		if origin.Hostname() == "private-user-images.githubusercontent.com" {
			origin.RawQuery, origin.ForceQuery = "", false
		}
		id := fmt.Sprintf("%x", sha256.Sum256([]byte(origin.String())))
		if seen[id] {
			continue
		}
		name := strings.TrimSpace(link.name)
		if name == "" && len(raw) == len(links) {
			name = strings.TrimSpace(raw[index].name)
		}
		if name == "" {
			name = path.Base(origin.Path)
			if name == "/" || name == "." {
				name = "GitHub image"
			}
		}
		name = strings.NewReplacer("\n", " ", "\r", " ", "\t", " ").Replace(name)
		found = append(found, imageReference{id: id, address: remote.String(), name: source.ClipText(name, 120)})
		seen[id] = true
	}
	return found
}

var (
	blobImage     = regexp.MustCompile(`^/([^/]+/[^/]+)/(blob|raw)/(.+)$`)
	githubAsset   = regexp.MustCompile(`^/([^/]+/[^/]+/assets/[^/]+/[^/]+|user-attachments/assets/[^/]+)$`)
	imageCDNHosts = map[string]bool{
		"user-images.githubusercontent.com": true, "private-user-images.githubusercontent.com": true,
		"raw.githubusercontent.com": true, "camo.githubusercontent.com": true, "media.githubusercontent.com": true,
	}
)

func imageDownloadURL(input string) (*url.URL, error) {
	address, ok := secureImageLink(&url.URL{}, input)
	if ok && address.Host == "github.com" {
		if blob := blobImage.FindStringSubmatch(address.EscapedPath()); blob != nil {
			raw, err := url.Parse("https://raw.githubusercontent.com/" + blob[1] + "/" + blob[3])
			if err == nil {
				raw.RawQuery = address.RawQuery
				return raw, nil
			}
		}
		if githubAsset.MatchString(address.Path) {
			return address, nil
		}
	}
	if ok && imageCDNHosts[address.Host] {
		return address, nil
	}
	return nil, fault("forbidden", "only GitHub-hosted images can be downloaded")
}

func (client apiClient) download(ctx context.Context, input string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	httpClient := *client.http
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for hop := 0; hop <= 5; hop++ {
		address, err := imageDownloadURL(input)
		if err != nil {
			return nil, err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, address.String(), nil)
		if err != nil {
			return nil, err
		}
		request.Header.Set("Accept", "image/png,image/jpeg,image/gif,image/webp")
		request.Header.Set("User-Agent", "helico")
		if address.Host == "github.com" {
			request.Header.Set("Authorization", "Bearer "+client.token)
		}
		response, err := httpClient.Do(request)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fault("request-failed", "could not download a GitHub image")
		}
		switch response.StatusCode {
		case 301, 302, 303, 307, 308:
			redirect, err := response.Location()
			response.Body.Close()
			if err != nil || hop == 5 {
				return nil, fault("request-failed", "GitHub image redirected too many times")
			}
			input = redirect.String()
			continue
		}
		data, err := readImage(response)
		response.Body.Close()
		return data, err
	}
	return nil, fault("request-failed", "could not download a GitHub image")
}

func readImage(response *http.Response) ([]byte, error) {
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return nil, fault("request-failed", fmt.Sprintf("GitHub image download failed (%d)", response.StatusCode))
	}
	mime, _, _ := strings.Cut(response.Header.Get("Content-Type"), ";")
	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "", "image/png", "image/jpeg", "image/gif", "image/webp", "application/octet-stream":
	default:
		return nil, fault("request-failed", "GitHub attachment is not a supported image")
	}
	const maxImage = 10 * 1024 * 1024
	if response.ContentLength > maxImage {
		return nil, fault("response-too-large", "GitHub image exceeds the attachment size limit")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxImage+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxImage {
		return nil, fault("response-too-large", "GitHub image exceeds the attachment size limit")
	}
	switch http.DetectContentType(data) {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return data, nil
	default:
		return nil, fault("request-failed", "GitHub attachment is not a supported image")
	}
}
