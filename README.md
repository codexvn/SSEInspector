# SSEInspector

OpenAI / Anthropic API 代理检查器，实时记录流式请求和响应，无损转发 SSE 数据。

> 本项目全部代码由 AI（Claude Code）生成。

## 功能

- 代理 OpenAI (`/v1/chat/completions`、`/v1/responses`) 和 Anthropic (`/v1/messages`) 接口
- SSE 流式 delta 自动合并为完整响应
- **Monaco Editor** 展示 JSON（VS Code 原生代码折叠，词级展开/收起）
- 推理过程、回答正文、思考块、工具调用可视化展示
- 文本内容统一使用 Monaco 展示，支持 `Ctrl+F` 搜索
- 请求地址 / 代理地址分别显示，各自带 curl 复制按钮
- 工具调用结果 hover 显示对应 tool_use 详情
- 原始/合并响应体双视图切换
- 实时更新（Server-Sent Events），动态刷新导航位置
- 搜索过滤（模型名、内容）
- 未注册 AI path 的透传请求同样记录并入库（`apiType/apiEndpoint=passthrough`），可在列表「透传」筛选
- Pino 结构化代理生命周期日志，默认彩色终端输出，也可切换为 NDJSON 接入日志平台

## 安装

需要 Node.js 22.15 或更高版本（内置 zstd 编解码）。

```bash
git clone https://github.com/codexvn/SSEInspector.git
cd SSEInspector
npm install
npm --prefix frontend install
npm run build:all
```

`frontend/` 是独立 npm 项目，其依赖（vite、@vitejs/plugin-vue 等）不随根目录安装；缺少该步骤会导致 `npm start`（dev 模式 HMR）和 `build:frontend` 失败。仅通过 `npx` tarball 运行时无需安装任何依赖。

## 启动

### 生产模式（CLI 参数）

```bash
node bin/sse-inspector.js --upstream http://your-upstream:8000 --db-path ./data.db --host 0.0.0.0 --web-host 0.0.0.0 --web-port 3001
```

### 开发模式（HMR）

```bash
npm start -- --upstream http://your-upstream:8000 --db-path ./data.db --host 0.0.0.0 --web-host 0.0.0.0 --web-port 3001
```

`npm start` 等价于 `node bin/sse-inspector.js --dev`，同进程用 tsx 加载 TS 源码，前端 HMR 由 vite-express 提供。

参数：

| 参数 | 必填 | 默认值 | 说明 |
|---|---|---|---|
| `--upstream <url>` | 否 | — | 默认上游地址（未命中分流规则时使用）；显式传入时覆盖设置页保存的默认上游，仅本次运行生效 |
| `--db-path <path>` | 是 | — | SQLite 数据库路径 |
| `--port <n>` | 否 | `3000` | 代理端口 |
| `--host <address>` | 是 | — | 代理监听地址 |
| `--web-port <n>` | 是 | — | 管理网页端口 |
| `--web-host <address>` | 是 | — | 管理网页监听地址 |
| `--web-password <password>` | 否 | — | 设置管理网页密码，缺省时无需登录 |
| `--web-trust-proxy <IP>` | 否 | — | 信任指定 IP 的 HTTPS 反向代理，并根据其转发协议设置安全 Cookie |
| `--dev` | 否 | — | 开发模式（同进程 tsx + HMR，`npm start` 已内置） |
| `-h, --help` | — | — | 显示帮助 |

多上游分流：启动后在页面顶栏进入「设置」，维护「路径前缀 → 上游」的有序规则与默认上游，保存即时生效、无需重启；配置持久化在数据库同目录的 `routing.json`。

默认上游和每条分流规则可以分别设置请求压缩和上游响应编码，支持 gzip、deflate、br 和 zstd，四种编码都可以由代理编解码。代理独立与上游协商，并根据客户端的 `Accept-Encoding` 透传或转换响应；客户端未发送该请求头时，可选择解压后返回或透传。当响应需要选择内容编码而客户端拒绝所有可用编码时，代理返回 406；上游可能已经执行该请求。Worker 保存已接收的上游压缩响应原始字节，并解压用于展示；范围请求、条件请求及禁止转换的请求保留原有响应协商方式。

