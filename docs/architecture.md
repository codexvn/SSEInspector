# SSEInspector 项目架构

SSEInspector 是 OpenAI / Anthropic API 的透明代理检查器：客户端把上游地址指向本代理，默认原样转发请求与响应，可选的上游压缩功能会在需要时解压响应；录制、合并与展示在旁路完成。SSEInspector 服务由三部分构成——主进程代理数据面（31 个 TypeScript 文件、约 4,980 行）、Recorder Worker 观察面（独立 worker_threads，持有数据库与全部解析逻辑）、Vue 3 前端（40 个文件、约 6,050 行），仓库另含独立 Go 客户端模块。当前注册 3 个 AI endpoint（`openai-chat`、`openai-responses`、`anthropic-messages`），其余 HTTP 路径一律透传录制，`/v1/responses` 的 WebSocket 升级走独立桥接（见「典型场景」）；上游目标由 `routing.ts` 按分流规则在多个上游中选定，服务端的规则与默认上游可在设置页动态配置（见「多上游分流」）；代理与观察面之间以保序延迟队列衔接，每轮投递量以 1 MiB 为软上限，主线程零解析、零数据库访问。

对 AI 编码代理的行为约束见仓库根目录 `AGENTS.md`；本文描述架构事实与维护规则。

## Go 客户端目录

`client/` 是独立的 Go 模块，源码放在 `client/src/`，黑盒测试放在 `client/test/`。`client/src/main.go` 加密配置并启动本机代理、后台同步与管理页面；`init` 命令使用已有 GPG 密钥创建配置、主密钥文件和队列，从标准输入读取同步令牌。队列以 `libsqlite3` 构建标签链接 SQLCipher，打开队列前验证加密能力，拒绝以普通 SQLite 创建明文队列。

转发目标只来自规则，客户端可以脱离 SSEInspector 独立完成分流与模型映射。`upstreams` 数组中的目标全部平级，不再配置上游类型；客户端所在节点是否处于链路，由下游响应中的 `X-Ssei-Node` 声明决定。未命中任何规则的请求返回 404，客户端不发出上游请求，也不产生上报事件。直连上游由客户端在旁路录制请求、响应与指标后通过后台任务同步记录；经 SSEInspector 转发的请求由服务端录制，客户端只上报链路指标。直连记录在响应头到达、确认上游未声明负责记录后立即解除上报暂缓，事件随产生随上传，服务端因此能在响应结束前显示增长中的内容；声明负责记录的相邻节点保持暂缓到终态，只上报链路指标。同步请求凭 `X-SSEI-Client-Token` 完成认证。配置版本为 3，版本 1 与版本 2 的配置读取时直接拒绝并要求重新初始化，不做迁移。客户端要求至少配置一把调用方访问密钥；未配置时管理页面仍可打开，但代理拒绝全部请求。链路头只用于记录关联，不承担身份认证。每个上游可以开启「隐藏客户端标识头」：开启后转发请求不携带 `X-Ssei-*` 链路头，第三方上游无法识别本机客户端。转发到 SSEInspector 的上游必须保持默认值（照常发送链路头），因为服务端只有在收到链路头时才回 `X-Ssei-Node`，客户端据此只上报指标；隐藏后服务端与客户端会各自记录同一条请求。设计依据与方案对比见 `客户端独立分流与可选中继方案.md`。

### 模型规则与凭据

配置的 `rules` 数组按前缀分组解析：先按配置顺序选择首个路径匹配的前缀，再在该前缀内按顺序匹配具体节点，最后使用 `/*` 默认路由兜底。前缀 `prefix`（请求路径前缀）必填；前缀内的节点有两种：模型节点用 `model_pattern` 匹配请求正文中的顶层 `model` 字段，启用的模型节点必须填写该字段；`model_pattern` 按 Go 正则完整匹配，路径节点用 `path_pattern` 匹配剥离前缀后的相对路径，用于把非模型接口转发到其他上游。`path_pattern` 以 `/` 开头，末尾 `*` 表示分段前缀匹配，其余为精确匹配；`/*` 是该前缀下的默认路由。路径节点不能与 `model_pattern`、`model_rewrite` 或响应回填同时配置，代理不会按模型规则改写其正文。前缀须以单个 `/` 开头、不以 `/` 结尾且不含查询串，匹配要求结束在路径分段边界上（`/v1` 命中 `/v1/messages`，不命中 `/v10/messages`）。命中前缀后客户端从转发路径中剥离该前缀，查询串保持不变；服务端规则看到的是剥离后的路径，因此两侧的前缀规则可以叠加而互不干扰。其余字段可选：`upstream_id` 引用 `upstreams` 中的目标，`target` 是规则专属的直连地址，两者都填时以 `upstream_id` 为准；`model_rewrite` 是上游模型名，`rewrite_model` 控制是否把别名写入请求正文。上游的压缩设置随目标一起生效：`request_compression` 取 `zstd`、`gzip`、`deflate`、`br` 或 `identity`，只压缩未压缩的 HTTP 请求正文，已压缩的请求保持原样；`response_compression` 与 `return_compressed` 的语义与服务端的上游压缩设置一致。`hide_chain_headers` 为真时，转发到该上游的请求不携带 `X-Ssei-Protocol`、`X-Ssei-Trace` 与 `X-Ssei-Hop`，用于对第三方服务隐藏客户端特征。引用 SSEInspector 的上游应保持默认值 `false`：服务端缺少链路头时不会回 `X-Ssei-Node`，客户端因此不会切到只报指标的模式，两边的记录会重复。HTTP 请求在转发前读取正文中的模型名；Responses WebSocket 握手按路径接入候选前缀，连接按每一轮 `response.create` 消息中的模型名选路，同一连接上不同模型的轮次分别发往各自上游，响应中的模型名按同一规则回填。

管理页面使用主密钥加密用户输入的凭据，返回以 `ssei_enc_v1.` 开头的密文，由用户写入调用工具的配置。客户端自动检查请求头并解密带标识的值，无须配置请求头名称；`Bearer` 等认证方案前缀保持原样，无标识的值透传，密文无效时拒绝请求。HTTP 和 WebSocket 均在读取模型或升级连接前解密请求副本，客户端直连上报保留调用方原始请求头。旧版模型规则中的空 `headers` 可继续读取；非空覆盖不能静默丢弃，读取时会提示用户移除并在调用工具中配置凭据。

加密前随机数先持久化到队列的 `credential_nonces` 表，该表记录不能随事件确认删除；旧队列缺少此表时加密失败，不会自动创建空的随机数记录。此机制只对连续使用的同一数据库生效，不能单凭本地状态检测整套备份回滚或多个副本并行使用同一主密钥；备份恢复和密钥换代尚未实现。经 SSEInspector 转发时，服务端接收的是解密后的请求头，并按服务端原有规则录制。

正文带 `Content-MD5`、`Digest`、`Signature` 等校验头、SigV4 签名或 `Cache-Control: no-transform` 时，客户端跳过模型改写和压缩，正文原样传输。正文不是合法 JSON 对象、无法识别 `model` 字段或请求本身没有正文时，模型名视为空字符串参与匹配：只填写 `prefix` 的规则仍可命中，填写了 `model_pattern` 的规则不会命中；没有规则命中时返回 404。直连模式下模型名被改写后，观测数据录制的是调用方发出的原始正文，与记录的原始请求头保持同一视图。

### 中转压缩

中转 HTTP 请求的压缩由两个请求头协商。`X-SSEI-Client-Token` 使用管理页面签发的客户端令牌认证本机客户端；`X-SSEI-Transport-Encoding` 声明外层传输编码（如 `zstd`），服务端校验它与 `Content-Encoding` 一致后在代理入口流式解压。两个请求头在进入录制和上游前被移除，模型凭据与 `Accept-Encoding` 不受影响。客户端链路协议使用 `X-Ssei-Protocol`、`X-Ssei-Trace` 与 `X-Ssei-Hop` 请求头；服务端识别后在响应或 WebSocket 升级响应中返回 `X-Ssei-Node`，Recorder Worker 按链路标识列 `trace_id` 关联客户端上报的指标。普通上游的 WebSocket 轮次链路标识带 `:轮次号` 后缀。WebSocket 没有可按 HTTP 正文压缩的内容，因此不携带中继传输编码请求头。服务端按现有压缩规则决定是否向上游再次压缩，录制保留调用方原始字节。

### 同步与管理页面

