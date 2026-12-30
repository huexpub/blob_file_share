package openapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"

	"github.com/huexpub/blob_file_share/internal/config"
)

// EndpointDoc describes an OpenAPI path operation so third-party platform
// integrations can register additional endpoints in one place.
type EndpointDoc struct {
	Path        string
	Method      string // lowercase: get, post, delete, put, patch
	Summary     string
	Description string
	Tags        []string
	Auth        bool // true = requires BearerAuth or SessionCookie
	RequestBody map[string]any
	Responses   map[string]any
}

// Registry stores the core BFS OpenAPI 3.0.3 spec and allows registering
// extra OpenAPI endpoints for external platform integrations.
type Registry struct {
	mu      sync.RWMutex
	version string
	extra   []EndpointDoc
}

func NewRegistry(version string) *Registry {
	if version == "" {
		version = "0.2.0"
	}
	return &Registry{version: version}
}

// Register appends a custom OpenAPI endpoint definition to the live spec.
func (r *Registry) Register(doc EndpointDoc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.extra = append(r.extra, doc)
}

// Spec returns the complete OpenAPI 3.0.3 document as a Go map.
func (r *Registry) Spec(s config.Settings) map[string]any {
	r.mu.RLock()
	extra := append([]EndpointDoc(nil), r.extra...)
	r.mu.RUnlock()

	api := s.APIPrefix()
	otaPrefix := s.Prefix()

	bearerOrSession := []map[string][]string{
		{"BearerAuth": {}},
		{"SessionCookie": {}},
	}
	bearerOnly := []map[string][]string{
		{"BearerAuth": {}},
	}

	paths := map[string]any{
		api + "/healthz": map[string]any{
			"get": op("Health Check", []string{"System"}, nil, okResp("Service health status")),
		},
		api + "/limits": map[string]any{
			"get": op("Get Service Limits", []string{"System"}, nil, okResp("Configured size, TTL, and read limits")),
		},
		api + "/inspect": map[string]any{
			"post": opWithBody("Inspect & Render Text", []string{"Analyze"}, nil, jsonBody("InspectRequest"), okResp("Detected content kind, language, and rendered HTML")),
		},
		api + "/render/markdown": map[string]any{
			"post": opWithBody("Render Markdown", []string{"Analyze"}, nil, jsonBody("MarkdownRequest"), okResp("Safe rendered HTML")),
		},
		api + "/shares": map[string]any{
			"post": opWithBody("Create Share (JSON text or multipart files)", []string{"Shares"}, bearerOrSession, map[string]any{
				"required": true,
				"content": map[string]any{
					"application/json":    map[string]any{"schema": ref("CreateTextRequest")},
					"multipart/form-data": map[string]any{"schema": ref("CreateMultipartRequest")},
				},
			}, createdResp("Created share metadata, extract_code, and manage_token")),
		},
		api + "/shares/batch": map[string]any{
			"post": opWithBody("CI / Platform Batch File Upload", []string{"OpenAPI / CI"}, bearerOnly, map[string]any{
				"required": true,
				"content": map[string]any{
					"multipart/form-data": map[string]any{"schema": ref("CreateMultipartRequest")},
				},
			}, createdResp("Created share bundle with forwardable message")),
		},
		api + "/shares/mine": map[string]any{
			"get":    op("List Owned Shares", []string{"History"}, bearerOrSession, okResp("Current account share history")),
			"delete": op("Clear Owned Shares", []string{"History"}, bearerOrSession, okResp("Count of burned shares")),
		},
		api + "/shares/status": map[string]any{
			"post": opWithBody("Batch Query Share Status", []string{"History"}, bearerOrSession, jsonBody("StatusRequest"), okResp("Share status items")),
		},
		api + "/shares/{share_id}": map[string]any{
			"get":    op("Get Share Metadata", []string{"Shares"}, nil, okResp("Sanitized share metadata")),
			"delete": op("Burn and Delete Owned Share", []string{"History"}, bearerOrSession, okResp("Deleted share snapshot")),
		},
		api + "/shares/{share_id}/unlock": map[string]any{
			"post": opWithBody("Unlock Share with Extract Code", []string{"Shares"}, nil, jsonBody("UnlockRequest"), okResp("Unlocked share metadata + unlock cookie")),
		},
		api + "/shares/{share_id}/claim": map[string]any{
			"post": op("Claim Share Preview (Phase 1)", []string{"Shares"}, nil, okResp("Text, inline file, or multi-file manifest + X-Claim-Token")),
		},
		api + "/shares/{share_id}/commit": map[string]any{
			"post": opWithBody("Commit Share Consumption (Phase 2)", []string{"Shares"}, nil, jsonBody("CommitRequest"), okResp("Updated share state after consumption")),
		},
		api + "/shares/{share_id}/file/{idx}": map[string]any{
			"get": op("Download Single File in Bundle", []string{"Shares"}, nil, okResp("File stream")),
		},
		api + "/shares/{share_id}/content": map[string]any{
			"get": op("Get Raw Text Content (Consumes 1 Read)", []string{"Shares"}, nil, okResp("Plain text content")),
		},
		api + "/shares/{share_id}/render": map[string]any{
			"get": op("Get Rendered HTML (Consumes 1 Read)", []string{"Shares"}, nil, okResp("Rendered HTML + detected metadata")),
		},
		api + "/shares/{share_id}/download": map[string]any{
			"get": op("Download Share or Bundle ZIP (Consumes 1 Read)", []string{"Shares"}, nil, okResp("File or ZIP stream")),
		},
		api + "/shares/{share_id}/burn": map[string]any{
			"post": opWithBody("Burn Share Immediately", []string{"Shares"}, bearerOrSession, jsonBody("BurnRequest"), okResp("Burned share metadata")),
		},
		api + "/shares/{share_id}/manage": map[string]any{
			"get": op("Get Share Stats and OTA Tokens", []string{"Shares"}, bearerOrSession, okResp("Share stats and OTA links")),
		},
		api + "/shares/{share_id}/ota": map[string]any{
			"post": opWithBody("Create OTA Direct Download Link", []string{"OTA"}, bearerOrSession, jsonBody("OTARequest"), okResp("Created OTA direct link")),
		},
		otaPrefix + "/ota/{token}": map[string]any{
			"get":  op("Pull Firmware / File via OTA Token", []string{"OTA"}, nil, okResp("Binary stream with SHA256/MD5/CRC32 headers")),
			"head": op("Probe OTA Link Metadata", []string{"OTA"}, nil, okResp("Content-Length and digest headers")),
		},
		api + "/tokens": map[string]any{
			"get":    op("List API Tokens", []string{"Tokens"}, bearerOrSession, okResp("Token metadata list")),
			"post":   opWithBody("Create API Token", []string{"Tokens"}, bearerOrSession, jsonBody("TokenRequest"), createdResp("Plaintext API token (shown once)")),
			"delete": op("Revoke API Tokens", []string{"Tokens"}, bearerOrSession, okResp("Number of revoked tokens")),
		},
		api + "/auth/session": map[string]any{
			"get": op("Get Auth Session State", []string{"Auth"}, nil, okResp("Current authentication state and available providers")),
		},
		api + "/auth/login": map[string]any{
			"post": opWithBody("Password Login", []string{"Auth"}, nil, jsonBody("LoginRequest"), okResp("Session cookie issued")),
		},
		api + "/auth/logout": map[string]any{
			"post": op("Logout", []string{"Auth"}, nil, okResp("Session cleared")),
		},
		// OpenAPI v1 Platform Integration Endpoints (Bearer Token native)
		api + "/v1/shares": map[string]any{
			"post": opWithBody("OpenAPI v1: Create Share (Text or Multipart)", []string{"OpenAPI v1"}, bearerOrSession, map[string]any{
				"required": true,
				"content": map[string]any{
					"application/json":    map[string]any{"schema": ref("CreateTextRequest")},
					"multipart/form-data": map[string]any{"schema": ref("CreateMultipartRequest")},
				},
			}, createdResp("Created share + forwardable message")),
			"get": op("OpenAPI v1: List Caller Shares", []string{"OpenAPI v1"}, bearerOrSession, okResp("Caller share list")),
		},
		api + "/v1/shares/{share_id}": map[string]any{
			"get":    op("OpenAPI v1: Get Share Info", []string{"OpenAPI v1"}, bearerOrSession, okResp("Share metadata")),
			"delete": op("OpenAPI v1: Burn & Delete Share", []string{"OpenAPI v1"}, bearerOrSession, okResp("Deleted share snapshot")),
		},
		api + "/v1/inspect": map[string]any{
			"post": opWithBody("OpenAPI v1: Inspect & Highlight Content", []string{"OpenAPI v1"}, nil, jsonBody("InspectRequest"), okResp("Analysis result and safe HTML")),
		},
	}

	for _, doc := range extra {
		pathObj, ok := paths[doc.Path].(map[string]any)
		if !ok {
			pathObj = map[string]any{}
			paths[doc.Path] = pathObj
		}
		var sec []map[string][]string
		if doc.Auth {
			sec = bearerOrSession
		}
		entry := map[string]any{
			"summary":     doc.Summary,
			"description": doc.Description,
			"tags":        doc.Tags,
			"responses":   doc.Responses,
		}
		if sec != nil {
			entry["security"] = sec
		}
		if doc.RequestBody != nil {
			entry["requestBody"] = doc.RequestBody
		}
		pathObj[doc.Method] = entry
	}

	return map[string]any{
		"openapi": "3.0.3",
		"info": map[string]any{
			"title":       "BFS (Blob File Share) OpenAPI",
			"version":     r.version,
			"description": "阅后即焚的文本 / 文件快传与 OpenAPI 平台集成服务（Go 实现）",
		},
		"paths": paths,
		"components": map[string]any{
			"securitySchemes": map[string]any{
				"BearerAuth": map[string]any{
					"type":         "http",
					"scheme":       "bearer",
					"bearerFormat": "bfs_<token>",
				},
				"SessionCookie": map[string]any{
					"type": "apiKey",
					"in":   "cookie",
					"name": "bfs_session",
				},
			},
			"schemas": schemas(),
		},
	}
}

