package analyze

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	KindText       = "text"
	KindCode       = "code"
	KindLog        = "log"
	KindDiff       = "diff"
	KindTable      = "table"
	KindJSON       = "json"
	KindMarkdown   = "markdown"
	KindStacktrace = "stacktrace"
	KindURLs       = "urls"
	KindImage      = "image"
	KindBinary     = "binary"

	TextSniffBytes        = 256 * 1024
	DefaultAnalyzeTimeout = 5 * time.Second
)

// KindOrder preserves the exact display order used by the frontend dropdown.
var KindOrder = []string{
	KindText,
	KindCode,
	KindLog,
	KindDiff,
	KindTable,
	KindJSON,
	KindMarkdown,
	KindStacktrace,
	KindURLs,
	KindImage,
	KindBinary,
}

var KindLabels = map[string]string{
	KindText:       "纯文本",
	KindCode:       "代码",
	KindLog:        "日志",
	KindDiff:       "Diff",
	KindTable:      "表格",
	KindJSON:       "JSON",
	KindMarkdown:   "Markdown",
	KindStacktrace: "堆栈",
	KindURLs:       "链接列表",
	KindImage:      "图片",
	KindBinary:     "文件",
}

var LanguageLabels = map[string]string{
	"python":     "Python",
	"javascript": "JavaScript",
	"typescript": "TypeScript",
	"tsx":        "TSX",
	"jsx":        "JSX",
	"java":       "Java",
	"kotlin":     "Kotlin",
	"c":          "C",
	"cpp":        "C++",
	"csharp":     "C#",
	"go":         "Go",
	"rust":       "Rust",
	"bash":       "Shell",
	"powershell": "PowerShell",
	"sql":        "SQL",
	"html":       "HTML",
	"css":        "CSS",
	"scss":       "SCSS",
	"json":       "JSON",
	"yaml":       "YAML",
	"toml":       "TOML",
	"ini":        "INI",
	"xml":        "XML",
	"docker":     "Dockerfile",
	"make":       "Makefile",
	"verilog":    "Verilog",
	"vhdl":       "VHDL",
	"asm":        "汇编",
	"lua":        "Lua",
	"php":        "PHP",
	"ruby":       "Ruby",
	"swift":      "Swift",
	"dart":       "Dart",
	"scala":      "Scala",
	"perl":       "Perl",
	"r":          "R",
	"matlab":     "MATLAB",
	"objectivec": "Objective-C",
	"lisp":       "Lisp",
	"haskell":    "Haskell",
	"vue":        "Vue",
}

// Analysis holds content detection results.
type Analysis struct {
	Kind       string         `json:"kind"`
	Confidence float64        `json:"confidence"`
	Signals    []string       `json:"signals"`
	Language   string         `json:"language"`
	Meta       map[string]any `json:"meta"`
}

// ToMap converts Analysis into the exact JSON structure expected by the frontend.
func (a Analysis) ToMap() map[string]any {
	kindLabel := KindLabels[a.Kind]
	if kindLabel == "" {
		kindLabel = a.Kind
	}
	var lang any
	langLabel := ""
	if a.Language != "" {
		lang = a.Language
		if l, ok := LanguageLabels[a.Language]; ok {
			langLabel = l
		} else {
			langLabel = a.Language
		}
	}
	sigs := a.Signals
	if sigs == nil {
		sigs = []string{}
	}
	meta := a.Meta
	if meta == nil {
		meta = map[string]any{}
	}
	return map[string]any{
		"kind":           a.Kind,
		"kind_label":     kindLabel,
		"confidence":     math.Round(a.Confidence*100) / 100,
		"signals":        sigs,
		"language":       lang,
		"language_label": langLabel,
		"meta":           meta,
	}
}