数据轮转会把每批最多 5,000 条已结束请求及其关联数据保存为单个 Parquet 文件，再删除数据库记录。当本批原始数据达到约 2 GiB 时，系统会在请求边界结束本批；单条数据超过上限时仍完整保存。设置页支持搜索、分页、下载和删除 Parquet 与已有的 gzip 归档文件。Parquet 的 `record_type` 区分请求行和工具调用行，两者通过 `request_id` 关联；`raw_response` 保存上游响应原始压缩字节。下面的 DuckDB 查询可以跨归档搜索正文，并取回某个会话的请求和工具调用：

```sql
SELECT id, timestamp, request_body
FROM read_parquet('retention-archive/*.parquet', union_by_name = true)
WHERE record_type = 'request' AND regexp_matches(request_body, 'pattern');

WITH records AS (
  SELECT * FROM read_parquet('retention-archive/*.parquet', union_by_name = true)
), session_requests AS (
  SELECT id FROM records WHERE record_type = 'request' AND session_id = 'session-id'
)
SELECT records.* FROM records JOIN session_requests ON records.request_id = session_requests.id;
```

升级说明：实体 schema 发生不兼容变更时（例如新增必填的 `api_endpoint` 列），TypeORM 不会自动迁移历史数据——请直接删除 `--db-path` 指向的旧数据库文件后重启，由应用重建空库。

日志配置：

| 环境变量 | 默认值 | 说明 |
|---|---|---|
| `LOG_FORMAT` | `pretty` | `pretty` 为彩色单行终端日志；`json` 为可供 Collector/Agent 采集的 Pino NDJSON |
| `LOG_LEVEL` | `info` | Pino 日志级别，如 `debug`、`info`、`warn`、`error` |

每个代理请求均输出可关联的 `proxy request started` 与结束事件。`upstream_complete` 和 `downstream_closed` 是正常的中性结束原因；请求上传中断使用 warning，上游异常使用 error。若客户端关闭时响应尚未包含 endpoint 的 terminal SSE 事件，Recorder Worker 会额外输出 `captured response is incomplete` warning。

## Go 客户端

`client/` 是独立的 Go 本机客户端。配置中的 `upstreams` 是全部转发目标，各项平级且不配置类型：客户端通过请求中的链路标识与响应中的节点声明识别相邻节点，相邻为 SSEInspector 或另一个客户端时只上报本段指标，否则上报完整记录。转发规则先按路径前缀分组（覆盖全部路径填 `/`），前缀内按顺序匹配模型名称（按正文 `model` 匹配，可改写上游模型名并回填响应）或相对路径，`/*` 默认路由最后兜底；命中前缀后从转发路径中剥离，未命中任何规则的请求返回 404。规则可以改写模型名并在响应中回填；原先使用通配符的规则需要改成具体模型名。调用工具可以使用客户端生成的加密凭据，客户端在转发前自动解密带标识的请求头值。待同步记录保存在本地 SQLCipher 队列，连接恢复后继续同步。

### 准备

客户端需要 Go 1.26。Go 需单独安装或通过版本管理器提供；Ubuntu 24.04 软件源中的版本低于项目要求。Ubuntu/Debian 可安装以下本机 C 工具和 SQLCipher 开发文件：

```bash
sudo apt install gcc pkg-config patchelf libsqlcipher-dev
```

Windows 需要自行准备 SQLCipher 构建产物（目录中包含以 `sqlite3.dll` 命名的库文件）和 OpenSSL 的 `libcrypto-3-x64.dll`。

### 签发客户端令牌

在 SSEInspector 管理端口创建客户端，响应中的 `token` 只出现一次：

```bash
curl -X POST http://127.0.0.1:3001/api/client-sync/clients \
  -H 'content-type: application/json' -d '{"name":"laptop"}'
```

启用了 `--web-password` 时需要先登录管理页面，请求携带会话 Cookie。

### 初始化

准备一个已设置口令的 GPG 主密钥，把指纹和各路径写入模板，然后从管道把令牌交给 `init`。模板中的 GPG 目录、主密钥文件和队列文件必须是绝对路径且指向不存在的位置；省略时默认放在 `~/.sseinspector-client/`。`init` 不覆盖现有文件，中途失败时已创建的数据文件会保留，需要确认状态后再处理。

```json
{
  "listen": "127.0.0.1:28474",
  "sync_url": "https://ssei.example.invalid",
  "upstreams": [
    {"id": "sseinspector", "name": "SSEInspector", "url": "http://127.0.0.1:3000", "request_compression": "zstd"},
    {"id": "internal", "name": "内网模型", "url": "http://127.0.0.1:8000"}
  ],
  "gpg_path": "gpg",
  "gpg_home": "/home/me/.sseinspector-client/gnupg",
  "fingerprint": "<GPG 主密钥完整指纹>",
  "master_file": "/home/me/.sseinspector-client/master.gpg",
  "queue_file": "/home/me/.sseinspector-client/queue.db"
}
```

