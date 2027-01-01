package telegram

import (
	"fmt"
	"html"
	"strings"
)

const progressWidth = 24

type progressStyle struct {
	fill  string
	empty string
}

// Every style keeps all progressWidth cells visible so Telegram's HTML
// whitespace collapsing cannot make some bars look shorter or fuller than
// their percentage. Progress updates change the fill/empty characters and the
// number together; the bracket content always stays at full width.
var progressStyles = []progressStyle{
	{fill: "#", empty: "-"},
	{fill: "=", empty: "."},
	{fill: "+", empty: "-"},
	{fill: "#", empty: "."},
	{fill: "-", empty: "."},
}

func styleFor(id string) progressStyle {
	if id == "" {
		return progressStyles[0]
	}
	var sum int
	for _, char := range id {
		sum += int(char)
	}
	return progressStyles[sum%len(progressStyles)]
}

// progressHTML renders an animated progress frame. The via link and trace id
// live in a <footer>, exactly like the final rich message.
func progressHTML(style progressStyle, ratio float64, link, traceID string) string {
	if ratio < 0 {
		ratio = 0
	}
	if ratio > 1 {
		ratio = 1
	}
	filled := int(float64(progressWidth)*ratio + 0.5)
	if filled < 0 {
		filled = 0
	}
	if filled > progressWidth {
		filled = progressWidth
	}
	bar := strings.Repeat(style.fill, filled) + strings.Repeat(style.empty, progressWidth-filled)
	var out strings.Builder
	out.WriteString(fmt.Sprintf("<p>[%s] %d%%</p>", bar, int(ratio*100+0.5)))
	out.WriteString(progressFooter(link, traceID))
	return out.String()
}

// waitingHTML renders the lightweight in-progress placeholder without the old
// ASCII progress bar. The fixed A2 placeholder card stays visible for inline
// messages until the final card replaces it.
func waitingHTML(link, traceID string) string {
	return "<p>正在解析…</p>" + progressFooter(link, traceID)
}

// placeholderHTML renders the media-free placeholder shown before any progress
// frame. Telegram rejects remote media inside inline rich messages, so the A2
// card is only a thumbnail in the inline result list. The sent message carries
// no upstream data and no percentage; the chosen message moves to the progress
// animation in place before the final card replaces it.
func placeholderHTML(link, traceID string) string {
	var out strings.Builder
	out.WriteString("<p>正在解析…</p>")
	out.WriteString(progressFooter(link, traceID))
	return out.String()
}

// placeholderCardHTML references the fixed placeholder image already uploaded
// to Telegram. Inline rich content rejects external media URLs but accepts a
// previously uploaded file through tg://photo?id= and rich_message.media.
func placeholderCardHTML(link, traceID string) string {
	var out strings.Builder
	out.WriteString(`<figure><img src="tg://photo?id=placeholder"/></figure>`)
	out.WriteString(progressFooter(link, traceID))
	return out.String()
}

func progressFooter(link, traceID string) string {
	link = strings.TrimSpace(link)
	if link == "" && traceID == "" {
		return ""
	}
	var out strings.Builder
	out.WriteString("<footer>")
	if link != "" {
		out.WriteString(`<a href="`)
		out.WriteString(html.EscapeString(link))
		out.WriteString(`">`)
		out.WriteString(html.EscapeString(link))
		out.WriteString("</a>")
	}
	if traceID != "" {
		if link != "" {
			out.WriteString("<br/>")
		}
		out.WriteString("#")
		out.WriteString(html.EscapeString(traceID))
	}
	out.WriteString("</footer>")
	return out.String()
}