同步失败采用退避重试，默认单次间隔不超过 30 秒，不限制重试次数和总持续时间。服务端返回 400、409、422 或报告序号缺口时只阻塞对应请求并保留其事件；返回其他 4xx 时同步停止并在日志中报告，这类错误通常是令牌无效或同步地址路径配置错误，需要修正配置后重启。

本机管理页面位于 `/__ssei/`，提供上游列表、分流规则、待同步队列数量和重试发送。页面可编辑 `listen`、`upstreams` 和规则；上游列表中的每一项都可以增删改，不配置上游类型；路由未命中时返回 404。同步服务地址和主密钥由配置文件管理。规则页面左侧按前缀展示树形节点，右侧编辑选中节点；「新建前缀」自动生成 `/*` 默认路由，前缀内可添加模型或路径节点，编辑前缀同步修改其下全部节点。每个上游的压缩设置沿用 SSEInspector 前端的压缩组件，WebSocket 不使用 HTTP 正文压缩。路径路由校验把 `/client-sync` 及其子路径和大小写变体保留给客户端同步接口，禁止将其配置为普通上游前缀。配置保存后立即生效：规则整体替换进行中的请求仍用发起时的快照，监听地址变化时先绑定新端口再关闭旧端口；页面与接口不返回已保存的凭据，访问受回环地址与来源校验限制。客户端启动时先为上次异常退出遗留的未完成请求补写终态：已有完整响应的请求只补写指标，其余请求标记为采集不完整。流式响应的完整性以协议终止事件为准（Responses 的 `response.completed`/`response.failed`/`response.incomplete`、Chat 的 `[DONE]`、Anthropic 的 `message_stop`），在旁路解码后按末尾窗口匹配，不依赖 TCP 读取是否返回 EOF；调用方收到终止事件后立即关闭连接属于正常结束。非流式响应按声明的内容长度或 EOF 判定。采集中断原因写入事件元数据，服务端据此区分「调用方在响应完成前断开」「上游响应在终止事件前中断」「请求正文未采集完整」等情况。

`client/src/capture/` 提供事件的异步写入器：调用方将事件交给内存缓冲后即可继续处理流量，写入器按顺序提交 SQLCipher 队列，并在失败时报告和重试。内存缓冲中的事件尚未持久化，进程异常可能丢失；调用方关闭输入后须等待写入器排空，再关闭数据库。`client/src/service/` 协调代理、录制与同步的退出顺序。Responses WebSocket 连接由消息级代理处理：每一轮 `response.create` 单独选路、改写模型名并记录一轮的耗时与字节数；其他路径的 WebSocket 连接由反向代理透明转发并采集双向原始帧字节。WebSocket 不走 HTTP 正文压缩；开启压缩时，客户端到代理、代理到上游两段分别协商 permessage-deflate。

### 初始化模板

初始化模板使用以下字段，GPG 目录、主密钥文件和队列文件必须是绝对路径，指纹是完整的 GPG 主密钥指纹。路径可以省略，默认使用用户目录下 `.sseinspector-client` 中的 `gnupg`、`master.gpg` 和 `queue.db`；`version` 可以省略，初始化产出的配置固定为版本 3。`upstreams` 中未填写的标识按声明顺序补为 `upstream-<序号>`，名称缺省时与标识相同；上游不携带类型字段，链路归属由响应中的节点声明决定。模板不保存令牌或密钥代；`ssei-client init <模板路径> [配置路径]` 从管道读取 SSEInspector 签发的同步令牌，并创建加密配置。默认启动配置位置为 `.sseinspector-client/config.json`。

```json
{
  "listen": "127.0.0.1:28474",
  "sync_url": "https://ssei.example.invalid",
  "upstreams": [
    {"id": "relay", "name": "中继", "url": "http://127.0.0.1:3000", "request_compression": "zstd"},
    {"id": "internal", "name": "内网模型", "url": "http://127.0.0.1:8000"}
  ],
  "gpg_path": "gpg",
  "gpg_home": "<GPG 目录绝对路径>",
  "fingerprint": "<GPG 主密钥完整指纹>",
  "master_file": "<主密钥文件绝对路径>",
  "queue_file": "<队列文件绝对路径>"
}
```

### 测试与发布包

客户端使用 Go 1.26。运行 SQLCipher 队列测试前，需要准备与当前平台和 C 编译器匹配的 SQLCipher 头文件、链接库及其运行时依赖，并通过 `CGO_CFLAGS`、`CGO_LDFLAGS` 和系统动态库搜索路径使它们可用；随后在 `client/` 执行 `go test -tags libsqlite3 ./...`。未使用该构建标签时，普通 SQLite 构建只用于验证拒绝创建明文队列等不依赖 SQLCipher 的行为，不能用于生产队列。

发布包由 `client/scripts/` 下的脚本构建，产物输出到 `dist/`。Windows 脚本 `build-windows.ps1 -SqlcipherDir <目录> -LibcryptoDir <目录>` 要求前一个目录中包含以 `sqlite3.dll` 命名的 SQLCipher 构建产物，后一个目录中包含 `libcrypto-3-x64.dll`。Linux 脚本 `build-linux.sh [-o <输出目录>]` 依赖 `go`、`gcc`、`pkg-config`、`patchelf` 和 `libsqlcipher-dev`；`go-sqlite3` 的 `libsqlite3` 模式在 Linux 下硬编码链接 `libsqlite3`，脚本在临时目录建立 `libsqlite3.so → libsqlcipher.so.1` 的符号链接供链接器解析，并把 `libsqlcipher.so.1` 随包复制、rpath 设为 `$ORIGIN`，运行机器无需安装 SQLCipher。Linux 产物为 x86_64 架构并链接 glibc。

跨语言集成测试 `npm run test:client-sync-integration` 同时覆盖直连记录同步与中转压缩：Go 客户端把 zstd 请求发到真实 SSEInspector 代理入口，经 `handlePassthrough` 解压后转发到回显上游，返回字节必须与客户端原始正文一致。同步服务地址可以包含反向代理的路径前缀，客户端会在该前缀之后拼接同步接口路径。

## 客户端同步接收日志

代理端提供 `POST /client-sync/v1/events:batch` 接收接口，使用管理页面签发的独立客户端令牌认证，令牌摘要保存在数据库旁的 `client-sync.json`。接口支持 zstd 压缩的 multipart 事件，并按块交给 Recorder Worker；Worker 将事件清单解析到内存，正文分块暂存于连接专属的 SQLite 临时数据库。临时数据库随连接关闭而清理，位于服务端的临时数据与服务端数据库一样不由客户端密钥加密；接入端不会修改连接的 `temp_store` 设置。

Recorder Worker 按需创建 `client_sync_requests`、`client_sync_events`、`client_sync_event_payload_parts`、`client_sync_materializations` 与 `client_sync_presence` 表，并设置 SQLite 连接的 `synchronous=FULL`。初始化会为旧版本建立的库补齐 `client_sync_materializations.failed_at`、`client_sync_materializations.applied_through`、`client_sync_events.received_at` 列和 `client_sync_presence` 表，已有数据保持不变。事件的客户端身份来自认证结果，Worker 增量计算载荷摘要；通过校验后，事件与正文分块在同一事务中发布。同一客户端、队列世代、请求和序号重复到达时，内容一致视为重传，内容冲突则回滚整个事务。事务提交后返回最高连续序号及已观察到的缺口。

直连请求的事件在等待结束指标期间就会逐步物化：Recorder Worker 只读取已确认到 `committed_through` 的事件，按 `applied_through` 增量应用请求正文与响应分块，并写入一条 `finished='pending'` 的请求记录。该记录使用首次分配并通过 `client_sync_materializations.record_id` 固定的记录 ID，列表与详情页立即可见；响应正文以流式快照经 `/api/events` 推送，详情页随分块增长。分块按到达时间 `received_at` 计算在途耗时，服务端时钟只在本机内比较。`pending` 状态的恢复标记允许后续事件继续进入接收日志，`applied_through` 记录已应用到的事件序号，避免重复读取和重复写入。Worker 重启后不保留内存快照，会从已确认事件重新播放，得到相同的在途内容。

当直连请求的结束指标和此前事件均已连续提交时，Recorder Worker 将事件恢复为完整请求记录，并在同一事务中 upsert 同 ID 的记录、写入原始响应、替换工具调用和恢复标记。终态物化会重新读取全部事件并重新解析，结果不再依赖在途阶段的内存状态；恢复标记阻止重复创建记录，并阻止请求结束后追加事件；不同客户端或队列世代的工具结果互不回填。完整性判定仍以结束指标和生命周期校验为准，在途展示不会把残缺响应当作已完成记录。终态恢复会在 Recorder Worker 中汇集完整正文并解析，大正文可能增加内存占用和阻塞时间，需要进一步优化。

