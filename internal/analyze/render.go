package analyze

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"strings"

	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
)

var (
	markdownEngine = goldmark.New(
		goldmark.WithExtensions(
			extension.Table,
			extension.Strikethrough,
			extension.Linkify,
		),
		// Unsafe HTML is disabled by default in goldmark, matching html=False in markdown-it-py.
	)

	chromaFormatter = chromahtml.New(
		chromahtml.WithClasses(true),
		chromahtml.PreventSurroundingPre(true),
	)
)

var lexerAlias = map[string]string{
	"csharp":     "csharp",
	"cpp":        "cpp",
	"c":          "c",
	"javascript": "javascript",
	"typescript": "typescript",
	"jsx":        "jsx",
	"tsx":        "tsx",
	"python":     "python",
	"go":         "go",
	"rust":       "rust",
	"java":       "java",
	"kotlin":     "kotlin",
	"bash":       "bash",
	"powershell": "powershell",
	"sql":        "sql",
	"html":       "html",
	"css":        "css",
	"scss":       "scss",
	"json":       "json",
	"yaml":       "yaml",
	"toml":       "toml",
	"ini":        "ini",
	"xml":        "xml",
	"docker":     "docker",
	"make":       "make",
	"verilog":    "verilog",
	"vhdl":       "vhdl",
	"asm":        "nasm",
	"lua":        "lua",
	"php":        "php",
	"ruby":       "ruby",
	"swift":      "swift",
	"dart":       "dart",
	"scala":      "scala",
	"perl":       "perl",
	"r":          "r",
	"objectivec": "objective-c",
	"vue":        "vue",
}

// RenderMarkdown converts Markdown to safe HTML (no raw HTML allowed).
func RenderMarkdown(text string) string {
	var buf bytes.Buffer
	if err := markdownEngine.Convert([]byte(text), &buf); err != nil {
		return `<pre class="plain">` + html.EscapeString(text) + `</pre>`
	}
	return buf.String()
}

// RenderHTMLSafe renders content with panic recovery so malformed inputs fall back cleanly.
func RenderHTMLSafe(text string, a Analysis) (out string) {
	defer func() {
		if r := recover(); r != nil {
			out = `<pre class="plain">` + html.EscapeString(text) + `</pre>`
		}
	}()
	return RenderHTML(text, a)
}

func RenderHTML(text string, a Analysis) string {
	switch a.Kind {
	case KindMarkdown:
		return `<div class="prose">` + RenderMarkdown(text) + `</div>`
	case KindCode:
		return renderCode(text, a)
	case KindLog:
		return renderLog(text)
	case KindDiff:
		return renderDiff(text)
	case KindTable:
		return renderTable(text)
	case KindJSON, "ini", "yaml", "toml":
		return renderJSON(text)
	case KindStacktrace:
		return renderStacktrace(text)
	case KindURLs:
		return renderURLs(text)
	default:
		if reLevel.MatchString(text) && reTimeStart.MatchString(text) {
			return renderLog(text)
		}
		return `<pre class="plain">` + html.EscapeString(text) + `</pre>`
	}
}

// HighlightCode highlights code using Chroma with Pygments-compatible CSS classes.
func HighlightCode(text, language string) string {
	alias := language
	if mapped, ok := lexerAlias[language]; ok {
		alias = mapped
	}
	lexer := lexers.Get(alias)
	if lexer == nil && alias == "" {
		lexer = lexers.Analyse(text)
	}
	if lexer == nil {
		return html.EscapeString(text)
	}
	iterator, err := lexer.Tokenise(nil, text)
	if err != nil {
		return html.EscapeString(text)
	}
	var buf bytes.Buffer
	if err := chromaFormatter.Format(&buf, styles.Fallback, iterator); err != nil {
		return html.EscapeString(text)
	}
	return buf.String()
}

func renderCode(text string, a Analysis) string {
	body := HighlightCode(text, a.Language)
	label := LanguageLabels[a.Language]
	if label == "" {
		label = a.Language
	}
	badge := ""
	if label != "" {
		badge = `<span class="code-lang">` + html.EscapeString(label) + `</span>`
	}
	return `<div class="code-block">` + badge + `<pre class="hl"><code>` + body + `</code></pre></div>`
}

func renderJSON(text string) string {
	pretty := text
	var parsed any
	if err := json.Unmarshal([]byte(text), &parsed); err == nil {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(parsed); err == nil {
			pretty = strings.TrimRight(buf.String(), "\n")
		}
	}
	body := HighlightCode(pretty, "json")
	return `<div class="code-block"><span class="code-lang">JSON</span><pre class="hl"><code>` + body + `</code></pre></div>`
}