func (r *Registry) ServeOpenAPIJSON(s config.Settings) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		_ = enc.Encode(r.Spec(s))
	}
}

func (r *Registry) ServeDocsHTML(s config.Settings) http.HandlerFunc {
	specURL := s.APIPrefix() + "/openapi.json"
	page := fmt.Sprintf(`<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width,initial-scale=1">
  <title>BFS OpenAPI Docs</title>
  <link rel="stylesheet" href="https://unpkg.com/swagger-ui-dist@5/swagger-ui.css">
  <style>body{margin:0;background:#fafafa}</style>
</head>
<body>
  <div id="swagger-ui"></div>
  <script src="https://unpkg.com/swagger-ui-dist@5/swagger-ui-bundle.js"></script>
  <script>
    window.onload = function() {
      SwaggerUIBundle({ url: %q, dom_id: '#swagger-ui', deepLinking: true });
    };
  </script>
</body>
</html>`, specURL)
	return func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write([]byte(page))
	}
}

func op(summary string, tags []string, security []map[string][]string, responses map[string]any) map[string]any {
	m := map[string]any{
		"summary":   summary,
		"tags":      tags,
		"responses": responses,
	}
	if security != nil {
		m["security"] = security
	}
	return m
}

func opWithBody(summary string, tags []string, security []map[string][]string, body map[string]any, responses map[string]any) map[string]any {
	m := op(summary, tags, security, responses)
	m["requestBody"] = body
	return m
}

