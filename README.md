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

需要 Node.js 20.19+ 或 22.12+；不支持 Node.js 21。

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

上游压缩由上游服务自行决定是否启用。可在分流设置中为默认上游和每条规则分别勾选「gzip」，保存后即时生效；客户端未指定 `Accept-Encoding` 时，代理会请求 gzip，并在转发前流式解压；客户端已指定该请求头时，代理保留原值。默认上游由 CLI 指定时，其压缩设置仍由设置页控制。范围请求、条件请求及禁止转换的请求保留原有协商方式。Worker 支持增量解压 gzip、deflate、br 及运行时支持的 zstd 响应，并保存压缩原始字节；展示和协议解析仍需要在内存中保存解压后的内容。

升级说明：实体 schema 发生不兼容变更时（例如新增必填的 `api_endpoint` 列），TypeORM 不会自动迁移历史数据——请直接删除 `--db-path` 指向的旧数据库文件后重启，由应用重建空库。

日志配置：

| 环境变量 | 默认值 | 说明 |
|---|---|---|
| `LOG_FORMAT` | `pretty` | `pretty` 为彩色单行终端日志；`json` 为可供 Collector/Agent 采集的 Pino NDJSON |
| `LOG_LEVEL` | `info` | Pino 日志级别，如 `debug`、`info`、`warn`、`error` |

每个代理请求均输出可关联的 `proxy request started` 与结束事件。`upstream_complete` 和 `downstream_closed` 是正常的中性结束原因；请求上传中断使用 warning，上游异常使用 error。若客户端关闭时响应尚未包含 endpoint 的 terminal SSE 事件，Recorder Worker 会额外输出 `captured response is incomplete` warning。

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
