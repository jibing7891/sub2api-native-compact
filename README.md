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

需要 Docker Compose 和 Sub2API 已加入的 Docker 网络。默认启动 A、B 两个原生压缩服务。需要手动新建对话的上游可单独启用服务 C。允许自动续接的上游可启用服务 D。镜像在构建时编译 Go 源码。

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
| `PROVIDER_D_BASE_URL` | 可选的服务 D 上游地址，仅在启用 `continuation` 时填写 |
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
| D（可选） | `http://compact-gateway-d:8080` |

**请核对上游与账号的对应关系。** 代理会向配置的上游转发请求凭据和对话内容。`/v1` 接口检查请求是否携带 `Authorization`、`api-key` 或 `x-api-key`，凭据有效性由上游验证。请将代理限制在可信网络内，勿将 API Key 写入部署模板或提交本地 `.env`。

回滚时，先将账号的 Base URL 恢复为原值，再执行 `docker compose --profile handoff --profile continuation down`。

## 上游要求新开会话时

对于明确要求新开会话且不支持可选账单接口的上游，在 `.env` 中设置 `PROVIDER_C_BASE_URL`，然后启动服务 C。

```sh
docker compose --profile handoff up -d --build compact-gateway-c
docker compose --profile handoff ps
```

服务 C 启用 `NEW_CHAT_ONLY=true`。遇到轮数上限时，它保留原会话标识和错误状态，停止重试。对于明确提示“当前会话已达 100 轮上限，请新开会话继续”的 JSON 400 错误，代理会附上简短原因和手动操作提示。SSE 错误原样返回。已携带凭据的 `GET /v1/sub2api/billing` 请求在本地返回 404。

`GET /healthz` 中的 `new_chat_only` 表示当前模式。服务 C 的 `new_chat_reasons` 只按固定原因统计次数，例如 `server_reference` 表示依赖原会话记录，`incomplete_tools` 表示工具调用与结果没有配对。诊断不包含请求正文、工具名、会话标识或密钥。重启服务后计数归零。

## 可选的自动会话续接

服务 D 用于上游已允许的会话续接场景。在 `.env` 中填写 `PROVIDER_D_BASE_URL`，再显式启用 `continuation` 配置。默认部署只启动 A、B，自动续接保持关闭。

```sh
docker compose --profile continuation up -d --build compact-gateway-d
docker compose --profile continuation ps
```

该服务设置 `SESSION_CONTINUATION=true`。直接运行程序时，这个开关默认为 `false`。它与 `NEW_CHAT_ONLY=true` 互斥，两个开关同时启用会在启动时报配置错误。模式只由当前服务的环境变量决定，客户端请求头无法启用。

收到明确的会话轮数错误、且客户端尚未收到业务输出时，代理先检查稳定的会话标识和完整显式历史。可转换的已完成历史会按原顺序编码到 JSON 记录，再保留原会话标识重试。没有可转换历史，或后续已经转换的会话再次触限时，代理会生成新的上游会话标识，并复用客户端原会话对应的映射。每次客户端请求最多额外重试一次，再次失败时停止。

转换保留原角色、工具名称、调用 ID、参数和结果，系统与开发者指令、工具声明、推理密文等保持原生对象。最新用户任务及其后的指令保持顺序。后续请求从客户端原历史重新构造，避免嵌套旧记录。已完成的工具调用作为历史数据提供，记录会提醒模型不要重复其副作用。

显式历史中的原始项可以逐字还原，但历史分组和部分原生项位置会改变。模型行为、缓存命中率、延迟和费用可能变化。上游的上下文长度、额度和速率限制仍然适用。

幂等请求、不透明轮次状态、后台任务、服务端引用以及不完整的工具历史不会触发自动重试。已有映射仍会用于同一会话的普通请求，以保留上游状态。已经交付业务输出后不会重放。额度、限速、鉴权及普通参数错误不会触发续接。

映射按上游、模型、账号凭据、组织信息和客户端会话标识计算摘要隔离，仅在内存保存摘要键、当前上游标识和转换模式，不保存历史正文或原始凭据。最多保留 2048 项，闲置 24 小时后可清除，正在使用的记录不会被清除。重启会丢失映射。传输失败时保留已发布映射，因为上游可能已经接收请求。

`GET /healthz` 提供以下计数，内容均不包含密钥、会话标识、请求正文或具体工具名称。

| 字段 | 含义 |
| --- | --- |
| `session_rollover_enabled` | 自动续接是否启用 |
| `history_reencodings` | 历史转换次数 |
| `session_rotations` | 上游会话标识换段次数 |
| `session_rollover_attempts` | 额外重试次数 |
| `session_rollover_success` | 额外重试完成次数 |
| `session_rollover_failure` | 额外重试失败次数 |
| `session_rollover_blocked` | 无法自动续接的请求数 |
| `session_rollover_block_reasons` | 按固定原因汇总的拦截次数 |

后续正常请求不计入“额外重试完成”次数。所有计数随进程重启清零。服务 D 的可选账单接口与服务 C 一样返回本地 404。

停止自动续接时，先恢复目标账号的原 Base URL，再执行 `docker compose --profile continuation stop compact-gateway-d`。也可在自有部署配置中关闭 `SESSION_CONTINUATION` 后重建对应服务。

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

Go 测试使用模拟上游。草稿工具测试使用临时数据库和模拟的链接处理程序，无需真实凭据。以下命令适用于支持通配符展开的 shell。

```sh
go test -count=1 *.go
go vet *.go
```

PowerShell 运行 Go 测试时，可先收集文件列表。

```powershell
$goFiles = (Get-ChildItem -File -Filter '*.go').Name
go test -count=1 @goFiles
go vet @goFiles
```

```powershell
py -3 -I -B tools/windows/test_new_chat.py
py -3 -I -B tools/windows/test_draft_watch.py
```
