package telegram

import (
	"fmt"
	"html"
	"regexp"
	"strings"
	"time"

	"xpost/internal/progress"
)

const progressWidth = 24

// placeholderFigure shows the uploaded A2 image. Messages using it must attach
// the matching rich_message.media entry (see placeholderMedia).
const placeholderFigure = `<figure><img src="tg://photo?id=placeholder"/></figure>`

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

// progressHTML renders one progress frame: the bar, what the parse is doing now,
// and how long it has been running. The via link and trace id live in a
// <footer>, exactly like the final rich message.
func progressHTML(style progressStyle, ratio float64, status, link, traceID string) string {
	ratio = min(max(ratio, 0), 1)
	filled := min(int(float64(progressWidth)*ratio+0.5), progressWidth)
	bar := strings.Repeat(style.fill, filled) + strings.Repeat(style.empty, progressWidth-filled)
	var out strings.Builder
	out.WriteString(fmt.Sprintf("<p>[%s] %d%%</p>", bar, int(ratio*100+0.5)))
	out.WriteString(status)
	out.WriteString(progressFooter(link, traceID))
	return out.String()
}

// progressStatusPattern matches exactly what progressStatus renders. The audit
// uses it to tell a progress frame from a post that merely quotes a bar.
var progressStatusPattern = regexp.MustCompile(`^<p>(?:[^<]+<br/>){1,2}(?:已用时|解析用时) [^<]+</p>`)

// progressStatus renders the stage, an optional retry/fallback line, and the
// elapsed time. Once parsing is over the time is labelled as the parse duration,
// because it no longer advances while Telegram processes the final message.
func progressStatus(snapshot progress.Snapshot, elapsed time.Duration) string {
	label := "已用时"
	if snapshot.Stage == progress.StageSend {
		label = "解析用时"
	}
	lines := []string{stageText(snapshot)}
	if note := noteText(snapshot.Note); note != "" {
		lines = append(lines, "↻ "+note)
	}
	lines = append(lines, label+" "+elapsedText(elapsed))
	return "<p>" + strings.Join(lines, "<br/>") + "</p>"
}

func stageText(snapshot progress.Snapshot) string {
	switch snapshot.Stage {
	case progress.StageResolve:
		return "正在查找文章所在的帖子"
	case progress.StageFetch:
		return "正在读取帖子"
	case progress.StageContext:
		return "正在读取上文与引用"
	case progress.StageTranslate:
		switch {
		case snapshot.Done >= snapshot.Total:
			return "翻译完成，正在整理内容"
		case snapshot.Total > 1:
			return fmt.Sprintf("正在翻译（已完成 %d/%d）", snapshot.Done, snapshot.Total)
		default:
			return "正在翻译"
		}
	case progress.StageSend:
		return "解析完成，正在发送到 Telegram"
	default:
		return "正在解析"
	}
}

func noteText(note progress.Note) string {
	attempt := ""
	switch {
	case note.Attempt > 0 && note.Max > 0:
		attempt = fmt.Sprintf("（第 %d/%d 次）", note.Attempt, note.Max)
	case note.Attempt > 0:
		attempt = fmt.Sprintf("（第 %d 次）", note.Attempt)
	}
	switch note.Kind {
	case progress.NoteMirrorSlow:
		return "数据源响应较慢，已同时请求备用源"
	case progress.NoteMirrorRetry:
		return "读取失败，正在重试" + attempt
	case progress.NoteMirrorFallback:
		return "主数据源失败，正在尝试备用源"
	case progress.NoteTranslateRetry:
		return "翻译失败，正在重试" + attempt
	case progress.NoteTranslateFallback:
		return fmt.Sprintf("翻译服务不可用，已切换到备用服务（%d/%d）", note.Attempt, note.Max)
	case progress.NoteSendRetry:
		return "Telegram 未接受，正在简化内容后重发" + attempt
	default:
		return ""
	}
}

func elapsedText(elapsed time.Duration) string {
	seconds := int(elapsed / time.Second)
	if seconds < 60 {
		return fmt.Sprintf("%d 秒", seconds)
	}
	return fmt.Sprintf("%d 分 %02d 秒", seconds/60, seconds%60)
}

// stageRatio maps a stage to the bar. Translation is the only stage with
// countable work, so it is the only one that fills in gradually.
func stageRatio(snapshot progress.Snapshot) float64 {
	switch snapshot.Stage {
	case progress.StageResolve:
		return 0.20
	case progress.StageFetch:
		return 0.35
	case progress.StageContext:
		return 0.50
	case progress.StageTranslate:
		if snapshot.Total == 0 {
			return 0.60
		}
		return 0.60 + 0.25*float64(snapshot.Done)/float64(snapshot.Total)
	case progress.StageSend:
		return 0.90
	default:
		return 0.15
	}
}

// waitingHTML renders the initial placeholder. A parse that finishes within
// progressInterval replaces it directly; a slower one turns it into progress
// frames first.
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
	out.WriteString(placeholderFigure)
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