// All regexes use Go's RE2 engine (guaranteed O(n) linear time, zero ReDoS).
var (
	reLevel            = regexp.MustCompile(`(?i)\b(TRACE|DEBUG|INFO|NOTICE|WARN|WARNING|ERROR|ERR|FATAL|CRITICAL|SEVERE)\b`)
	reTimeStart        = regexp.MustCompile(`^\s*[\[\(]?(?:\d{4}-\d{2}-\d{2}[T ])?\d{2}:\d{2}:\d{2}`)
	reTimeAlt          = regexp.MustCompile(`^\s*\[?\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}`)
	reDiffHunk         = regexp.MustCompile(`^@@+ .* @@+`)
	reDiffFile         = regexp.MustCompile(`^(?:---|\+\+\+) `)
	reMarkdownHeading  = regexp.MustCompile(`^#{1,6}\s+\S`)
	reMarkdownFence    = regexp.MustCompile("^(?:```|~~~)")
	reMarkdownList     = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])\s+\S`)
	reMarkdownTableSep = regexp.MustCompile(`(?m)^\s*\|?[\s:|-]+\|[\s:|-]*$`)
	reMarkdownQuote    = regexp.MustCompile(`(?m)^\s*> `)
	reMarkdownLink     = regexp.MustCompile(`\[[^\]]+\]\([^)]+\)`)
	reMarkdownBold     = regexp.MustCompile(`\*\*[^*\n]+\*\*`)
	reURLLine          = regexp.MustCompile(`^\s*(#?)(https?://\S+)(?:\s+#(\S*))?\s*$`)
	reStackPy          = regexp.MustCompile(`^Traceback \(most recent call last\):`)
	reStackJava        = regexp.MustCompile(`^\s+at [\w.$]+\([\w.]+:\d+\)`)
	reStackJS          = regexp.MustCompile(`^\s+at .+ \(.+:\d+:\d+\)`)
	reStackCS          = regexp.MustCompile(`^\s+at .+ in .+:line \d+`)
	reStackFile        = regexp.MustCompile(`(?:File "([^"]+)", line (\d+))|(?:\(([\w.$]+\.\w+):(\d+)\))`)
	reStackPyFile      = regexp.MustCompile(`File "[^"]+", line \d+`)
	reStackErrLine     = regexp.MustCompile(`(?m)^\w*(Error|Exception)\b.*:`)
	reStackErrHead     = regexp.MustCompile(`^\w*(?:Error|Exception)\b`)
	reIdent            = regexp.MustCompile(`\b(def|class|function|func|fn|sub|var|let|const|return|import|from|package|public|private|static|void|int|char|float|double|struct|enum|interface|impl|trait|namespace|using|include|template|typedef)\b`)
	reIndented         = regexp.MustCompile(`^[ \t]{2,}\S`)
	rePunctEnd         = regexp.MustCompile(`[;{}]\s*$`)
	rePunctStart       = regexp.MustCompile(`^\s*[})\]]`)
	reCJKSentence      = regexp.MustCompile(`[，。！？；：、“”‘’（）《》]`)
	reCJK              = regexp.MustCompile(`[\x{4e00}-\x{9fff}]`)
	reKeyLine          = regexp.MustCompile(`^[\w.\-/\[\]]+\s*$`)
	reDataCell         = regexp.MustCompile(`^[A-Za-z0-9_.:/%+\-]*$`)
	reSectionHeader    = regexp.MustCompile(`^\s*\[[\w.\-]+\]\s*$`)
)

type langRule struct {
	re     *regexp.Regexp
	weight float64
}

type langSpec struct {
	name  string
	rules []langRule
}

