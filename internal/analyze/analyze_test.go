package analyze

import (
	"strings"
	"testing"
	"time"
)

func TestAnalyzeKinds(t *testing.T) {
	cases := []struct {
		name     string
		text     string
		wantKind string
	}{
		{
			name:     "json object",
			text:     `{"service":"bfs","version":2,"ok":true}`,
			wantKind: "json",
		},
		{
			name: "python code",
			text: `import os
from pathlib import Path

def greet(name: str) -> str:
    return f"hello {name}"

if __name__ == "__main__":
    print(greet("world"))
`,
			wantKind: "code",
		},
		{
			name: "unified diff",
			text: `diff --git a/main.go b/main.go
--- a/main.go
+++ b/main.go
@@ -1,3 +1,4 @@
 package main
+import "fmt"
 func main() {}
`,
			wantKind: "diff",
		},
		{
			name: "markdown document",
			text: `# Release Notes

## Highlights
- Rewritten in Go
- Added **OpenAPI 3.0** support

> Zero crashes on arbitrary pasted text.
`,
			wantKind: "markdown",
		},
		{
			name: "csv table",
			text: `id,name,status
1,alpha,ok
2,beta,pending
3,gamma,done
`,
			wantKind: "table",
		},
		{
			name: "log lines",
			text: `2026-04-12 10:00:01 INFO server started on :8000
2026-04-12 10:00:02 WARN slow query detected
2026-04-12 10:00:03 ERROR connection reset by peer
2026-04-12 10:00:04 INFO recovered cleanly
`,
			wantKind: "log",
		},
		{
			name: "python stacktrace",
			text: `Traceback (most recent call last):
  File "/app/bfs/api.py", line 42, in handle
    return analyze(text)
ValueError: invalid payload
`,
			wantKind: "stacktrace",
		},
		{
			name: "url list",
			text: `https://example.com/a
https://example.com/b
http://127.0.0.1:8080/healthz
`,
			wantKind: "urls",
		},
		{
			name:     "plain text",
			text:     "Just a short note for a teammate about lunch at 12:30.",
			wantKind: "text",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := AnalyzeSafe(tc.text, "", "", 5*time.Second)
			if res.Kind != tc.wantKind {
				t.Fatalf("AnalyzeSafe(%s) kind = %q, want %q (meta=%+v)", tc.name, res.Kind, tc.wantKind, res.Meta)
			}
			html := RenderHTMLSafe(tc.text, res)
			if strings.TrimSpace(html) == "" {
				t.Fatalf("RenderHTMLSafe(%s) returned empty HTML", tc.name)
			}
		})
	}
}

func TestIssueMDURLListNoHangOrCrash(t *testing.T) {
	issueText := `https://raw.githubusercontent.com/hebijunge/tvbox-config/main/tvbox.json #hebijunge
#https://raw.githubusercontent.com/hebijunge/tvbox-config/main/tvbox_recommended.json #hebijunge
https://zoe.im/tvbox/tvbox.json #zoe.im
https://raw.githubusercontent.com/FanchangWang/tvbox_config/main/dist/my.json #FanchangWang
https://clun.top/fun.json #clun.top
https://clun.top/box.json #clun.top
https://raw.githubusercontent.com/lihao880/asdzxc/main/index.json #lihao880
https://raw.githubusercontent.com/franksun1211/TXT/main/TVbox/ge6bu6/E8.txt #franksun1211
http://124.71.19.220/c/1
http://xhztv.top/4k.json
https://raw.liucn.cc/box/m.json
https://szyyds.cn/tv/x.json
http://xhztv.top/xhz
http://47.96.82.41:5188/rose/18/xgg.json
http://itv666.cc/aowu/config.webp
http://xhztv.top/dc
http://xmbjm.fh4u.org/dc.txt
http://ztha.top/TVBox/GYCK.json
https://9280.kstore.vip/newwex.json
https://raw.githubusercontent.com/Darklessing/catvod/refs/heads/main/douer/index.js.md5
https://raw.githubusercontent.com/Yswag/xptv-extensions/refs/heads/jstv/index.js.md5
https://raw.githubusercontent.com/Darklessing/catvod/refs/heads/main/niuer/index.js.md5
https://raw.githubusercontent.com/fangkuia/XPTV/refs/heads/main/dist/index.js.md5
https://raw.githubusercontent.com/androwsc/catvod/refs/heads/main/ad/index.js.md5
https://live.zbds.top/tv/iptv4.m3u`

	start := time.Now()
	res := AnalyzeSafe(issueText, "", "", 2*time.Second)
	html := RenderHTMLSafe(issueText, res)
	elapsed := time.Since(start)

	if elapsed > time.Second {
		t.Fatalf("ISSUE.md analysis took too long: %v", elapsed)
	}
	if res.Kind != "urls" {
		t.Fatalf("expected kind=urls for ISSUE.md, got %q", res.Kind)
	}
	if html == "" {
		t.Fatalf("expected non-empty rendered HTML")
	}
}

func TestXSSEscaping(t *testing.T) {
	payloads := []struct {
		name string
		text string
		kind string
	}{
		{"markdown script", "# Title\n\n<script>alert('xss')</script>\n\n[click](javascript:alert(1))", "markdown"},
		{"plain script", "<img src=x onerror=alert(1)>", "text"},
		{"table script", "a,b\n<script>1</script>,2\n3,4", "table"},
		{"url javascript", "https://example.com/\"><script>alert(1)</script>\nhttps://example.org/ok", "urls"},
	}

	for _, p := range payloads {
		t.Run(p.name, func(t *testing.T) {
			res := AnalyzeSafe(p.text, "", p.kind, 2*time.Second)
			html := RenderHTMLSafe(p.text, res)
			lower := strings.ToLower(html)
			if strings.Contains(lower, "<script>") {
				t.Fatalf("unescaped <script> found in rendered HTML for %s: %s", p.name, html)
			}
			if strings.Contains(lower, "<img ") {
				t.Fatalf("unescaped <img> tag found in rendered HTML for %s: %s", p.name, html)
			}
		})
	}
}

func TestPathologicalAndHugeInputs(t *testing.T) {
	evil := strings.Repeat("a", 50000) + "!" + strings.Repeat("https://example.com/"+strings.Repeat("x", 200)+"\n", 500)
	start := time.Now()
	res := AnalyzeSafe(evil, "", "", 3*time.Second)
	html := RenderHTMLSafe(evil, res)
	if time.Since(start) > 3*time.Second {
		t.Fatalf("pathological input took too long")
	}
	if res.Kind == "" || html == "" {
		t.Fatalf("expected valid fallback result for pathological input")
	}
}