客户端采集的记录额外保存本机测得的连接阶段指标：`dns_ms`、`connect_ms`、`tls_ms` 与 `connection_reused`。这些值只在客户端采集的记录中存在，HTTP 代理记录为 null；连接复用时三段耗时为 null。详情页的耗时分解在「发送请求」段之前插入 DNS、建立连接、TLS 握手三段，「发送请求」只显示扣除连接阶段后的上传时间；连接阶段全部缺失时保持原有四段形态。

管理接口 `GET /api/client-sync/status` 汇总各客户端已接收请求的待处理、已处理、处理失败数量和最近联系时间 `lastSeenAt`。该统计不包括客户端本地尚未发送的队列，也不表示已处理的请求仍保存在请求表中。客户端清单取「已接收过请求」与「有心跳记录」两者的并集，因此只发过心跳、尚未上报请求的客户端也会返回，三个计数为零。管理页面可以重新处理失败的记录；重试只改变处理状态，不删除或改写原始事件。

## 客户端在线状态

客户端在同步队列空闲时每 30 秒调用一次 `POST /client-sync/v1/heartbeat`，接口使用与事件上报相同的客户端令牌认证，不读取正文、不进入事件日志，成功返回 `204`。Recorder Worker 把服务端当前时间写入 `client_sync_presence.last_seen_at`。心跳与事件上报共用故障退避：服务端不可达时按指数退避重试且不限制次数。同步循环每轮先上报队列中的事件，队列为空时才发送心跳；心跳处于退避期间时，新事件会唤醒循环并立即上报，不需要等待心跳恢复。

「在线」表示客户端进程正在运行且能连上服务端，判定规则是最近联系时间在 90 秒以内。该状态不表示客户端有流量，也不反映其本地待发送队列。管理页面在前台每 15 秒刷新一次状态，在线时显示绿点和「在线」，超过判定窗口后显示「离线」及最近联系时刻；从未联系过的客户端显示「未联系」。

## 处理失败的原因

事件接收成功后，将其恢复为请求记录的处理过程可能失败，例如事件生命周期不完整、事件序号不连续或正文完整性校验失败。此类失败写入 `client_sync_materializations.error` 与 `failed_at`，其中 `error` 只保存代码内定义的原因文本，不包含请求正文片段或凭据。

管理接口 `GET /api/client-sync/clients/:id/failures` 按客户端返回当前失败的请求标识、原因和失败时间，客户端不存在时返回 `404`。页面上「处理失败」一列显示数量，点击可展开每条记录的原因。原因可用于判断重试是否有意义：数据本身损坏时重试会再次失败，需要修正客户端或等待客户端补齐事件后再重试。

## 总体架构图

```mermaid
flowchart TB
    SDK["客户端<br/>OpenAI / Anthropic SDK"]

    subgraph MAIN["主进程 · Node.js（backend/src + bin）"]
        CLI["bin/sse-inspector.js<br/>CLI 入口：解析参数 → setConfig"]
        INDEX["index.ts<br/>Express 装配：内部 API · 代理路由 · 前端托管 · 关停编排"]
        PROXY["proxy.ts · forward()<br/>handleProxy（注册表命中）/ handlePassthrough（catch-all）"]
        ROUTING["routing.ts<br/>多上游分流：前缀规则（挂载点剥离）+ 默认上游解析<br/>routing.json 持久化 · GET/PUT /api/routing"]
        HTTPXY["httpxy 传输层<br/>默认转发与连接管理"]
        WSPROXY["ws-proxy.ts<br/>升级接管 · proxyUpgrade 桥接 · 双向字节 tee（GET /responses 升级）"]
        TEE["请求 Transform tee + 响应观察<br/>字节旁路复制，不阻塞转发"]
        QUEUE["DeferredCaptureQueue<br/>保序延迟队列 · 每轮约 1 MiB（软上限）"]
        RCLIENT["recorder/client.ts<br/>Worker 生命周期 · RPC 关联 · UI 事件分发"]
        EVENTS["GET /api/events<br/>SSE 推流（连接级背压缓冲 · 15s 心跳）"]

        CLI --> INDEX
        INDEX -->|"POST /chat/completions · /responses · /messages<br/>（endpoints.ts 注册表）"| PROXY
        INDEX -->|"代理端口的其余 HTTP 路径（透传）"| PROXY
        INDEX -->|"server.on('upgrade')：GET /responses 升级<br/>（未注册路径 dev 让位 / prod 销毁）"| WSPROXY
        INDEX -->|"GET/PUT /api/routing（设置页）"| ROUTING
        PROXY -->|"resolveUpstream 选定目标上游"| ROUTING
        WSPROXY -->|"resolveUpstream 选定目标上游"| ROUTING
        PROXY --> HTTPXY
        WSPROXY --> HTTPXY
        PROXY --> TEE --> QUEUE --> RCLIENT
        WSPROXY -->|"双向字节 tee"| QUEUE
        RCLIENT -.->|"ui.event"| EVENTS
        INDEX -->|"recorderRpc（/api/requests · /api/stats · /api/tool-calls 等 7 条内部路由）"| RCLIENT
    end

    UP["上游 API<br/>OpenAI / Anthropic / GLM / vLLM / 私有网关"]
    SDK -->|"API 流量指向本代理端口"| INDEX
    HTTPXY <-->|"原样字节：状态码 / headers / body 不改写"| UP

    subgraph WORKER["Recorder Worker · worker_threads（backend/src/recorder）"]
        RWORKER["worker.ts<br/>捕获消息编排 · 终态判定 · 持久化"]
        WSLANE["ws-frames.ts + ws-capture.ts<br/>帧解析 → lane（turn）拆分"]
        DECODE["body-decode.ts<br/>content-encoding 解压 + JSON / UTF-8 文本回退"]
        MERGE["sse-merger.ts + stream-accumulators/<br/>Chat / Responses / Messages 流式合并"]
        DERIVE["api-usage.ts · tool-calls.ts · protocol-content.ts<br/>usage · 工具配对 · 消息预览"]
        STORE["store.ts（TypeORM · 唯一数据库入口）"]
        DB[("SQLite<br/>requests（含 api_usage 列）· tool_calls")]

        RWORKER --> WSLANE
        WSLANE -->|"合成 capture.* 复用既有管线"| RWORKER
        RWORKER --> DECODE --> MERGE --> STORE
        RWORKER --> DERIVE --> STORE --> DB
    end

    ARCHIVE["归档 Worker<br/>archive-worker.ts + parquet-archive.ts<br/>Parquet 写入、压缩和校验"]
    RWORKER <-->|"按请求分批读取与归档结果"| ARCHIVE

    RCLIENT -->|"postMessage（chunk buffer transfer 零拷贝）"| RWORKER
    RWORKER -->|"ack（背压确认）· rpc.result · ui.event"| RCLIENT

    subgraph FE["浏览器前端 · Vue 3 + Pinia + Monaco（frontend/src）"]
        LIST["ListView：列表 · 筛选 · 统计"]
        DETAIL["DetailView：详情 · MessageFlow · Raw Inspector"]
        PINIA["stores/requests.ts + api/index.ts<br/>状态 · API 客户端 · EventSource"]
    end

    INDEX -->|"静态资源（dev：vite-express HMR / prod：frontend/dist）"| FE
    EVENTS -->|"EventSource 实时推送记录增量"| PINIA
    PINIA -->|"fetch /api/*"| INDEX
```

图中有三条贯穿全系统的路径：其一是**代理路径**，客户端流量经 Express 路由进入 `forward()`（WebSocket 升级流量经 `ws-proxy.ts` 的升级接管进入 httpxy 桥接），默认由 httpxy 原样转发到上游，并在可选上游压缩模式下按客户端能力处理响应；其二是**观察路径**，转发过程中的请求与响应字节被 tee 旁路复制（HTTP 经 proxy.ts 的请求 Transform 与响应观察，WebSocket 经 ws-proxy.ts 的双向 socket tee），经延迟队列与 `postMessage` 进入 Recorder Worker，在那里完成解码、合并与落库；其三是**展示路径**，前端通过内部 REST API 拉取数据，并通过 `/api/events` 的 SSE 通道接收实时增量。三条路径彼此隔离：观察路径落后或崩溃不影响代理路径，代理路径不等待观察路径。

## 一次请求的完整数据流

