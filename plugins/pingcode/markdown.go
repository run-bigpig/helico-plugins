package main

import (
	"net/url"
	"strconv"
	"strings"

	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/base"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/commonmark"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"github.com/run-bigpig/helico-plugins/sdk/source"
)

var markdownConverter = newMarkdownConverter(false)
var inlineMarkdownConverter = newMarkdownConverter(true)

func newMarkdownConverter(inline bool) *converter.Converter {
	markdown := converter.NewConverter(converter.WithPlugins(base.NewBasePlugin(),
		commonmark.NewCommonmarkPlugin(commonmark.WithHeadingStyle(commonmark.HeadingStyleATX))))
	markdown.Register.PreRenderer(func(_ converter.Context, document *html.Node) {
	nodes:
		for node := range document.Descendants() {
			switch node.DataAtom {
			case atom.Img:
				if inline {
					for _, attribute := range node.Attr {
						if attribute.Key == "src" && strings.HasPrefix(attribute.Val, "helico-source-image:") {
							continue nodes
						}
					}
				}
				// The renderer only receives the label. Image URLs stay with the downloader.
				label := source.ClipText(imageLabel(node), 120)
				node.Type, node.Data, node.DataAtom, node.Attr = html.TextNode, "（"+label+"）", 0, nil
			case atom.A:
				for _, attribute := range node.Attr {
					if attribute.Key == "href" {
						address, err := url.Parse(strings.TrimSpace(attribute.Val))
						if err != nil || !webAddress(address) {
							node.Attr = nil
						}
					}
				}
			}
		}
	}, converter.PriorityEarly)
	return markdown
}

func imageLabel(node *html.Node) string {
	for _, attribute := range node.Attr {
		if attribute.Key == "alt" {
			if label := strings.TrimSpace(attribute.Val); label != "" {
				return label
			}
		}
	}
	return "图片"
}

func (client apiClient) describe(row workItem) (string, []attachment) {
	document, err := html.Parse(strings.NewReader(row.Description))
	if err != nil {
		return plainMarkdown(row.Description), nil
	}
	var images []attachment
	for node := range document.Descendants() {
		if node.Type != html.ElementNode || node.DataAtom != atom.Img {
			continue
		}
		var src, original string
		var size int64
		for _, attribute := range node.Attr {
			switch attribute.Key {
			case "src":
				src = attribute.Val
			case "originurl":
				original = attribute.Val
			case "size":
				if bytes, err := strconv.ParseInt(attribute.Val, 10, 64); err == nil {
					size = max(bytes, 0)
				}
			}
		}
		image, found := client.descriptionImage(src, imageLabel(node), row.PublicImageToken, size)
		if !found && original != "" {
			image, found = client.descriptionImage(original, imageLabel(node), row.PublicImageToken, size)
		}
		node.Attr = []html.Attribute{{Key: "alt", Val: source.ClipText(imageLabel(node), 120)}}
		if found {
			images = append(images, image)
			node.Attr = append(node.Attr, html.Attribute{Key: "src", Val: "helico-source-image:" + image.ID})
		}
	}
	markdown, err := inlineMarkdownConverter.ConvertNode(document)
	if err != nil {
		return plainMarkdown(row.Description), images
	}
	return string(markdown), images
}

func richMarkdown(source string) string {
	markdown, err := markdownConverter.ConvertString(source)
	if err != nil {
		return plainMarkdown(source)
	}
	return markdown
}

var markdownText = strings.NewReplacer("\\", "\\\\", "*", "\\*", "_", "\\_", "`", "\\`", "[", "\\[", "]", "\\]", "<", "&lt;", ">", "&gt;")

func plainMarkdown(source string) string {
	return markdownText.Replace(strings.Join(strings.Fields(source), " "))
}