var langPatterns = []langSpec{
	{"python", []langRule{
		{regexp.MustCompile(`(?m)^\s*def\s+\w+\s*\(.*\)\s*(?:->.*)?:\s*$`), 2},
		{regexp.MustCompile(`(?m)^\s*class\s+\w+(?:\([^)]*\))?\s*:\s*$`), 2},
		{regexp.MustCompile(`(?m)^\s*(?:from\s+[\w.]+\s+)?import\s+\w`), 2},
		{regexp.MustCompile(`(?m)^\s*@\w+(?:\(.*\))?\s*$`), 1.5},
		{regexp.MustCompile(`(?m)^\s*(?:if|elif|else|for|while|with|try|except|finally)\b[^\n]*:\s*$`), 1},
		{regexp.MustCompile(`(?m)^\s*"""`), 1.5},
		{regexp.MustCompile(`\bself\.\w+`), 1.5},
		{regexp.MustCompile(`\b(?:True|False|None)\b`), 1},
		{regexp.MustCompile(`\bprint\(`), 1},
	}},
	{"rust", []langRule{
		{regexp.MustCompile(`\bfn\s+\w+\s*\(`), 1.5},
		{regexp.MustCompile(`\blet\s+(?:mut\s+)?\w+`), 1.5},
		{regexp.MustCompile(`(?m)^\s*use\s+[\w:]+;`), 1.5},
		{regexp.MustCompile(`#\[derive\(`), 2},
		{regexp.MustCompile(`\bimpl\b`), 1.5},
		{regexp.MustCompile(`\bpub\s+(?:fn|struct|enum)\b`), 1.5},
	}},
	{"go", []langRule{
		{regexp.MustCompile(`(?m)^\s*package\s+\w+`), 2},
		{regexp.MustCompile(`\bfunc\s+(?:\([^)]*\)\s*)?\w+\s*\(`), 1.5},
		{regexp.MustCompile(`:=`), 1},
		{regexp.MustCompile(`\bfmt\.\w+\(`), 1.5},
	}},
	{"java", []langRule{
		{regexp.MustCompile(`\bpublic\s+(?:final\s+)?class\s+\w+`), 1.5},
		{regexp.MustCompile(`\bSystem\.out\.print`), 2},
		{regexp.MustCompile(`(?m)^\s*import\s+java[\w.]*;`), 2},
		{regexp.MustCompile(`@Override\b`), 2},
	}},
	{"kotlin", []langRule{
		{regexp.MustCompile(`\bfun\s+\w+\s*\(`), 1.5},
		{regexp.MustCompile(`\bval\s+\w+\s*[:=]`), 1},
		{regexp.MustCompile(`(?m)^\s*package\s+[\w.]+`), 1.5},
	}},
	{"csharp", []langRule{
		{regexp.MustCompile(`\busing\s+System(?:\.\w+)*;`), 2},
		{regexp.MustCompile(`\bnamespace\s+[\w.]+`), 1.5},
		{regexp.MustCompile(`\bpublic\s+(?:sealed\s+)?class\s+\w+`), 1},
		{regexp.MustCompile(`\bConsole\.Write`), 2},
	}},
	{"cpp", []langRule{
		{regexp.MustCompile(`#include\s*<[\w./]+>`), 1.5},
		{regexp.MustCompile(`\bstd::\w+`), 2},
		{regexp.MustCompile(`\btemplate\s*<`), 1.5},
		{regexp.MustCompile(`\b(?:class|struct)\s+\w+\s*[:{]`), 1},
		{regexp.MustCompile(`(?m)^\s*using\s+namespace\s+\w+;`), 2},
	}},
	{"c", []langRule{
		{regexp.MustCompile(`#include\s*<[\w./]+\.h>`), 1.5},
		{regexp.MustCompile(`\b(?:int|void|char|float|double)\s+\w+\s*\([^;]*\)\s*\{`), 1.5},
		{regexp.MustCompile(`\bprintf\s*\(`), 1},
	}},
	{"typescript", []langRule{
		{regexp.MustCompile(`\binterface\s+\w+\s*\{`), 1.5},
		{regexp.MustCompile(`\b(?:type|enum)\s+\w+\s*[={]`), 1.5},
		{regexp.MustCompile(`:\s*(?:string|number|boolean|void|any)\b`), 1},
		{regexp.MustCompile(`\bexport\s+(?:default\s+)?(?:const|function|class)\b`), 1},
	}},
	{"javascript", []langRule{
		{regexp.MustCompile(`\bfunction\s+\w+\s*\(`), 1.5},
		{regexp.MustCompile(`=>\s*\{`), 1},
		{regexp.MustCompile(`\b(?:const|let)\s+\w+\s*=\s*(?:async\s*)?\(`), 1},
		{regexp.MustCompile(`\bconsole\.(?:log|error|warn)\(`), 1.5},
		{regexp.MustCompile(`\brequire\(\s*['"]`), 1.5},
	}},
	{"bash", []langRule{
		{regexp.MustCompile(`(?m)^#!\s*/(?:usr/)?bin/(?:env\s+)?(?:ba)?sh`), 3},
		{regexp.MustCompile(`(?m)^\s*(?:export|source|alias)\s+\w+`), 1.5},
		{regexp.MustCompile(`\$\{\w+\}|\$\(\w+`), 1},
		{regexp.MustCompile(`(?m)^\s*(?:if|for|while)\s+\[`), 1.5},
	}},
	{"powershell", []langRule{
		{regexp.MustCompile(`\b(?:Get|Set|New|Remove|Start|Stop)-\w+`), 2},
		{regexp.MustCompile(`(?m)^\s*\$\w+\s*=`), 1},
		{regexp.MustCompile(`\bWrite-Host\b|\bParam\s*\(`), 2},
	}},
	{"sql", []langRule{
		{regexp.MustCompile(`(?im)^\s*(?:SELECT|INSERT|UPDATE|DELETE|CREATE|ALTER|DROP)\b`), 1.5},
		{regexp.MustCompile(`(?i)\bFROM\s+\w+\s+(?:WHERE|JOIN|GROUP|ORDER|LIMIT)`), 1.5},
		{regexp.MustCompile(`(?i)\bWHERE\b.*=`), 1},
	}},
	{"verilog", []langRule{
		{regexp.MustCompile(`(?m)^\s*module\s+\w+`), 2},
		{regexp.MustCompile(`\balways\s*@\b|\binitial\s+begin\b`), 2},
		{regexp.MustCompile("`(?:timescale|define|include)"), 2},
		{regexp.MustCompile(`\bwire\b|\breg\b`), 1},
	}},
	{"vhdl", []langRule{
		{regexp.MustCompile(`(?i)\bentity\s+\w+\s+is\b`), 2},
		{regexp.MustCompile(`(?i)\barchitecture\s+\w+\s+of\b`), 2},
		{regexp.MustCompile(`(?i)\bstd_logic\b`), 2},
	}},
	{"asm", []langRule{
		{regexp.MustCompile(`(?m)^\s*(?:mov|push|pop|jmp|call|lea|xor|cmp)\s+\w`), 1.5},
		{regexp.MustCompile(`(?m)^\s*\.(?:text|data|section|global)\b`), 1.5},
	}},
	{"docker", []langRule{
		{regexp.MustCompile(`(?m)^\s*FROM\s+\S+`), 2},
		{regexp.MustCompile(`(?m)^\s*(?:RUN|COPY|CMD|ENTRYPOINT|WORKDIR|ENV)\s+`), 1.5},
	}},
	{"make", []langRule{
		{regexp.MustCompile(`(?m)^[\w./%-]+:[ \t]*[\w./%-]*(?:[ \t]+[\w./%-]+)*[ \t]*$`), 1},
		{regexp.MustCompile(`(?m)^\t[^\s]`), 2},
	}},
	{"yaml", []langRule{
		{regexp.MustCompile(`(?m)^---\s*$`), 1.5},
		{regexp.MustCompile(`(?m)^\s*-\s+\w+:`), 1.5},
		{regexp.MustCompile(`(?m)^\s*[\w.-]+:\s*$`), 1},
		{regexp.MustCompile(`(?m)^  +[\w.-]+:\s+\S`), 1},
		{regexp.MustCompile(`(?im)^[\w.-]+:\s+(?:true|false|null|~|\d+)\s*$`), 1},
	}},
	{"html", []langRule{
		{regexp.MustCompile(`(?i)<!doctype\s+html`), 3},
		{regexp.MustCompile(`</(?:div|span|p|body|html|head)>`), 1.5},
	}},
	{"css", []langRule{
		{regexp.MustCompile(`(?m)^\s*[.#][\w-]+\s*(?:,|\{)`), 1.5},
		{regexp.MustCompile(`(?m)^\s*[\w-]+\s*:\s*[^;]+;\s*$`), 1},
	}},
	{"lua", []langRule{
		{regexp.MustCompile(`(?m)^\s*local\s+\w+`), 2},
		{regexp.MustCompile(`\bfunction\s+[\w.:]+\s*\(`), 1.5},
		{regexp.MustCompile(`(?m)^\s*end\s*$`), 1},
	}},
	{"ruby", []langRule{
		{regexp.MustCompile(`(?m)^\s*def\s+\w+[?!]?\s*(?:\(|$)`), 1.5},
		{regexp.MustCompile(`\bputs\b|\brequire\s+['"]`), 1.5},
		{regexp.MustCompile(`(?m)^\s*end\s*$`), 1},
	}},
	{"php", []langRule{
		{regexp.MustCompile(`<\?php`), 3},
		{regexp.MustCompile(`\$\w+\s*=`), 1},
		{regexp.MustCompile(`\becho\b`), 1},
	}},
	{"swift", []langRule{
		{regexp.MustCompile(`\bfunc\s+\w+\s*\(`), 1.5},
		{regexp.MustCompile(`\b(?:let|var)\s+\w+\s*:\s*\w+`), 1},
		{regexp.MustCompile(`\bimport\s+(?:UIKit|Foundation|SwiftUI)\b`), 2},
	}},
}