```mermaid
sequenceDiagram
    autonumber
    participant C as 客户端
    participant IDX as index.ts（路由装配 / 事件流）
    participant P as proxy.ts（forward）
    participant U as 上游 API
    participant RC as recorder/client.ts（延迟队列）
    participant W as Recorder Worker
    participant D as SQLite
    participant FE as 浏览器前端

    C->>IDX: POST /v1/chat/completions（原始字节流）
    IDX->>P: endpoints.ts 注册表命中 → handleProxy(definition)
    P->>P: resolveUpstream(path) 按分流规则/默认上游选定目标
    P->>RC: 生成 UUID · beginCapture（apiType / apiEndpoint / session）
    P->>U: httpxy 转发（请求字节 tee 进 RC 队列，主线程不解析）
    U-->>P: 状态码 + 响应头 + 响应体（字节 tee 进 RC 队列）
    P-->>C: 原样响应字节（终态后 completeCapture / closeCapture）
    RC->>W: setImmediate 每轮约 1 MiB · postMessage(buffer transfer)
    W->>W: request_end → 请求体解压 / JSON 解码
    W->>W: complete / closed → SSE 解析合并 · usage · 工具配对 · 终态判定
    W->>D: upsertRecord（raw 原样 + 合并结果 + api_endpoint 身份）
    W-->>RC: ack(bytes)（背压确认，无截断）
    W-->>RC: ui.event（流式增量 / 终态）
    RC-->>FE: /api/events SSE 推送（EventSource）
    FE->>IDX: fetch /api/requests · /api/stats（读取侧）
    IDX->>W: recorderRpc 查询
```

时序中的每一步都服务于同一组不变量。默认模式下主线程只做字节搬运；可选上游压缩模式会在必要时流式解压响应：请求体经原生 `Transform` tee 后交给 httpxy 的 `buffer` 选项，响应体在 `proxyRes` 事件后观察复制，两路 chunk 与生命周期控制消息进入同一保序队列，复制与投递推迟到后续事件循环，每轮投递量以 1 MiB 为软上限（单个超过 1 MiB 的 chunk 单轮仍全量投递）。队列没有 pending 上限也没有截断——Worker 慢或大体量并发时主线程内存可无限增长（已知风险，换取「完整记录、绝不截断」的产品语义）。请求身份在进入 `forward()` 时一次确定：注册表命中的走对应 `apiType/apiEndpoint`，未命中的固定 `passthrough`，并从请求头提取会话标识（已知 session 头列表优先，任意 `*-session-id` 后缀头兜底）。上游目标同样在进入转发前由 `routing.ts` 按分流规则一次解析（细则见「多上游分流」），记录的 `upstream_url` 即最终目标。

终态判定全部在 Worker 内完成。AI endpoint 依据 terminal SSE 事件（如 `response.completed`）判断客户端提前关闭时结果是完整还是部分错误；透传记录不做协议判断，只按通用完成 / 中断状态落库。`request_aborted`（上传中断，记 499）只持久化已捕获字节，不解析未完成请求。Worker 异常退出时代理继续透传、内部 API 返回 503，并按 1s / 2s / 5s 退避重启；进程收到 SIGINT / SIGTERM 后先停止接收新连接，Worker 有 4 秒优雅收尾加至多 1 秒强制终止，总关停时间不超过 5 秒。

## 典型场景

HTTP 流量场景共用同一条 `forward()` 管线，差异只在入口判定与观察面分支，入口判定由 `endpoints.ts` 注册表完成（三个 AI endpoint 均以 POST 方法注册）；WebSocket 流量走独立的升级接管路径，不经过 Express。

### 压缩响应与可选转发解压

Worker 按响应的 `Content-Encoding` 增量解压 gzip、deflate、br 和 zstd，按编码相反的顺序处理多层编码。解压结果用于展示和协议解析，线上压缩字节写入独立的 `raw_responses` 表，并与请求记录一起事务提交；轮转归档逐条读取这些字节，删除记录时由外键级联删除。解压不设置总量限制，展示和协议解析仍需在内存中保存解压后的内容；压缩数据损坏时保留已收到的原始字节并标记解压错误。

默认上游和各条分流规则分别维护压缩设置，保存在 `routing.json` 中，并在设置页保存后即时生效；CLI 覆盖默认上游地址时，默认上游的压缩设置仍然生效。代理按配置独立向上游声明支持的编码，上游可以选择不压缩。新建上游默认与上游协商 gzip、br 和 zstd。

设置页只按配置展示协商编码；四种编码都由代理编解码，不存在只能透传的编码。Worker 保存已接收的压缩字节，任何已支持编码都能解压用于解析；重写配置后立即生效。

客户端发送 `Accept-Encoding` 时，代理按可接受编码和权重透传或流式转换响应；上游未压缩时，代理根据客户端的编码权重决定是否压缩。客户端未发送请求头时，代理按设置解压或透传，无论代理是否主动向上游协商。204、205 和 304 响应无需转换编码；响应需要选择编码而客户端拒绝所有可用编码时，代理返回 406 并记录该结果，此时上游可能已经执行该请求。

范围请求、条件请求和客户端禁止转换的请求保留原始上游协商，且不转换响应；上游禁止转换、返回部分内容或无法解码时，代理不能为适配客户端而转换该响应。HEAD 使用与 GET 相同的协商和编码决策，仅调整响应元信息，不执行正文转换。转换时移除不再适用的内容长度与校验头，录制仍使用已接收的上游原始字节；多层 `Content-Encoding` 按编码的相反顺序逐层解压，转换后的响应按 `Accept-Encoding` 区分缓存。

### OpenAI 协议流量

`POST /chat/completions` 与 `POST /responses` 命中注册表，走 `handleProxy`，capture 身份为对应的 openai endpoint。流式响应在 Worker 侧合并：Chat 走 chunk 增量合并，Responses 以 `response.output[]` snapshot 为唯一事实源；终态由 terminal SSE 事件判定，客户端提前关闭时据此区分完整结果与部分错误。字段保留细则见「流式合并维护规则」。

### Claude 协议流量

`POST /messages` 命中 `anthropic-messages`，与 OpenAI 流量共用同一条管线，差异只在 accumulator 与 usage 提取；字段保留细则（引用、thinking 签名、未知块与缓存 usage 字段）见「流式合并维护规则」。

### WebSocket 流量（Responses WS 模式）

WebSocket 升级请求（`GET /v1/responses` 携带 `Upgrade: websocket` 头）不进入 Express——Node 将升级请求作为 `'upgrade'` 事件而非 `'request'` 事件分发，由 `ws-proxy.ts` 在 `http.Server` 上接管。命中注册表 `wsRoutePattern`（当前仅 `openai-responses`）的升级请求有两种桥接方式，由命中路由的压缩设置决定。未开启 WebSocket 压缩时，请求经 httpxy 自带的 `proxyUpgrade()` 建立上游 WebSocket（ws / wss，随上游 scheme 派生）桥接，101 回写与双向管道由 httpxy 完成，`sec-websocket-extensions` 原样透传，客户端与上游直接协商 permessage-deflate。开启 WebSocket 压缩时，`ws-compression-bridge.ts` 用 `ws` 分别终止两侧连接：先以上游身份完成握手，再向客户端确认升级，两段连接各自协商压缩与子协议，消息在代理内解压后重新压缩转发，上游握手失败时保留其 HTTP 状态与响应头返回客户端。两种方式下主线程都只对两个方向的原始字节做被动 tee，与 HTTP 数据面的 body tee 完全对称，不解析任何帧语义。字节 tee 必须在桥接建立之后挂载：提前挂 data 监听会把流切到 flowing 模式，拨号期间到达的帧会被 tee 独占消费而丢失转发。

帧解析与 lane 记录全部在 Recorder Worker 内（lane 指同一 WS 连接内以 `stream_id` 区分的并发会话维度）：`ws-frames.ts` 纯函数解析器切分双向字节流（掩码解除、分片重组），`ws-capture.ts` 把每个 `response.create` 生命周期（一个 turn）翻译成合成的 capture.* 消息，经同一消息链复用全部既有管线——server 信封解开后内层事件序列化为 `data:` 行进入 responseText（live 推送、合并、终态判断三条路径直接复用），原始信封以 NDJSON 行存入 `response_body`。协商了 permessage-deflate 的连接上，帧解析器按消息解压并维护每个方向的滑动字典，落库的 `response_body` 与合并结果均为解压后的内容。记录的 method 为 `WS`，新增可空 `stream_id` 列承载 lane 维度（隐式默认 lane 落库为 null），同一 `stream_id` 顺序多个 turn 产生多条记录，上一 turn 未结束时同 lane 收到新 `response.create` 则旧 turn 按错误收尾。请求级 `error` 信封终结对应 turn 且不关闭连接；连接断开（FIN 与 RST 均视为该侧离开）时，下游离开把未完成 turn 转译为 `capture.closed`（已有 terminal 事件则记为完成，否则部分保存），上游离开或出错转译为 `capture.failed`；坏 JSON 文本帧与终态后迟到的信封被跳过且原文不落任何记录（与 `response.steer` 同属当前版本的已知限制，后者仅透传不单独记录）。

