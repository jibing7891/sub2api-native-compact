# 百轮守护 · Sub2API Native Compact

一个用 Go 编写的 Responses API 代理。当上游明确提示会话达到轮数上限时，代理尝试用上游的原生压缩功能保留上下文，再把用户最后一条消息连同压缩结果发回同一上游。整个过程使用原账号和模型，无需修改 Sub2API 源码。

## 何时触发

代理只对 `POST /v1/responses` 启用恢复流程，支持 JSON 和 SSE。它依据上游返回的错误判断是否需要恢复，触发条件与本地累计轮数无关。

1. 上游返回明确的轮数错误，例如 `session_turn_limit_exceeded`，且客户端尚未收到业务输出。
2. 代理检查显式历史，暂存最后一条用户文本消息。历史中的工具调用和结果需要按 ID 完整配对。
3. 代理向同一上游发起一次 `remote_compaction_v2` 请求。收到有效压缩结果后，使用该结果和暂存的用户消息重试一次。

上游需要支持这一压缩协议。媒体消息、缺失的工具结果、依赖 `previous_response_id` 或 `conversation` 的请求，以及带有工具定义的请求都不会发起压缩。压缩失败时返回原始轮数错误。流式输出一旦发出，代理就不会重放请求。

一次恢复最多增加两次上游请求（一次压缩、一次重试），可能增加延迟和费用，也可能改变上下文细节和缓存命中率。上游的额度、速率与上下文限制仍然适用。

## Docker 部署

需要 Docker Compose 和 Sub2API 已加入的 Docker 网络。默认启动 A、B 两个原生压缩服务。需要手动新建对话的上游可单独启用服务 C。镜像在构建时编译 Go 源码。

### 1. 配置上游

在仓库根目录将 `.env.example` 复制为 `.env`。使用 PowerShell 时可运行以下命令。

```powershell
Copy-Item .env.example .env
docker network ls
```

在本机编辑 `.env`，将示例值换成实际配置。

| 变量 | 用途 |
| --- | --- |
| `PROVIDER_A_BASE_URL` | 服务 A 的 HTTPS 上游地址 |
| `PROVIDER_B_BASE_URL` | 服务 B 的 HTTPS 上游地址 |
| `PROVIDER_C_BASE_URL` | 可选的服务 C 上游地址，仅在启用 `handoff` 时填写 |
| `SUB2API_NETWORK` | Sub2API 所在的现有 Docker 网络名 |

上游地址可以包含路径前缀，代理会在其后拼接完整请求路径，例如 `/v1/responses`。请避免重复填写 `/v1`，并确保地址不含用户名、密码、查询参数或片段。请只使用你信任的上游。

### 2. 启动服务

```sh
docker compose config --quiet
docker compose up -d --build
docker compose ps
```

各服务在 Docker 网络内监听 8080 端口，默认不向宿主机发布端口。`GET /healthz` 返回服务状态和请求、压缩、重试计数。健康检查只验证本地服务是否可用。

### 3. 接入 Sub2API

先记录目标账号原来的 Base URL。确认服务健康后，选择一个测试账号，按上游对应关系修改 Base URL，保留原有的 API Key、模型和分组。

| 账号使用的上游 | Sub2API 中填写的 Base URL |
| --- | --- |
| A | `http://compact-gateway-a:8080` |
| B | `http://compact-gateway-b:8080` |
| C（可选） | `http://compact-gateway-c:8080` |

**请核对上游与账号的对应关系。** 代理会向配置的上游转发请求凭据和对话内容。`/v1` 接口检查请求是否携带 `Authorization`、`api-key` 或 `x-api-key`，凭据有效性由上游验证。请将代理限制在可信网络内，勿将 API Key 写入部署模板或提交本地 `.env`。

回滚时，先将账号的 Base URL 恢复为原值，再执行 `docker compose --profile handoff down`。

## 上游要求新开会话时

对于明确要求新开会话且不支持可选账单接口的上游，在 `.env` 中设置 `PROVIDER_C_BASE_URL`，然后启动服务 C。

```sh
docker compose --profile handoff up -d --build compact-gateway-c
docker compose --profile handoff ps
```

服务 C 启用 `NEW_CHAT_ONLY=true`。遇到轮数上限时，它保留原会话标识和错误状态，停止重试。对于明确提示“当前会话已达 100 轮上限，请新开会话继续”的 JSON 400 错误，代理会附上简短原因和手动操作提示。SSE 错误原样返回。已携带凭据的 `GET /v1/sub2api/billing` 请求在本地返回 404。

`GET /healthz` 中的 `new_chat_only` 表示当前模式。服务 C 的 `new_chat_reasons` 只按固定原因统计次数，例如 `server_reference` 表示依赖原会话记录，`incomplete_tools` 表示工具调用与结果没有配对。诊断不包含请求正文、工具名、会话标识或密钥。重启服务后计数归零。

## 可选的 Windows 草稿工具

使用 Windows 版 Codex 和 Python 3.10 以上版本（含 Tk）时，可以手动预览最近七天内最后一次符合上述提示的任务。

```powershell
py -3 -I -B tools/windows/new_chat.pyw
```

工具会只读查询当前用户的 Codex 日志和会话索引，核对项目、时间和最后一轮的错误。请在预览窗口移除敏感文字。打开新对话时，Windows 会把项目路径和草稿内容传给 `codex://` 链接处理程序。请在 Codex 中确认后自行发送。

若希望自动打开草稿，可在独立终端运行第一条命令，在另一个终端查看状态或停止监听。

```powershell
py -3 -I -B tools/windows/draft_watch.pyw
py -3 -I -B tools/windows/draft_watch.pyw --status
py -3 -I -B tools/windows/draft_watch.pyw --stop
```

监听器只检查启动后新出现的错误。它会跳过附件、多条用户消息、链接、疑似凭据和无法核对的任务。自动筛选有局限，涉及敏感内容的项目建议只用手动预览。状态文件位于 `%LOCALAPPDATA%\Sub2CompactDraft\status.json`，仅含状态、计数、进程号和更新时间。工具依赖 Codex 本机日志格式，版本变化可能导致无法识别。Docker 镜像不包含这些脚本。

## 本地测试

Go 测试使用模拟上游。草稿工具测试使用临时数据库和模拟的链接处理程序，无需真实凭据。

```sh
go test main.go v2_result.go handoff.go main_test.go v2_result_test.go handoff_test.go
go vet main.go v2_result.go handoff.go main_test.go v2_result_test.go handoff_test.go
```

```powershell
py -3 -I -B tools/windows/test_new_chat.py
py -3 -I -B tools/windows/test_draft_watch.py
```