var filenameLang = map[string]string{
	".py": "python", ".pyi": "python",
	".js": "javascript", ".mjs": "javascript", ".cjs": "javascript", ".jsx": "jsx",
	".ts": "typescript", ".tsx": "tsx",
	".java": "java", ".kt": "kotlin", ".kts": "kotlin",
	".cs": "csharp", ".go": "go", ".rs": "rust",
	".c": "c", ".h": "c", ".cc": "cpp", ".cpp": "cpp", ".cxx": "cpp", ".hpp": "cpp", ".hh": "cpp",
	".sh": "bash", ".bash": "bash", ".zsh": "bash", ".ps1": "powershell",
	".sql": "sql", ".html": "html", ".htm": "html", ".css": "css", ".scss": "scss",
	".json": "json", ".yaml": "yaml", ".yml": "yaml", ".toml": "toml", ".ini": "ini",
	".xml": "xml", ".v": "verilog", ".sv": "verilog", ".svh": "verilog", ".vhd": "vhdl", ".vhdl": "vhdl",
	".s": "asm", ".asm": "asm", ".lua": "lua", ".php": "php", ".rb": "ruby", ".swift": "swift",
	".dart": "dart", ".scala": "scala", ".pl": "perl", ".r": "r", ".m": "objectivec",
	".vue": "vue",
}

var filenameSpecial = map[string]string{
	"dockerfile":     "docker",
	"makefile":       "make",
	"gnumakefile":    "make",
	"cmakelists.txt": "make",
}

func Normalize(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return strings.ReplaceAll(text, "\r", "\n")
}

// AnalyzeSafe runs Analyze with panic recovery and hard timeout, guaranteeing
// malformed input can never crash or block the server.
func AnalyzeSafe(text, filename, force string, timeout time.Duration) Analysis {
	if timeout <= 0 {
		timeout = DefaultAnalyzeTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ch := make(chan Analysis, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				ch <- Analysis{Kind: KindText, Confidence: 0, Signals: []string{"识别异常，按纯文本显示"}}
			}
		}()
		ch <- Analyze(text, filename, force)
	}()

	select {
	case res := <-ch:
		return res
	case <-ctx.Done():
		return Analysis{Kind: KindText, Confidence: 0, Signals: []string{"识别超时或失败，按纯文本显示"}}
	}
}

// DecodeText checks whether head bytes represent UTF-8 (or text/* latin-1) text.
func DecodeText(head []byte, contentType string) (string, bool) {
	if len(head) == 0 {
		return "", false
	}
	isTextType := strings.HasPrefix(strings.ToLower(contentType), "text/")
	if !isTextType {
		checkLen := len(head)
		if checkLen > 4096 {
			checkLen = 4096
		}
		if bytes.IndexByte(head[:checkLen], 0) >= 0 {
			return "", false
		}
	}
	if utf8.Valid(head) {
		return string(head), true
	}
	if isTextType {
		// Decode as ISO-8859-1 / Latin-1
		runes := make([]rune, len(head))
		for i, b := range head {
			runes[i] = rune(b)
		}
		return string(runes), true
	}
	return "", false
}

// AnalyzeFileSafe inspects uploaded file head bytes safely.
func AnalyzeFileSafe(head []byte, filename, contentType string, timeout time.Duration) *Analysis {
	decoded, ok := DecodeText(head, contentType)
	if !ok {
		return nil
	}
	res := AnalyzeSafe(decoded, filename, "", timeout)
	return &res
}