升级处理器的分流判定先于路径注册表：只有 `Upgrade` 令牌为 `websocket` 且携带 `Sec-WebSocket-Key` 的请求才视为 WebSocket 升级。代理端口上未命中注册表的 WebSocket 升级连接会被销毁；开发模式的 Vite HMR 使用独立的管理端口。带升级语义但不是 WebSocket 的请求按 RFC 语义拒绝升级：处理器删除 `Upgrade` 与 `HTTP2-Settings` 头，从 `Connection` 头剥除对应令牌，再用 `req.rawHeaders` 重建请求字节，经 `server.emit('connection')` 进入普通 HTTP/1.1 请求管线。被剥离的都是逐跳头，上游收到的请求不变，仅记录中的请求头展示与线上原始字节存在此差异。桥接限制每个 socket 的拒绝次数，避免异常升级请求形成循环。

### 请求与等待首包阶段

记录在请求体接收完成时（`request_end`）即写入数据库，该时刻通常在请求发出后毫秒级以内：此时 `finished = pending`、`status = 0`，读取侧派生状态为「等待响应」，列表随即可见（upsert 自带 SSE `update` 推送，无需等待轮询），请求体与 `model` 字段此时均已解析。上游返回响应头（`response_start`）后 `status` 列更新，同一行自动派生为 `streaming`（传输中）；首个 body chunk 到达前 `streamText` 为空。详情页流式卡片的渲染条件是 `isStreaming` 而非 `isStreaming && streamText`，空内容时同样显示「实时接收中…」卡片，`StreamLive` 的 `min-height: 3em` 保证卡片有可见高度；列表页预览列以「等待响应…」「流式传输中…」分别标识两个阶段（状态徽章为「等待响应」/「传输中」）。上游在请求体接收结束前即返回响应的早响应场景由 Worker 兜底：落库由响应阶段的 streaming 记录接管（请求体仍随该记录入库），请求阶段不再重复写入。

### 透传流量

代理端口上未命中注册表的 HTTP 路径进入 catch-all `handlePassthrough`，与 AI 流量共用 `forward()`：同样生成 UUID、tee 字节、落库，身份固定为 `passthrough`。Worker 对透传短路全部协议逻辑，详情页走 raw inspector，列表以灰色「透传」徽章区分。

### 多上游分流

服务端的代理目标不是全局单值，而是由 `routing.ts` 在每次转发前按同一张规则表解析，HTTP 代理路由、catch-all 透传与 WebSocket 升级三处消费点行为一致。本节描述的是 SSEInspector 服务端的分流；Go 客户端的未命中行为是返回 404，见 `客户端独立分流与可选中继方案.md`。规则表为有序数组：自上而下取第一条启用且前缀命中的规则；前缀按路径段边界匹配（`/v1` 命中 `/v1` 与 `/v1/...`，不命中 `/v1foo`）；命中规则的请求按挂载点语义剥离前缀后转发（`/easytier/v1/models` 上游收到 `/v1/models`，路径恰为前缀时剥离为 `/`，query 串原样保留；需要在上游保留前缀时，把前缀写进规则上游地址的路径即可组合还原），根前缀 `/` 无可剥离；未命中则回落默认上游，默认上游不剥离、转发完整请求路径；两者皆无时 HTTP 请求返回 503 状态码与中文错误信息，WebSocket 升级回写 503 后关闭连接，被拒绝的请求不产生录制记录。

配置持久化在与 SQLite 同目录的 `routing.json`（数据卷内，随库备份），保存走整文档替换：校验通过后先写入临时文件并原子替换目标文件，再整体替换内存快照，因此保存即时生效、无需重启，在途请求继续读旧快照。默认上游有两个来源：CLI `--upstream`（可选参数）与设置页保存值；显式传入时以 CLI 传入值为准（仅本次运行生效，不回写文件），设置页会显示覆盖提示。

启动时校验：生效默认上游与启用中的规则同时为空时，启动阶段即退出进程。上游地址必须使用 http(s) 协议，允许携带路径前缀（规则命中时与剥离前缀后的路径拼接，默认上游与完整请求路径拼接，与历史 `--upstream` 的拼接语义一致），不得携带 query、hash 或凭证；CLI 传入值与规则中的上游按同一规格校验，CLI 值非法时在启动阶段即终止进程。`/client-sync`、`/client-sync/...` 及其大小写变体是客户端同步接口的保留路径，设置页和配置保存校验都拒绝将其作为普通上游前缀。WebSocket 升级与 HTTP 同语义：分流解析先于路径注册表（带前缀的 `/easytier/v1/responses` 剥离后按 `/v1/responses` 命中注册表的 `wsRoutePattern`），发往上游的路径同样剥离前缀，录制记录保留客户端原始路径。

设置页（`SettingsView`）按上游与路由、凭据别名、数据与归档分组。路由分组提供默认上游编辑、规则的增删改、上移下移排序与启用停用开关；各规则的压缩选项可以展开编辑。压缩设置以「客户端 → 代理 → 上游」的链路图呈现：代理居中，左右两侧各画一段可配置连线，控件直接挂在它所影响的连线上；图下方按客户端是否提供 `Accept-Encoding` 说明代理的处理方式，实际响应编码还取决于上游响应。布局按组件自身可用宽度切换，窄容器下改为纵向排列。分类切换保留未保存的草稿，离开设置页时提示未保存的修改，保存失败的校验错误以中文清单展示。路由配置不属于录制数据，不经 Recorder Worker 与数据库，主线程只在启动与保存两个时机对 `routing.json` 做一次同步读写，数据面每请求只读内存快照（不触碰「代理主线程不访问数据库」红线）。

### 数据轮转

录制数据按数据量轮转：记录总数超过「触发阈值」时，单次最多选取 5,000 条已结束的最老请求，连同工具调用与压缩响应原文写入数据库同目录 `retention-archive/` 下的 Parquet 文件。每批原始数据使用 2 GiB 软上限，达到上限时在请求边界结束，单条超过上限的请求仍完整写入；Parquet 内部使用 zstd 压缩。文件名包含时间戳和随机标识，已存在的 `.json.gz` 文件仍可列出和下载。归档文件通过回读和全字段聚合校验后原子发布，数据库再以事务分批删除已归档记录；校验或写入失败时不删除记录。`tool_calls` 和 `raw_responses` 依赖外键级联删除。

一个 Parquet 文件包含两类行：`record_type = 'request'` 的行保存 `requests` 全部原始列和可选的 `raw_response` 二进制数据；`record_type = 'tool_call'` 的行保存工具调用，`request_id` 将两类行关联起来。工具调用原表的 `id`、`arguments`、`result` 和 `created_at` 分别写入 `tool_record_id`、`tool_arguments`、`tool_result` 和 `tool_created_at`。ID 列启用 Bloom Filter，并在归档完成后检查实际生成情况。DuckDB 默认只能为标量列写入 Bloom Filter，因此工具调用使用独立的标量行。读取多个文件时应使用 `union_by_name = true`，以兼容未来新增的请求列。

主线程每 60 秒通过 Recorder Worker 探查是否需要轮转，也可在设置页手动执行。Recorder Worker 按请求分批读取数据，独立的归档 Worker 负责 DuckDB 写入、压缩与回读校验；录制和查询消息可以在读取间隙继续处理，设置页展示最近一次归档任务的状态。同一时间只运行一个归档任务。Recorder Worker 使用临时触发器跟踪候选记录的变更，并检查其他数据库连接的写入；删除事务取得写锁后重新核对，发现变化时保留源数据并等待下次重试。

DuckDB 使用系统临时目录中的磁盘数据库暂存，内存上限按主机内存设置为 512 MiB 至 8 GiB；单条请求正文和原始响应仍需读入内存。首次超过触发阈值时会创建 `retention-progress.json`，后续探查和进程重启均继续分批处理，直到达到保留量或用户关闭轮转。归档文件发布后、数据库事务提交前若发生中断，可能留下重复归档，但原始记录会保留。自动清理已发布归档和 SQLite VACUUM 不属于轮转功能。

