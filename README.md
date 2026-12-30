# BFS — Blob File Share (Go)

轻量级阅后即焚文本 / 多文件分享、OTA 固件分发与 OpenAPI 集成服务。

> 本仓库 `main` 分支为 Go 重写版本；原始 Python 实现完整保留在 `python` 分支。

## 为什么重写为 Go

- **零崩溃容错**：
  - Go 标准库正则采用 RE2 引擎，保证 $O(n)$ 线性时间复杂度，彻底免疫 ReDoS（如 `ISSUE.md` 中的复杂 URL 列表或畸形代码片段不会再拖死服务）。
  - 内容识别与渲染运行在独立保护层：`AnalyzeSafe` 内置 `recover()` + 5 秒超时熔断；`RenderHTMLSafe` 内置 `recover()` 降级；HTTP 层全局 `recoverMiddleware` 拦截任意异常并返回标准 JSON 500，不会导致主进程崩溃。
- **单文件零依赖部署**：纯 Go SQLite（`modernc.org/sqlite`，无需 CGO），前端静态资源通过 `//go:embed` 内嵌进二进制，Alpine 最终镜像体积大幅缩小且原生支持 `linux/amd64` 与 `linux/arm64`。
- **100% 平滑升级兼容**：沿用全部 `BFS_*` 环境变量、SQLite 表结构（`bfs.sqlite3`）、磁盘 blob 目录结构、`secret.key`、PBKDF2-HMAC-SHA256 提取码哈希、HMAC-SHA256 Cookie/票据与原有 `/api/*` 路由，可直接挂载旧版 `/app/data` 数据卷无痛切换。
- **原生 OpenAPI 3.0 扩展能力**：内置实时 `/api/openapi.json` 规范与 `/api/docs` Swagger UI，提供面向第三方平台的 Bearer Token 认证 `/api/v1/*` 接口及插件式路由注册入口。

## 快速开始

### 本地运行

```bash
# 运行测试（含竞态检测）
go test -race ./...

# 启动服务（默认监听 127.0.0.1:8000，数据目录 ./data）
go run ./cmd/bfs serve

# 或编译单文件二进制
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bfs ./cmd/bfs
./bfs serve
```

CLI 子命令：`bfs serve`、`bfs purge`、`bfs info`、`bfs healthcheck`。

### Docker Compose 部署

```bash
cp .env.example .env
docker compose up -d --build
```

## OpenAPI 3.0 与第三方平台对接

服务启动后自动暴露：

- **OpenAPI 规范 JSON**：`GET {BFS_PATH_PREFIX}/api/openapi.json`
- **交互式文档（Swagger UI）**：`GET {BFS_PATH_PREFIX}/api/docs`

### 内置 v1 接口（支持 `Authorization: Bearer bfs_...`）

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| `POST` | `/api/v1/shares` | 创建文本分享（JSON）并返回分享链接与提取码 |
| `GET` | `/api/v1/shares` | 查询当前 Token 所属账户的历史分享 |
| `GET` | `/api/v1/shares/{id}` | 获取分享元数据（不消耗阅读次数） |
| `DELETE` | `/api/v1/shares/{id}` | 删除/焚毁本人创建的分享 |
| `POST` | `/api/v1/inspect` | 无状态内容类型识别与安全高亮渲染 |

### 快速扩展新的平台对接接口

在 `cmd/bfs/main.go`（或新建 `internal/integrations/*.go`）中调用 `app.RegisterOpenAPIRoute(...)`，即可同时注册路由并自动出现在 `/api/openapi.json` 和 `/api/docs` 中：

```go
app.RegisterOpenAPIRoute(openapi.EndpointDoc{
    Method:      http.MethodPost,
    Path:        "/api/v1/integrations/feishu/webhook",
    Summary:     "飞书机器人对接回调",
    Description: "接收第三方平台事件并自动创建阅后即焚分享链接",
    Tags:        []string{"Integrations"},
}, func(w http.ResponseWriter, r *http.Request) {
    // 直接复用 app.Service / app.Settings / analyze.AnalyzeSafe
})
```

## 项目结构

```text
cmd/bfs/              # CLI 入口 (serve / purge / info / healthcheck)
internal/
  analyze/            # RE2 内容识别、Chroma 语法高亮、Goldmark Markdown 安全渲染
  auth/               # 管理员口令、GitHub / Gitea OAuth、HMAC 会话签发
  config/             # 全量 BFS_* 环境变量解析与子路径前缀计算
  db/                 # 纯 Go SQLite WAL + BEGIN IMMEDIATE 事务封装
  openapi/            # OpenAPI 3.0.3 动态文档注册表与 Swagger UI
  ratelimit/          # 滑动窗口限流器
  security/           # PBKDF2-HMAC-SHA256、HMAC 票据、安全随机数
  server/             # HTTP 路由、Gzip、Panic 恢复、Web 静态资源注入、API/v1 处理器
  service/            # 分享核心业务、多文件打包暂存、OTA 分发、API Token 与历史记录
web/                  # go:embed 内嵌前端静态资源
```