func Analyze(text, filename, force string) Analysis {
	text = Normalize(text)
	if strings.TrimSpace(text) == "" {
		return Analysis{Kind: KindText, Confidence: 0.0, Signals: []string{"empty"}}
	}

	if force != "" && force != KindImage && force != KindBinary {
		if _, ok := KindLabels[force]; ok {
			return forcedAnalysis(text, force)
		}
	}

	if guard := hardGuards(text, filename); guard != nil {
		return *guard
	}

	type scored struct {
		score   float64
		reasons []string
	}
	scores := make(map[string]scored)
	offer := func(kind string, score float64, reasons []string) {
		if score <= 0 {
			return
		}
		cur, ok := scores[kind]
		if !ok || score > cur.score {
			scores[kind] = scored{score: score, reasons: reasons}
		}
	}

	s, r := scoreDiff(text)
	offer(KindDiff, s, r)
	s, r = scoreStacktrace(text)
	offer(KindStacktrace, s, r)
	s, r = scoreTable(text)
	offer(KindTable, s, r)
	s, r = scoreJSON(text)
	offer(KindJSON, s, r)
	s, r = scoreMarkdown(text)
	offer(KindMarkdown, s, r)
	s, r = scoreLog(text)
	offer(KindLog, s, r)
	s, r = scoreURLs(text)
	offer(KindURLs, s, r)
	s, r = scoreCode(text, filename)
	offer(KindCode, s, r)

	if len(scores) == 0 {
		return Analysis{Kind: KindText, Confidence: 0.3, Signals: []string{"没有匹配到明显结构"}}
	}

	priority := map[string]int{
		KindDiff:       7,
		KindStacktrace: 6,
		KindTable:      5,
		KindJSON:       4,
		KindURLs:       4,
		KindMarkdown:   3,
		KindLog:        2,
		KindCode:       1,
	}

	bestKind := ""
	var best scored
	for kind, item := range scores {
		if bestKind == "" || item.score > best.score || (item.score == best.score && priority[kind] > priority[bestKind]) {
			bestKind = kind
			best = item
		}
	}

	if best.score < 0.45 {
		reasons := best.reasons
		if len(reasons) == 0 {
			reasons = []string{"置信度不足"}
		}
		return Analysis{Kind: KindText, Confidence: best.score, Signals: reasons}
	}

	conf := best.score
	if conf > 1.0 {
		conf = 1.0
	}
	a := Analysis{Kind: bestKind, Confidence: conf, Signals: best.reasons}
	fillMeta(&a, text)
	return a
}

func forcedAnalysis(text, kind string) Analysis {
	a := Analysis{Kind: kind, Confidence: 1.0, Signals: []string{"用户手动选择"}}
	if kind == KindCode {
		lang := DetectLanguage(text, "")
		if lang == "" {
			lang = "text"
		}
		a.Language = lang
	}
	fillMeta(&a, text)
	return a
}

func hardGuards(text, filename string) *Analysis {
	if filename == "" {
		return nil
	}
	lower := strings.ToLower(filename)
	var a *Analysis
	switch {
	case strings.HasSuffix(lower, ".md") || strings.HasSuffix(lower, ".markdown"):
		a = &Analysis{Kind: KindMarkdown, Confidence: 0.98, Signals: []string{"文件名 " + filename}}
	case strings.HasSuffix(lower, ".json"):
		a = &Analysis{Kind: KindJSON, Confidence: 0.98, Signals: []string{"文件名 " + filename}}
	case strings.HasSuffix(lower, ".diff") || strings.HasSuffix(lower, ".patch"):
		a = &Analysis{Kind: KindDiff, Confidence: 0.98, Signals: []string{"文件名 " + filename}}
	case strings.HasSuffix(lower, ".csv") || strings.HasSuffix(lower, ".tsv"):
		a = &Analysis{Kind: KindTable, Confidence: 0.95, Signals: []string{"文件名 " + filename}}
	case strings.HasSuffix(lower, ".log"):
		a = &Analysis{Kind: KindLog, Confidence: 0.9, Signals: []string{"文件名 " + filename}}
	}
	if a != nil {
		fillMeta(a, text)
	}
	return a
}

func splitLines(text string) []string {
	return strings.Split(text, "\n")
}