设置页支持按文件名搜索归档，并按每页 20 个文件分页显示。用户可以下载或删除单个已发布的归档文件；删除前页面会要求确认，删除操作与归档发布和数据库删除串行执行，避免在归档提交过程中移除文件。文件名校验同时适用于旧 gzip 归档和 Parquet 归档。

### 压缩请求体

`/api` 以外的路由不挂任何消费请求体的中间件：body-parser 会消费并破坏压缩体，且可能拒绝 zstd。客户端请求先经 tee 复制原始字节，再按配置决定是否对未压缩正文进行流式压缩；请求头 `content-encoding` 随 capture metadata 进入 Worker，`body-decode.ts` 按 identity / gzip / deflate / br / zstd 解压后再 `JSON.parse`。观察面的解码失败只记录错误，不影响代理转发。

### 时间与耗时记录

每个请求在进入 `forward()` 时取一次 `startedAt`（`Date.now()`）并生成 ISO 8601 格式的 `timestamp`，两者随 capture metadata 进入 Worker。除 `startedAt` 外，主线程还在事件发生的同步位置为 capture 控制消息与响应 chunk 打点 `at`（epoch ms）：`request_end`（客户端请求体发送完成）、`response_start`（上游响应头到达）、首个 `response_chunk`（首字）、`complete/closed/failed`（终态）。打点随消息经延迟投递队列携带，Worker 一律以 `at` 结算耗时——投递队列的排队延迟（背压时可达秒级）不会扭曲统计。WebSocket 路径同源：`ws_chunk`/`ws_close` 携带 `at`，lane 管理器把帧到达时刻贯通进合成 capture 消息（turn 的起点也取首帧到达时刻）。

持久化的分段指标（均可空，旧记录为 null）：`request_sent_ms`（发送耗时，客户端→代理请求体收完）、`response_start_ms`（响应头到达）、`first_chunk_ms`（首字耗时，首个响应 chunk 到达的 TTFT 近似；无 chunk 的空响应退回响应头到达时刻）、`duration_ms`（总计，终态 `at - startedAt`）、`request_bytes` / `response_bytes`（网络层线上原始字节，压缩体按实际传输字节计）、`response_chunk_count`（响应 chunk 总数）、`response_chunk_timeline`（JSON 四元组数组 `[偏移 ms, 原始字节, 解码后起始字符, 解码后结束字符]`，上限 1 万条，仅详情接口返回；详情页把时间线按固定桶数聚合成密度柱——柱高对应该时刻的 chunk 数，悬停柱按字符区间从响应原文切出该批 chunk 的内容弹框展示）、`response_decoded_bytes`（gzip/deflate/br 响应解压后的字节数，与线上字节相除即压缩比；解压仅做字节计数，失败记 debug 不影响录制）。接收耗时与吞吐为读取侧派生值：接收 = 总计 − 首字，吞吐 = 响应字节 ÷ 接收耗时。指标口径参考 CLIProxyAPI 的 Latency/TTFT 模型（其 TTFT 刻意忽略服务端工具流量；本代理数据面不解析内容，以首个响应 chunk 为协议无关近似）。主线程日志的 `durationMs` 仍由 `Date.now() - startedAt` 计算，与 Worker 落库值语义一致、数值可能略有差异。请求阶段落库的记录已携带发送耗时与请求字节；响应开始后的流式实时快照（`publishLiveSnapshot`，仅推送不落库）会继续刷新首字耗时、累计响应字节与流式统计，列表在传输中即可见。

## 分层职责

### 主进程：代理数据面

`proxy.ts` 的 `forward()` 是唯一转发入口，`handleProxy` 与 `handlePassthrough` 只差一个 `EndpointDefinition` 参数——注册表命中与未命中共用同一条 capture 管线，均生成 UUID 并录制。默认由 httpxy 管理转发与连接；请求和响应需要转换编码时使用流式压缩或解压管道，录制仍保留转换前的请求字节与上游原始响应。共同参数为 `changeOrigin: true`、`xfwd: false`；数据面不引入手写 `http.request` 或 `res.write` 循环。客户端先关闭时由 httpxy 终止上游连接，只记录 `downstream_closed`；上游异常才输出转发失败日志。

压缩选项分别作用于默认上游和分流规则，支持 gzip、deflate、br 与 zstd。上游响应协商独立于客户端声明；客户端已发送 `Accept-Encoding` 时，代理根据其可接受编码转换或透传响应，未发送时则按设置解压或透传。请求已携带内容编码时原样透传，未压缩请求可配置为向上游压缩；包含禁止转换声明或正文校验信息的请求会被拒绝。详情页展示两段连接的实际编码，历史记录缺少实际编码时显示未知。

### 主进程：内部 API 与前端托管

`index.ts` 分别装配代理和管理服务。代理端口默认是 `3000`，两个服务的监听地址分别通过 `--host` 和 `--web-host` 指定，管理端口必须通过 `--web-port` 指定，两个端口不得相同。代理服务的所有 HTTP 请求进入代理路由，不经过 JSON body 解析。管理服务提供网页和管理 API；管理 API 使用 compression 和 JSON 解析，SSE 响应跳过压缩。启用密码时，`web-auth.ts` 使用 HttpOnly、SameSite=Strict 的 Cookie 标识会话；`web-session-store.ts` 经 Recorder Worker 将会话摘要和有效期保存在 SQLite 中。修改密码或关闭认证时撤销旧会话；修改类请求同时校验来源和会话关联的防跨站请求凭证。浏览器不按端口隔离 Cookie，代理在 HTTP 和 WebSocket 握手转发与录制之前移除 `X-Inspector-Session-` 前缀的 Cookie。`/api/events` 通过 `RecorderUiEventBuffer` 处理背压，每 15 秒发送心跳。开发模式经 vite-express 提供 HMR，生产模式服务 `frontend/dist`。

### Recorder Worker：观察面

`worker.ts` 是数据库、SSE 合并、usage、preview 与工具配对的唯一运行时所有者。主线程与 Worker 之间的消息协议（`recorder/protocol.ts`）为强类型联合：捕获侧为 `capture.` 前缀的十一条消息：HTTP 生命周期八条（`start`、`request_chunk`、`request_end`、`response_start`、`response_chunk`、`complete`、`closed`、`failed`）与 WebSocket 连接三条（`ws_open`、`ws_chunk`、`ws_close`）；查询侧 `rpc` 与关停侧 `shutdown`；回程 `ready / ack / ui.event / rpc.result / fatal`。`apiEndpoint === passthrough` 时 Worker 短路协议逻辑：不合并、不写 usage、不写 tool_calls、不做 terminal 判断，请求体仍可解码为 JSON 或 UTF-8 文本，响应保留完整 raw。

### 存储：不做迁移的检查记录库

TypeORM 以 `synchronize: true` 同步 schema，不维护 migration；实体不兼容变更时删除旧 DB 重建。`requests` 表含必填 `api_type` 与 `api_endpoint` 列，读路径以这两列为准，path 只用于展示与搜索；记录身份经 `resolveRecordIdentity` 单一入口校验（透传要求两列同时为 `passthrough`，AI 校验 path 与 endpoint 一致）。请求凭据在落库前脱敏，`credential_hash` 保存脱敏前计算的 SHA-256，`credential_hint` 保存脱敏前计算的开头和结尾各 4 个字符。`credential_aliases` 表保存哈希与别名。启动时分批补齐旧记录缺失的 `credential_hash` 与 `credential_hint`，补齐过程只读取旧记录的原始请求头，不修改请求头本身，因此脱敏功能上线前写入的记录保持原样。SQLite 更新大正文所在行会产生大量磁盘写入，因此大数据库首次启动可能需要较长时间。列表经 Worker 按完整哈希筛选，筛选项支持按密钥简写、哈希和别名查找。慢 SQL（超过 200ms）只输出耗时与 SQL 文本，不输出参数与结果。

请求头脱敏由 `credential-redact.ts` 的 `redactCredentialHeaders` 统一实现，HTTP 代理、WebSocket 代理和客户端上报物化三条写入路径都在构造记录时调用。脱敏只处理 `authorization`（仅 Bearer 方案）、`x-api-key`、`x-goog-api-key` 与 `api-key` 四类凭据头：凭据长度不小于 12 时保留开头和结尾各 4 个字符，中间替换为省略号；更短的凭据整体替换为省略号。凭据哈希与简写必须在替换之前用完整值计算，替换后的值无法还原，也不能再用于计算哈希。请求正文、工具调用参数和响应内容不属于脱敏范围，代理按原样保存。

### 前端：展示面
### 字体与排版

