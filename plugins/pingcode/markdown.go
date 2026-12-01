package main

import (
	"net/url"
	"strings"

	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/base"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/commonmark"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"github.com/run-bigpig/helico-plugins/sdk/source"
)

var markdownConverter = newMarkdownConverter()

func newMarkdownConverter() *converter.Converter {
	markdown := converter.NewConverter(converter.WithPlugins(base.NewBasePlugin(),
		commonmark.NewCommonmarkPlugin(commonmark.WithHeadingStyle(commonmark.HeadingStyleATX))))
	markdown.Register.PreRenderer(func(_ converter.Context, document *html.Node) {
		for node := range document.Descendants() {
			switch node.DataAtom {
			case atom.Img:
				// Inline image URLs may contain access tokens; images are loaded via attachment metadata.
				label := "图片"
				for _, attribute := range node.Attr {
					if attribute.Key == "alt" && attribute.Val != "" {
						label = source.ClipText(attribute.Val, 120)
					}
				}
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