func nonEmptyLines(lines []string) []string {
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

func scoreDiff(text string) (float64, []string) {
	lines := splitLines(text)
	hunks, files, adds, dels := 0, 0, 0, 0
	for _, l := range lines {
		if reDiffHunk.MatchString(l) {
			hunks++
		}
		if reDiffFile.MatchString(l) {
			files++
		}
		if strings.HasPrefix(l, "+") && !strings.HasPrefix(l, "+++") {
			adds++
		}
		if strings.HasPrefix(l, "-") && !strings.HasPrefix(l, "---") {
			dels++
		}
	}
	changed := adds + dels
	var reasons []string
	score := 0.0
	if hunks > 0 {
		score += 0.5
		reasons = append(reasons, fmt.Sprintf("%d 个 @@ 块", hunks))
	}
	if files >= 2 {
		score += 0.3
		reasons = append(reasons, fmt.Sprintf("%d 个文件头", files/2))
	}
	if changed >= 3 {
		ne := len(nonEmptyLines(lines))
		if ne < 1 {
			ne = 1
		}
		ratio := float64(changed) / float64(ne)
		score += 0.3 * math.Min(1.0, ratio*2)
		reasons = append(reasons, fmt.Sprintf("%d 增 / %d 删", adds, dels))
	}
	return math.Min(score, 1.0), reasons
}

func scoreStacktrace(text string) (float64, []string) {
	lines := splitLines(text)
	var reasons []string
	score := 0.0
	hasPy := false
	frames := 0
	for _, l := range lines {
		if reStackPy.MatchString(l) {
			hasPy = true
		}
		if reStackJava.MatchString(l) || reStackJS.MatchString(l) || reStackCS.MatchString(l) {
			frames++
		}
	}
	if hasPy {
		score += 0.75
		reasons = append(reasons, "Python Traceback")
	}
	if frames >= 2 {
		score += 0.5
		reasons = append(reasons, fmt.Sprintf("%d 个栈帧", frames))
	}
	if reStackErrLine.MatchString(text) {
		score += 0.2
		reasons = append(reasons, "异常行")
	}
	return math.Min(score, 1.0), reasons
}

func looksLikeKey(line, delimiter string) bool {
	idx := strings.Index(line, delimiter)
	if idx < 0 {
		return false
	}
	key := line[:idx]
	val := line[idx+len(delimiter):]
	if !reKeyLine.MatchString(key) || strings.TrimSpace(key) == "" {
		return false
	}
	if reCJK.MatchString(key) {
		return false
	}
	if strings.HasPrefix(val, "//") || strings.HasPrefix(val, "http") {
		return false
	}
	return true
}

func cellsLookLikeData(line, delimiter string) bool {
	for _, cell := range strings.Split(line, delimiter) {
		stripped := strings.TrimSpace(cell)
		if stripped == "" {
			continue
		}
		if reCJK.MatchString(stripped) || strings.Contains(stripped, " ") || !reDataCell.MatchString(stripped) {
			return false
		}
	}
	return true
}

func scoreTable(text string) (float64, []string) {
	lines := nonEmptyLines(splitLines(text))
	if len(lines) < 2 {
		return 0, nil
	}
	for _, l := range lines {
		if reCJKSentence.MatchString(l) {
			return 0, nil
		}
	}

	keyed := 0
	sections := 0
	for _, l := range lines {
		if looksLikeKey(l, "=") {
			keyed++
		}
		if reSectionHeader.MatchString(l) {
			sections++
		}
	}
	minKeyed := int(float64(len(lines)) * 0.6)
	if minKeyed < 2 {
		minKeyed = 2
	}
	if keyed >= minKeyed {
		score := 0.55 + math.Min(0.3, float64(keyed)/40.0)
		reasons := []string{fmt.Sprintf("键值对：%d 行", keyed)}
		if sections > 0 {
			score += 0.1
			reasons = append(reasons, fmt.Sprintf("%d 个段落", sections))
		}
		return math.Min(score, 1.0), reasons
	}

	type delimSpec struct {
		delim   string
		name    string
		maxCell int
	}
	specs := []delimSpec{
		{"\t", "TSV", 200},
		{",", "CSV", 60},
		{";", "CSV", 60},
		{"|", "竖线表", 200},
	}
	for _, sp := range specs {
		minC, maxC := -1, -1
		for _, l := range lines {
			c := strings.Count(l, sp.delim)
			if minC == -1 || c < minC {
				minC = c
			}
			if c > maxC {
				maxC = c
			}
		}
		if minC <= 0 || maxC != minC {
			continue
		}
		if maxC == 1 {
			ok := true
			for _, l := range lines {
				if !cellsLookLikeData(l, sp.delim) {
					ok = false
					break
				}
			}
			if !ok {
				continue
			}
		}
		if sp.delim == "," {
			ok := true
			for _, l := range lines {
				for _, cell := range strings.Split(l, sp.delim) {
					if utf8.RuneCountInString(cell) > sp.maxCell {
						ok = false
						break
					}
				}
				if !ok {
					break
				}
			}
			if !ok {
				continue
			}
		}
		score := 0.5 + math.Min(0.4, float64(len(lines))/40.0)
		reasons := []string{fmt.Sprintf("%s：%d 行 × %d 列", sp.name, len(lines), minC+1)}
		if maxC >= 3 {
			score += 0.1
			reasons = append(reasons, "列数较多")
		}
		return math.Min(score, 1.0), reasons
	}
	return 0, nil
}

func scoreJSON(text string) (float64, []string) {
	stripped := strings.TrimSpace(text)
	if stripped == "" || (stripped[0] != '{' && stripped[0] != '[') {
		return 0, nil
	}
	var parsed any
	if err := json.Unmarshal([]byte(stripped), &parsed); err != nil {
		return 0, nil
	}
	switch v := parsed.(type) {
	case map[string]any:
		return 0.92, []string{fmt.Sprintf("JSON 对象，%d 个键", len(v))}
	case []any:
		return 0.9, []string{fmt.Sprintf("JSON 数组，%d 项", len(v))}
	default:
		return 0.6, []string{"JSON 标量"}
	}
}

func scoreMarkdown(text string) (float64, []string) {
	lines := splitLines(text)
	var reasons []string
	score := 0.0
	signals := 0
	headings, fences, lists := 0, 0, 0
	for _, l := range lines {
		if reMarkdownHeading.MatchString(l) {
			headings++
		}
		if reMarkdownFence.MatchString(l) {
			fences++
		}
		if reMarkdownList.MatchString(l) {
			lists++
		}
	}
	if headings >= 2 {
		score += 0.45
		reasons = append(reasons, fmt.Sprintf("%d 个标题", headings))
		signals++
	} else if headings == 1 {
		score += 0.25
		reasons = append(reasons, "1 个标题")
		signals++
	}
	if fences >= 2 {
		score += 0.35
		reasons = append(reasons, "代码围栏")
		signals++
	}
	if lists >= 2 {
		score += 0.25
		reasons = append(reasons, fmt.Sprintf("%d 个列表项", lists))
		signals++
	}
	if reMarkdownTableSep.MatchString(text) {
		score += 0.25
		reasons = append(reasons, "表格分隔行")
		signals++
	}
	if reMarkdownQuote.MatchString(text) {
		score += 0.12
		reasons = append(reasons, "引用")
		signals++
	}
	if reMarkdownLink.MatchString(text) {
		score += 0.15
		reasons = append(reasons, "链接")
		signals++
	}
	if reMarkdownBold.MatchString(text) {
		score += 0.1
		reasons = append(reasons, "加粗")
		signals++
	}
	if signals < 2 {
		score *= 0.6
	}
	if score > 0 && fences == 0 {
		if cs, _ := scoreCode(text, ""); cs > 0.6 {
			score *= 0.5
			reasons = append(reasons, "同时具备代码特征")
		}
	}
	return math.Min(score, 1.0), reasons
}

func scoreLog(text string) (float64, []string) {
	lines := nonEmptyLines(splitLines(text))
	if len(lines) < 2 {
		return 0, nil
	}
	leveled, timed := 0, 0
	levels := make(map[string]int)
	for _, l := range lines {
		if m := reLevel.FindStringSubmatch(l); m != nil {
			leveled++
			k := strings.ReplaceAll(strings.ToUpper(m[1]), "WARNING", "WARN")
			levels[k]++
		}
		if reTimeStart.MatchString(l) || reTimeAlt.MatchString(l) {
			timed++
		}
	}
	ratioLevel := float64(leveled) / float64(len(lines))
	ratioTime := float64(timed) / float64(len(lines))
	var reasons []string
	score := 0.0
	if ratioLevel >= 0.3 {
		score += 0.5 * math.Min(1.0, ratioLevel*1.4)
		reasons = append(reasons, fmt.Sprintf("%d/%d 行带级别", leveled, len(lines)))
	}
	if ratioTime >= 0.3 {
		score += 0.45 * math.Min(1.0, ratioTime*1.4)
		reasons = append(reasons, fmt.Sprintf("%d/%d 行带时间戳", timed, len(lines)))
	}
	if score > 0 {
		if cs, _ := scoreCode(text, ""); cs > 0.7 {
			score *= 0.7
			reasons = append(reasons, "也像代码")
		}
	}
	if len(levels) > 0 {
		keys := make([]string, 0, len(levels))
		for k := range levels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		reasons = append(reasons, "级别："+strings.Join(keys, "、"))
	}
	return math.Min(score, 1.0), reasons
}

func scoreURLs(text string) (float64, []string) {
	lines := nonEmptyLines(splitLines(text))
	if len(lines) < 1 {
		return 0, nil
	}
	for _, l := range lines {
		if !reURLLine.MatchString(l) {
			return 0, nil
		}
	}
	return 0.6 + math.Min(0.3, float64(len(lines))*0.05), []string{fmt.Sprintf("%d 行纯链接", len(lines))}
}

func scoreCode(text, filename string) (float64, []string) {
	lines := splitLines(text)
	ne := nonEmptyLines(lines)
	if len(ne) == 0 {
		return 0, nil
	}
	var reasons []string
	score := 0.0

	lang := DetectLanguage(text, filename)
	if lang != "" {
		score += 0.45
		label := LanguageLabels[lang]
		if label == "" {
			label = lang
		}
		reasons = append(reasons, "语法特征像 "+label)
	}

	keywords, indented, puncts := 0, 0, 0
	for _, l := range lines {
		if reIdent.MatchString(l) {
			keywords++
		}
		if reIndented.MatchString(l) {
			indented++
		}
		if rePunctEnd.MatchString(l) || rePunctStart.MatchString(l) {
			puncts++
		}
	}
	if keywords > 0 {
		ratio := float64(keywords) / float64(len(ne))
		score += 0.25 * math.Min(1.0, ratio*1.5)
		reasons = append(reasons, fmt.Sprintf("%d 行含关键字", keywords))
	}
	if indented >= 2 {
		score += 0.15
		reasons = append(reasons, fmt.Sprintf("%d 行缩进", indented))
	}
	if puncts >= 3 {
		score += 0.15
		reasons = append(reasons, "成对括号 / 分号")
	}

	totalLen := 0
	for _, l := range ne {
		totalLen += utf8.RuneCountInString(l)
	}
	avgLen := float64(totalLen) / float64(len(ne))
	if avgLen < 90 && len(ne) >= 3 {
		score += 0.05
	}
	return math.Min(score, 1.0), reasons
}

func DetectLanguage(text, filename string) string {
	if filename != "" {
		lower := strings.ToLower(filename)
		base := filepath.Base(strings.ReplaceAll(lower, "\\", "/"))
		if l, ok := filenameSpecial[base]; ok {
			return l
		}
		for suffix, l := range filenameLang {
			if strings.HasSuffix(base, suffix) {
				return l
			}
		}
	}

	sample := text
	if len(sample) > 20000 {
		sample = sample[:20000]
	}
	bestLang := ""
	bestScore := 0.0
	for _, spec := range langPatterns {
		total := 0.0
		for _, rule := range spec.rules {
			if rule.re.MatchString(sample) {
				total += rule.weight
			}
		}
		if total >= 2 && (bestLang == "" || total > bestScore) {
			bestLang = spec.name
			bestScore = total
		}
	}
	return bestLang
}

type parsedTable struct {
	header    []string
	rows      [][]string
	delimiter string
}

func parseTable(text string) *parsedTable {
	lines := nonEmptyLines(splitLines(text))
	if len(lines) == 0 {
		return nil
	}
	delimiter := ""
	for _, cand := range []string{"\t", ",", ";", "=", "|"} {
		minC, maxC := -1, -1
		for _, l := range lines {
			c := strings.Count(l, cand)
			if minC == -1 || c < minC {
				minC = c
			}
			if c > maxC {
				maxC = c
			}
		}
		if minC <= 0 {
			continue
		}
		if cand == "=" {
			keyed := 0
			for _, l := range lines {
				if looksLikeKey(l, "=") {
					keyed++
				}
			}
			minK := int(float64(len(lines)) * 0.5)
			if minK < 2 {
				minK = 2
			}
			if keyed >= minK {
				delimiter = "="
				break
			}
			continue
		}
		if maxC == minC {
			delimiter = cand
			break
		}
	}
	if delimiter == "" {
		return nil
	}

	var rows [][]string
	if delimiter == "|" {
		for _, l := range lines {
			stripped := strings.TrimSpace(l)
			if reMarkdownTableSep.MatchString(stripped) {
				continue
			}
			parts := strings.Split(strings.Trim(stripped, "|"), "|")
			cells := make([]string, len(parts))
			for i, p := range parts {
				cells[i] = strings.TrimSpace(p)
			}
			rows = append(rows, cells)
		}
	} else if delimiter == "=" {
		for _, l := range lines {
			if reSectionHeader.MatchString(l) {
				rows = append(rows, []string{strings.TrimSpace(l), ""})
				continue
			}
			idx := strings.Index(l, "=")
			if idx >= 0 {
				rows = append(rows, []string{strings.TrimSpace(l[:idx]), strings.TrimSpace(l[idx+1:])})
			} else {
				rows = append(rows, []string{strings.TrimSpace(l), ""})
			}
		}
	} else {
		r := csv.NewReader(strings.NewReader(strings.Join(lines, "\n")))
		r.Comma = rune(delimiter[0])
		r.FieldsPerRecord = -1
		r.LazyQuotes = true
		parsed, err := r.ReadAll()
		if err != nil {
			for _, l := range lines {
				rows = append(rows, strings.Split(l, delimiter))
			}
		} else {
			rows = parsed
		}
	}

	if len(rows) == 0 {
		return nil
	}
	width := 0
	for _, row := range rows {
		if len(row) > width {
			width = len(row)
		}
	}
	pad := func(row []string) []string {
		if len(row) >= width {
			return row
		}
		out := make([]string, width)
		copy(out, row)
		return out
	}
	header := pad(rows[0])
	body := make([][]string, 0, len(rows)-1)
	for _, row := range rows[1:] {
		body = append(body, pad(row))
	}
	return &parsedTable{header: header, rows: body, delimiter: delimiter}
}

func fillMeta(a *Analysis, text string) {
	lines := splitLines(text)
	meta := map[string]any{
		"lines": len(lines),
		"chars": utf8.RuneCountInString(text),
		"bytes": len(text),
	}
	if a.Kind == KindCode && a.Language == "" {
		a.Language = DetectLanguage(text, "")
	}
	if a.Kind == KindLog {
		levels := make(map[string]int)
		for _, l := range lines {
			if m := reLevel.FindStringSubmatch(l); m != nil {
				k := strings.ReplaceAll(strings.ToUpper(m[1]), "WARNING", "WARN")
				levels[k]++
			}
		}
		meta["levels"] = levels
	}
	if a.Kind == KindDiff {
		adds, dels := 0, 0
		for _, l := range lines {
			if strings.HasPrefix(l, "+") && !strings.HasPrefix(l, "+++") {
				adds++
			}
			if strings.HasPrefix(l, "-") && !strings.HasPrefix(l, "---") {
				dels++
			}
		}
		meta["additions"] = adds
		meta["deletions"] = dels
	}
	if a.Kind == KindTable {
		if tbl := parseTable(text); tbl != nil {
			meta["rows"] = len(tbl.rows)
			meta["columns"] = len(tbl.header)
		}
	}
	if a.Kind == KindStacktrace {
		frames := len(reStackPyFile.FindAllStringIndex(text, -1))
		for _, l := range lines {
			if reStackJava.MatchString(l) || reStackJS.MatchString(l) || reStackCS.MatchString(l) {
				frames++
			}
		}
		meta["frames"] = frames
	}
	a.Meta = meta
}