界面字体随构建产物分发，不依赖访问者系统安装的字体：正文与中文使用思源黑体（Noto Sans SC），ID、哈希、时间和代码使用 JetBrains Mono，两者均以 SIL Open Font License 1.1 授权，通过 `@fontsource-variable` 引入。中文字体按 Unicode 范围拆成多个子集，浏览器只下载页面文字命中的子集，实测 40 行中文列表的字体下载量约 755 KiB。

字号统一为整数像素，共 10 个档位，不再使用 `rem` 推导：以 14 px 为基准换算时，`0.78rem` 一类的写法会得到 10.92 px 这类非整数，在 1.25 倍系统缩放下中文笔画会落在半个物理像素上而发虚。标题不使用负字距，中文收紧会显得拥挤。页面 `lang` 为 `zh-CN`，使浏览器按中文规则处理断行、标点与字体回退。

列表页（`ListView`）承担筛选与统计，统计栏依次为 `全部 · OpenAI · Anthropic · 透传 · 进行中 · 错误`，点击任一项即按该类别筛选（「进行中」= 等待响应与传输中两态之和）。搜索框只筛选当前页的 ID、路径、模型、预览和会话，不搜索完整的请求体与响应体；凭据筛选支持密钥简写、哈希和别名。全局导航（`App.vue`）在列表、详情与设置之间切换。列表的速度列不做实时估算：进行中的记录显示状态文案，终态记录以 usage 返回的输出 token 为主计算 `tok/s`，usage 缺失时以响应字符数（`responseChars`）兜底显示 `字/s`，两种单位明确区分，不做 token 数的换算猜测。详情页在元信息下方提供 F12 Network「时间」面板风格的「耗时分解」（`TimingWaterfall`）：分段彩条与图例展示 发送请求（含请求字节）→ 响应头到达 → 等待首字（TTFB）→ 内容下载（含响应字节、吞吐、chunk 数与压缩比）四段；出现停顿时追加红色「流式停顿」行（次数与最长间隔）。传输中的记录实时刷新；旧记录无打点时整卡隐藏，等待首字阶段显示进行态。详情页（`DetailView`）按记录身份分叉：AI 记录走协议合并视图（`MessageFlow` 消息卡片流、工具配对、上下文组成分析），透传记录走 raw inspector（headers + 正文多查看器）。正文块（`BodyInspector`）提供「原始 + 按内容格式预览」的查看器切换：JSON 提供格式化视图、XML/HTML 提供缩进视图（`formatPrettyXml` 尽力而为，不校验标签配对）、文本类提供 Markdown 渲染（默认选中，与消息卡片共用 `MarkdownRender` 渲染管线）、form 提供字段表；AI 响应体的 JSON 查看器展示协议合并结果。消息卡片（`BaseTextCard`）对消息文本做同款识别：内容本身是对象/数组形态的 JSON 或 XML 字符串（如模型输出的结构化标注）时默认展示对应格式化视图，否则保持 Markdown 渲染与原文两态。可用查看器按 Content-Type 优先、内容嗅探兜底给出；内容过大时 JSON / XML / Markdown 查看器默认退回原始，仍可手动切换，格式化在首次切换时懒生成。前端不从 path 推断协议，一律使用 API 返回的 `apiEndpoint`。大体积内容按需挂载：请求体和响应体的 Monaco 编辑器只在对应折叠区打开时创建，上下文组成分析在独立的 `request-analysis.worker.ts` 中解析，主线程不同步解析大型请求体。

消息卡片流与响应卡片的构建逻辑抽离为纯函数模块（`message-flow.ts`、`response-flow.ts`），测试与离线校验可直接调用这些函数。多模态块由 `MediaBlockCard` 预览：Anthropic 的 `image` 与 `document`、OpenAI Chat 的 `image_url`、`file`、`input_audio`，以及 OpenAI Responses 的 `input_image` 与 `image_generation_call` 都渲染为图片、播放器或文档入口。加密类块（`reasoning`、`compaction`、`redacted_thinking`）展示完整原始字段；有可读推理摘要时同时保留原始密文。多模态结构信息在展开时格式化，工具结果在卡片挂载时格式化，均不替换或截断内容。

用户打开会话差异对比后，`diff-input.worker.ts` 将两侧数据格式化为可比较的文本，请求体无法解析为 JSON 时使用原文。Monaco 的编辑器 Worker 计算完整差异，编辑器按可视区域渲染结果。用户可以展开未变更的行，并在单栏和双栏之间切换。

消息流只渲染已展开分组的正文。用户跳转到指定分组时，弹窗会展开该组，并滚动到该组的位置。

## 关键目录与文件职责

| 路径 | 职责 |
|------|------|
| `bin/sse-inspector.js` + `bin/parse-args.js` | CLI 入口（CJS）：参数解析、config 填充、dev（tsx 源码）/ prod（dist 产物）分流 |
| `backend/src/index.ts` | Express 装配：内部 API、代理路由、静态资源、SSE 事件流、5 秒关停编排 |
| `backend/src/proxy.ts` | 数据面转发与字节 tee，`forward()` 唯一转发入口 |
| `backend/src/proxy-headers.ts` | HTTP 与 WebSocket 代理共用的请求头过滤和会话标识提取 |
| `backend/src/proxy-compression.ts` | 请求和响应的流式编码、解码与客户端编码选择 |
| `backend/src/credential-hash.ts` + `credential-redact.ts` + `entity/CredentialAlias.ts` | 凭据哈希与简写的计算、请求头脱敏，以及哈希与别名的持久化模型 |
| `backend/src/routing.ts` | 多上游分流：前缀规则与默认上游解析、校验、routing.json 持久化 |
| `backend/src/retention.ts` | 数据轮转：retention.json 配置读写与校验、轮转判定纯函数 |
| `backend/src/ws-proxy.ts` | WebSocket 升级接管：按压缩设置选择 httpxy 透传桥或压缩桥，双向字节 tee |
| `backend/src/ws-compression-bridge.ts` | 两端独立协商压缩与子协议的 WebSocket 桥，消息在代理内解压后重新压缩 |
| `backend/src/recorder/ws-frames.ts` | WS 帧解析纯函数（掩码解除、分片重组、permessage-deflate 解压、控制帧观察） |
| `backend/src/recorder/ws-capture.ts` | WS lane 管理器：帧 → turn → 合成 capture.* 消息（复用既有管线） |
| `backend/src/config.ts` | 中央配置容器，CLI 启动时经 `setConfig()` 填充，无环境变量回退 |
| `backend/src/web-auth.ts` | 管理页面密码校验、Cookie 会话和请求来源校验 |
| `backend/src/web-auth-cookie.ts` | 管理会话 Cookie 的命名和代理转发过滤 |
| `backend/src/web-session-store.ts` | Express 会话存储的 Recorder Worker 适配器 |
| `backend/src/recorder/web-auth-store.ts` | 管理会话及密码变更状态的持久化 |
| `backend/src/entity/WebAuthSession.ts`、`backend/src/entity/WebAuthMetadata.ts` | 管理会话及密码变更状态的数据模型 |
| `frontend/src/auth.ts` | 管理请求和防跨站请求凭证 |
| `backend/src/endpoints.ts` | AI endpoint 唯一注册表，路由模式与 provider 从此派生 |
| `backend/src/types.ts` + `record-identity.ts` | `as const` 协议常量与 `resolveRecordIdentity` 记录身份入口 |
| `backend/src/recorder/client.ts` | Worker 生命周期、RPC 关联、延迟队列投递、重启退避 |
| `backend/src/recorder/capture-queue.ts` | 保序延迟队列本体（每轮约 1 MiB drain 软上限，无 pending 上限） |
| `backend/src/recorder/ui-event-buffer.ts` | `/api/events` 连接级背压缓冲 |
| `backend/src/recorder/protocol.ts` | 主线程与 Worker 的强类型消息协议 |
| `backend/src/recorder/worker.ts` | 观察面主体：解码、合并、usage、工具配对、持久化 |
| `backend/src/recorder/archive-worker.ts` | 后台归档线程：向录制线程请求数据并执行 Parquet 写入与校验 |
| `backend/src/recorder/response-decoder.ts` | 压缩响应的增量解压、编码顺序与解压上限 |
| `backend/src/recorder/parquet-archive.ts` | DuckDB 暂存、Parquet 写入、ID Bloom Filter 与回读校验 |
| `backend/src/entity/RawResponse.ts` | 压缩响应原始字节及其与请求记录的关联 |
| `backend/src/sse-parser.ts` | SSE 底层解析（raw 文本 → `SSEChunk[]`，无业务语义） |
| `backend/src/sse-merger.ts` + `stream-accumulators/` | 按 endpoint 分派的流式合并门面与三个 accumulator |
| `backend/src/body-decode.ts` | 请求体解压 + JSON 解码纯函数（失败只返回 error 不抛） |
| `backend/src/store.ts` + `entity/` | 持久化、列表摘要、统计、相邻记录与工具调用查询 |
| `backend/src/api-usage.ts` | usage 写入与 endpoint 专属 token 字段提取 |
| `backend/src/protocol-content.ts` + `tool-calls.ts` | 协议内容提取与工具调用 / 结果配对 |
| `backend/src/logger.ts` + `db/slow-query-logger.ts` | Pino 统一日志入口与慢 SQL 日志 |
| `frontend/src/views/` | `ListView`（列表筛选统计）、`DetailView`（详情分叉视图）与 `SettingsView`（多上游分流设置） |
| `frontend/src/components/` | 消息卡片族（user / assistant / thinking / tool call / 多模态块（`MediaBlockCard`）等）、`MessageFlow`、`BodyInspector`（正文多查看器）、`MarkdownRender`（共享 Markdown/图表渲染）、`StreamLive`、`TokenSpeed`、`TimingWaterfall`（F12 风格耗时分解）、`HeadersViewer`、`DiffViewer` 等 |
| `frontend/src/stores/requests.ts` + `api/index.ts` | Pinia 状态与 `/api` 客户端（含 EventSource 实时更新） |
| `frontend/src/components/CompressionSettings.vue` | 默认上游与分流规则共用的压缩设置 |
| `frontend/src/response-flow.ts`、`message-flow.ts` 等 | 前端纯函数：响应卡片与消息卡片的描述对象（descriptor）、多模态块识别（`media-block.ts`）、body 展示、token 速度、耗时分解（`format-timing.ts`）、上下文组成 |
| `frontend/src/workers/request-analysis.worker.ts` | 请求体上下文组成分析（避免主线程解析大 body） |
| `frontend/src/workers/diff-input.worker.ts` | 格式化会话差异对比的两侧文本，保留无法解析为 JSON 的原文 |