```bash
printf '%s' '<令牌>' | ./ssei-client init template.json ~/.sseinspector-client/config.json
./ssei-client ~/.sseinspector-client/config.json
```

管理页面位于 `http://127.0.0.1:28474/__ssei/`，可查看队列状态、编辑连接与路由配置、重试发送记录。在「加密凭据」中输入 API Key 原文，复制生成的 `ssei_enc_v1.` 密文到调用工具的凭据配置；客户端自动识别请求头中的密文，无须配置请求头名称。调用工具自动添加 `Bearer` 时，只需加密 API Key 本身。

客户端解密请求头中带标识的值，其他值原样转发；损坏或无法用当前密钥解开的密文会被拒绝。客户端直连上游时，录制保留调用方发送的原始请求头；经 SSEInspector 转发时，SSEInspector 按原有录制逻辑保存收到的请求头，其中可能包含解密后的凭据。请保护服务端数据及管理页面的访问权限。旧版模型规则中非空的 `headers` 覆盖不再生效，启动前需要移除并改为在调用工具中配置凭据；旧版空 `headers` 可继续读取。

### 构建发布包

```bash
# Linux：输出 dist/client-linux/，含 ssei-client 与 libsqlcipher.so.1
client/scripts/build-linux.sh

# Windows：输出 dist/client/，含 ssei-client.exe、sqlite3.dll 与 libcrypto-3-x64.dll
pwsh client/scripts/build-windows.ps1 -SqlcipherDir <SQLCipher 构建产物目录> -LibcryptoDir <OpenSSL DLL 目录>
```

Linux 产物为 x86_64 架构并链接 glibc。规则格式、凭据绑定方式与同步协议细节见 `docs/architecture.md` 的「Go 客户端目录」。

## 使用

1. 按上述示例启动后，浏览器打开 `http://localhost:3001`
2. 将你的 API 客户端地址指向 `http://localhost:3000`
3. 发送请求即可在页面上实时看到记录

### 示例

```bash
curl http://localhost:3000/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer sk-xxx" \
  -d '{
    "model": "deepseek-chat",
    "messages": [{"role": "user", "content": "你好"}],
    "stream": true
  }'
```

## 请求流向

| 路径 | 处理方式 |
|------|---------|
| `POST /v1/chat/completions` | 代理 + 记录（OpenAI 格式） |
| `POST /v1/responses` | 代理 + 记录（OpenAI Responses 格式） |
| `POST /v1/messages` | 代理 + 记录（Anthropic 格式） |
| 其他路径 | 透明代理 + 透传记录（原始 headers/body，不做协议合并） |

默认情况下，请求头（`Authorization`、`x-api-key` 等）和响应头按代理规则透传。启用上游压缩时，代理会修改内容协商请求头，并在需要解压时调整响应头。

管理端口与代理端口独立。上述示例监听所有网卡，未设置密码时，能连接管理端口的用户可以访问记录和设置。密码及会话经 HTTP 明文传输时，需要通过 HTTPS 反向代理或 SSH 隧道保护传输；命令行密码可能被具有进程查看权限的用户读取。

启用密码后，勾选「记住登录」可在服务重启后继续使用会话，最长有效期为 30 天，连续 7 天没有管理请求则失效；不勾选时使用浏览器会话 Cookie，服务端最长保留 12 小时。修改密码或关闭密码认证会撤销已有会话。管理服务的会话签名密钥保存在数据库旁的独立文件中，丢失该文件会使既有登录失效。

Cookie 不按端口隔离；代理会在 HTTP 请求和 WebSocket 握手转发前移除以 `X-Inspector-Session-` 开头的 Cookie，并保留其他 Cookie。上游应用应避免使用该前缀。管理服务位于 HTTPS 反向代理后方时，可通过 `--web-trust-proxy` 指定代理的单个 IP，并确保反向代理覆盖客户端提供的 `X-Forwarded-Proto`，管理服务只接受该代理及受信任网络的连接。

## 技术栈

TypeScript + Express + Monaco Editor + 原生 JS SPA（无框架）

## 样例截图

![](./example/1.png)
![](./example/2.png)


## License

MIT
