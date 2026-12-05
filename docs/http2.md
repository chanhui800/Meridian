# HTTP/2 支持与协议日志

Meridian 的直接 HTTPS 入口同时支持 HTTP/2 和 HTTP/1.1，包括面板、共享域名站点、独立端口和 Edge Agent。客户端通过 TLS ALPN 协商，支持 h2 时使用 HTTP/2，旧客户端仍可使用 HTTP/1.1。明文 HTTP 不启用 h2c。

每条 HTTP/2 连接最多并发 250 个请求流（Go 标准库与 RFC 9113 推荐的高并发上限，防止单连接 Rapid Reset / 内存耗尽）；每个站点最多同时处理 8192 个请求，Agent 热更新前后的路由代次共享该站点限额，HTTP/1.1 与 HTTP/2 均适用。达到站点上限时，新请求会立即收到 HTTP 503，已有请求结束后容量自动恢复。面板、Agent 和站点独立端口的每台 HTTP 服务器最多接受 8192 条连接，同一服务器的 IPv4/IPv6 监听共用限额；连接名额在关闭后释放。TLS 握手/请求头超时仍为 10 秒，空闲连接超时仍为 120 秒，正在传输的媒体不设整段读写超时。

客户端到 Meridian、Meridian 到上游是两段独立连接。固定 HTTPS 回源、通用反代路径目标以及动态重定向 / 动态媒体能力连接池在访问 HTTPS 目标时均默认尝试 HTTP/2，上游不协商 h2 时自动降级为 HTTP/1.1；明文 HTTP 回源保持 HTTP/1.1。路径目标与动态回源仍对每次请求独立校验并约束目标地址与解析 IP。

## WebSocket

WebSocket 使用 HTTP/1.1 Upgrade 和双向隧道。Agent 的控制面 WebSocket 明确只协商 HTTP/1.1，即使面板同时支持 h2，心跳和上报也使用 H1 握手。

Meridian 不提供 RFC 8441 Extended CONNECT。客户端向普通反代请求的代理入口发送携带 WebSocket 握手字段的 HTTP/2 请求时，该入口返回 `400 Bad Request`，正文说明需要使用 HTTP/1.1。签名媒体能力 URL 按专用 GET/HEAD 资源契约处理，孤立的握手字段不会让它进入 WebSocket 升级路径。HTTP/2 禁止的 `Connection` / `Upgrade` 头或未协商的扩展可能在协议层被拒绝；不能保证这些请求都能进入应用或得到应用层错误，也不能保证所有客户端自动回退。

未携带握手字段的普通 GET 继续按正常 HTTP 请求处理，包括名为 `/embywebsocket` 的路径。不能仅根据路径名判断它是握手请求。

## 前置 Nginx

使用前置反向代理时，浏览器显示的协议是到该代理的协议。安装器管理的 Nginx HTTPS 配置按版本启用 HTTP/2；Nginx 到 Meridian 的回环连接继续使用 HTTP/1.1，以保留 WebSocket Upgrade 和 SSE 行为。自主管理的代理配置需要自行开启其 HTTPS 入口的 h2。

## 查看实际协议

打开“日志记录”，选择一条新请求的详情：

- “入站协议”是 Meridian 实际收到的 HTTP 版本；经过前置 Nginx/CDN 时可能是它们到 Meridian 的版本。
- “末次回源协议”来自最后一次真实上游响应。
- “回源过程”分别记录跳转、失败切换中每次响应的协议和连接复用情况。

这些值来自请求与响应，不从 URL 的 `https` 或默认开关推断。HTTP WebSocket 的原始握手也记录实际解析到的上游响应协议与状态；历史记录、旧 Agent、未实际回源的缓存命中或拒绝请求显示“未报告”。入站协议沿用资源类别字段的记录/显示设置，回源协议沿用后端信息设置。

新版 Agent 仅在 Controller 声明支持协议日志后发送这些字段。回滚到旧 Controller 且 WebSocket 不可用时，Agent 可以对旧版严格 HTTP 解码的拒绝进行一次兼容重试，保留事件 UID 与报告序号；原始待确认事件不被修改。正常升级仍应先更新 Controller。