func renderLog(text string) string {
	var b strings.Builder
	b.WriteString(`<div class="log">`)
	for _, raw := range splitLines(text) {
		if strings.TrimSpace(raw) == "" {
			b.WriteString(`<div class="log-row log-blank"></div>`)
			continue
		}
		level := ""
		rawLevel := ""
		if m := reLevel.FindStringSubmatch(raw); m != nil {
			rawLevel = m[1]
			level = strings.ReplaceAll(strings.ToUpper(rawLevel), "WARNING", "WARN")
		}
		classes := "log-row"
		if level != "" {
			classes += " log-" + strings.ToLower(level)
		}
		timeText := ""
		if loc := reTimeStart.FindStringIndex(raw); loc != nil {
			timeText = strings.TrimSpace(raw[:loc[1]])
		} else if loc := reTimeAlt.FindStringIndex(raw); loc != nil {
			timeText = strings.TrimSpace(raw[:loc[1]])
		}
		message := raw
		if level != "" {
			message = strings.TrimSpace(strings.Replace(raw, rawLevel, "", 1))
			if timeText != "" && strings.HasPrefix(message, timeText) {
				message = strings.TrimSpace(message[len(timeText):])
			}
		}
		if message == "" {
			message = raw
		}
		b.WriteString(`<div class="`)
		b.WriteString(classes)
		b.WriteString(`">`)
		if timeText != "" {
			b.WriteString(`<span class="log-time">`)
			b.WriteString(html.EscapeString(timeText))
			b.WriteString(`</span>`)
		}
		if level != "" {
			b.WriteString(`<span class="log-level">`)
			b.WriteString(html.EscapeString(level))
			b.WriteString(`</span>`)
		}
		b.WriteString(`<span class="log-msg">`)
		b.WriteString(html.EscapeString(message))
		b.WriteString(`</span></div>`)
	}
	b.WriteString(`</div>`)
	return b.String()
}

func renderDiff(text string) string {
	var b strings.Builder
	b.WriteString(`<div class="diff">`)
	for _, raw := range splitLines(text) {
		esc := html.EscapeString(raw)
		switch {
		case reDiffHunk.MatchString(raw):
			b.WriteString(`<div class="diff-line diff-hunk">` + esc + `</div>`)
		case strings.HasPrefix(raw, "+++") || strings.HasPrefix(raw, "---"):
			b.WriteString(`<div class="diff-line diff-file">` + esc + `</div>`)
		case strings.HasPrefix(raw, "+"):
			b.WriteString(`<div class="diff-line diff-add">` + esc + `</div>`)
		case strings.HasPrefix(raw, "-"):
			b.WriteString(`<div class="diff-line diff-del">` + esc + `</div>`)
		case strings.HasPrefix(raw, "@@"):
			b.WriteString(`<div class="diff-line diff-hunk">` + esc + `</div>`)
		default:
			if esc == "" {
				esc = "&nbsp;"
			}
			b.WriteString(`<div class="diff-line">` + esc + `</div>`)
		}
	}
	b.WriteString(`</div>`)
	return b.String()
}

func renderTable(text string) string {
	tbl := parseTable(text)
	if tbl == nil {
		return `<pre class="plain">` + html.EscapeString(text) + `</pre>`
	}
	var b strings.Builder
	b.WriteString(`<div class="table-scroll"><table class="data-table"><thead><tr>`)
	for _, cell := range tbl.header {
		b.WriteString(`<th>` + html.EscapeString(cell) + `</th>`)
	}
	b.WriteString(`</tr></thead><tbody>`)
	limit := len(tbl.rows)
	if limit > 2000 {
		limit = 2000
	}
	for _, row := range tbl.rows[:limit] {
		b.WriteString(`<tr>`)
		for _, cell := range row {
			b.WriteString(`<td>` + html.EscapeString(cell) + `</td>`)
		}
		b.WriteString(`</tr>`)
	}
	b.WriteString(`</tbody></table></div>`)
	if len(tbl.rows) > 2000 {
		b.WriteString(fmt.Sprintf(`<p class="table-note">仅显示前 2000 行，共 %d 行</p>`, len(tbl.rows)))
	}
	return b.String()
}

func renderStacktrace(text string) string {
	var b strings.Builder
	b.WriteString(`<div class="trace">`)
	for _, raw := range splitLines(text) {
		esc := html.EscapeString(raw)
		switch {
		case reStackPy.MatchString(raw) || reStackErrHead.MatchString(raw):
			b.WriteString(`<div class="trace-line trace-head">` + esc + `</div>`)
		case reStackFile.MatchString(raw):
			b.WriteString(`<div class="trace-line trace-frame">` + esc + `</div>`)
		case strings.HasPrefix(strings.TrimSpace(raw), "^"):
			b.WriteString(`<div class="trace-line trace-caret">` + esc + `</div>`)
		default:
			if esc == "" {
				esc = "&nbsp;"
			}
			b.WriteString(`<div class="trace-line">` + esc + `</div>`)
		}
	}
	b.WriteString(`</div>`)
	return b.String()
}

func renderURLs(text string) string {
	var b strings.Builder
	b.WriteString(`<ul class="url-list">`)
	for _, raw := range nonEmptyLines(splitLines(text)) {
		m := reURLLine.FindStringSubmatch(raw)
		if m == nil {
			continue
		}
		commented, rawURL, tag := m[1], m[2], m[3]
		css := ""
		prefix := ""
		if commented != "" {
			css = ` class="url-commented"`
			prefix = `<span class="url-tag">#</span>`
		}
		suffix := ""
		if tag != "" {
			suffix = ` <span class="url-tag">#` + html.EscapeString(tag) + `</span>`
		}
		escURL := html.EscapeString(rawURL)
		b.WriteString(`<li` + css + `>` + prefix + `<a href="` + escURL + `" rel="noreferrer noopener" target="_blank">` + escURL + `</a>` + suffix + `</li>`)
	}
	b.WriteString(`</ul>`)
	return b.String()
}