## 内部 API 一览

| 路由 | Worker RPC | 用途 |
|------|------------|------|
| `GET /api/requests` | `requests.list` | 分页列表；类别、`sessionId` 与 `credentialHash` 筛选条件组合 |
| `GET /api/credentials` · `PUT /api/credentials/:hash` | `credentials.list` / `credentials.setAlias` | 查询凭据简写和别名，或保存、删除别名 |
| `GET /api/requests/:id` | `requests.detail` | 单条记录详情（headers、raw body、合并结果） |
| `GET /api/requests/:id/prev` · `/next` | `requests.prev` / `requests.next` | 同一会话内的相邻记录 |
| `GET /api/requests/:id/neighbors` | `requests.neighbors` | 相邻记录摘要 |
| `GET /api/stats` | `requests.stats` | 分类计数（含 passthrough） |
| `GET /api/events` | ——（`ui.event` 直通） | SSE 实时事件流 |
| `GET /api/tool-calls` | `tools.list` / `tools.pair` | 按 requestId 列出工具调用，或按 `toolName` + `toolCallId` 配对结果 |
| `GET /api/routing` | ——（主线程 `routing.ts`） | 读取分流配置状态（CLI 上游、持久化默认上游、生效默认上游与规则列表） |
| `PUT /api/routing` | ——（主线程 `routing.ts`） | 整文档替换分流配置；校验失败返回 400 与中文错误清单，成功即时生效 |
| `GET /api/retention` | `requests.stats` + `retention.archives`（配置读取走主线程） | 读取轮转配置、当前记录总数与按文件名筛选的分页归档列表 |
| `PUT /api/retention` | ——（主线程 `retention.ts`） | 保存轮转配置（retention.json 原子写）；启用时触发阈值与保留量必填，Worker 每次执行前强制重读文件 |
| `POST /api/retention/run` | `retention.run` | 手动立即轮转：超限时先导出归档再删除最老记录 |
| `POST /api/retention/start` | `retention.start` | 启动或复用后台归档任务，立即返回任务是否已启动 |
| `GET /api/retention/status` | `retention.status` | 查询当前进程中最近一次归档任务的状态和结果 |
| `GET /api/retention/archives/:name` | ——（主线程文件 IO） | 下载归档文件（文件名白名单校验防路径穿越） |
| `DELETE /api/retention/archives/:name` | `retention.delete` | 删除单个已发布归档，并与归档提交操作串行执行 |
| `GET /api/auth/status` | —— | 查询网页密码是否启用及当前会话是否有效 |
| `GET /api/server-info` | —— | 查询代理监听端口，供管理页面展示接入提示 |
| `POST /api/auth/login` | —— | 创建管理会话 |

## 流式合并维护规则

修改 `sse-parser.ts`、`sse-merger.ts`、`stream-accumulators/*` 或 `types.ts` 中的流式类型时，必须同步补充回归测试，且 `npm run test:sse` 与 `npm run build` 通过后才算完成。具体字段保留规则：

1. Anthropic `message_delta.usage` 是累计 usage，应整体合并并保留 `input_tokens`、`output_tokens`、`cache_creation_input_tokens`、`cache_read_input_tokens`、`service_tier`、`server_tool_use` 以及供应商扩展字段，不得只合并 `output_tokens`。
2. OpenAI-compatible 供应商可能返回官方类型之外的字段（例如 `reasoning_content`），合并器应保留有用扩展字段，避免过度收窄类型。
3. Anthropic 合并需要保留引用、thinking 签名和未知块：`citations`、`signature`、`redacted_thinking`、`_raw`、`_deltas`。
4. OpenAI Chat 合并需要兼容旧版函数调用和安全字段：`function_call`、`refusal`、`logprobs`、`prompt_filter_results`、`content_filter_results`。
5. Responses API 以完整 `response.output[]` snapshot 为唯一输出事实源，finalize 时派生 UI 便捷字段（`output_text`、`reasoning_text`、`tool_calls`、`usage`、`error`、`incomplete_details`）。lifecycle response 的所有非 `undefined` 顶层字段必须保留（包括 `null` 与扩展字段）；terminal `output` 为数组时是最终权威快照，为 `null` 或非法结构时不得清空已累计 item；done 状态按具体 index 维护，不使用 response 级全局布尔值。
6. `response.metadata` 等无 snapshot 语义的私有事件不污染合并响应，原始内容仅存于 raw SSE。
7. 面对第三方兼容流保留未知 response 字段与未知 output item，UI 以 Raw JSON 卡展示；未知事件不得用于 endpoint 推断。

## 运行方式与打包

开发模式：`npm start -- --upstream http://localhost:8000 --db-path ./data.db --host 0.0.0.0 --web-host 0.0.0.0 --web-port 3001`（同进程 tsx 加载 TS 源码，前端 HMR 由 vite-express 提供）。生产模式：`npm run build:all` 后执行 `node bin/sse-inspector.js`，或直接 `npx` GitHub Release tarball。`--db-path`、`--host`、`--web-host` 和 `--web-port` 为必填参数；其他 CLI 参数包括 `--upstream`、`--port`、`--web-password`、`--web-trust-proxy`、`--dev` 和 `-h/--help`。多上游分流规则与持久化默认上游经设置页维护，保存在数据库同目录的 `routing.json`。运行时要求 Node.js 22.15 或更高版本，zstd 编解码依赖该版本内置的 zlib 实现。

日志经 `LOG_FORMAT`（pretty / json，默认 pretty）与 `LOG_LEVEL`（默认 info）控制，非法值在启动阶段失败。打包以 GitHub Release tarball 分发（不发 npm）：push `v*` tag 触发 `.github/workflows/release.yml`，产物含 `bin/`、`dist/`、`frontend/dist/`；`better-sqlite3` 为原生模块，`npx` 时由 npm 下载预编译二进制，小众平台可能触发 node-gyp 编译。

## 文档同步规则

修改代码后，按下述情形判断是否同步更新本文档：

- 新增、删除或重命名关键目录、文件 → 更新「关键目录与文件职责」。
- 新增或修改内部 API、端口、服务、协议 → 更新「内部 API 一览」与相关章节。
- 修改 SSE 合并架构或 provider accumulator 职责 → 更新「流式合并维护规则」。
- 架构层面的数据流或生命周期变化 → 更新总体架构图与时序图。
- 行为约束类内容写入 `AGENTS.md`，不在本文重复。