func ref(name string) map[string]any {
	return map[string]any{"$ref": "#/components/schemas/" + name}
}

func jsonBody(schemaName string) map[string]any {
	return map[string]any{
		"required": true,
		"content": map[string]any{
			"application/json": map[string]any{"schema": ref(schemaName)},
		},
	}
}

func okResp(desc string) map[string]any {
	return map[string]any{"200": map[string]any{"description": desc}}
}

func createdResp(desc string) map[string]any {
	return map[string]any{"201": map[string]any{"description": desc}}
}

func schemas() map[string]any {
	return map[string]any{
		"CreateTextRequest": map[string]any{
			"type":     "object",
			"required": []string{"text"},
			"properties": map[string]any{
				"text":         map[string]any{"type": "string"},
				"ttl_hours":    map[string]any{"type": "integer", "nullable": true},
				"max_reads":    map[string]any{"type": "integer", "nullable": true},
				"extract_code": map[string]any{"type": "string", "nullable": true},
				"no_code":      map[string]any{"type": "boolean"},
				"kind":         map[string]any{"type": "string", "nullable": true},
			},
		},
		"CreateMultipartRequest": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"file":         map[string]any{"type": "string", "format": "binary"},
				"text":         map[string]any{"type": "string"},
				"ttl_hours":    map[string]any{"type": "integer"},
				"max_reads":    map[string]any{"type": "integer"},
				"extract_code": map[string]any{"type": "string"},
				"no_code":      map[string]any{"type": "boolean"},
				"kind":         map[string]any{"type": "string"},
			},
		},
		"InspectRequest": map[string]any{
			"type":     "object",
			"required": []string{"text"},
			"properties": map[string]any{
				"text":     map[string]any{"type": "string"},
				"force":    map[string]any{"type": "string", "nullable": true},
				"render":   map[string]any{"type": "boolean", "default": true},
				"filename": map[string]any{"type": "string", "nullable": true},
			},
		},
		"MarkdownRequest": map[string]any{
			"type":     "object",
			"required": []string{"text"},
			"properties": map[string]any{
				"text": map[string]any{"type": "string"},
			},
		},
		"UnlockRequest": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"code": map[string]any{"type": "string"},
			},
		},
		"CommitRequest": map[string]any{
			"type":     "object",
			"required": []string{"claim_token"},
			"properties": map[string]any{
				"claim_token": map[string]any{"type": "string"},
			},
		},
		"BurnRequest": map[string]any{
			"type":     "object",
			"required": []string{"manage_token"},
			"properties": map[string]any{
				"manage_token": map[string]any{"type": "string"},
			},
		},
		"OTARequest": map[string]any{
			"type":     "object",
			"required": []string{"manage_token"},
			"properties": map[string]any{
				"manage_token": map[string]any{"type": "string"},
				"label":        map[string]any{"type": "string", "nullable": true},
				"max_uses":     map[string]any{"type": "integer", "nullable": true},
				"ttl_hours":    map[string]any{"type": "integer", "nullable": true},
			},
		},
		"StatusRequest": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"ids": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			},
		},
		"TokenRequest": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"label": map[string]any{"type": "string"},
			},
		},
		"LoginRequest": map[string]any{
			"type":     "object",
			"required": []string{"password"},
			"properties": map[string]any{
				"username": map[string]any{"type": "string"},
				"password": map[string]any{"type": "string"},
			},
		},
	}
}
