# CodeQL 告警复核与安全边界

本次复核针对 2026-11-20 的 CodeQL 分析 `2214073439`，基线为 `v1.11.5` / `5bb77162a411f04660ec933601324cc72135ab50`。扫描成功与没有告警是两个不同结果；判断告警需要结合入口权限、实际值流和响应策略。表内“误报”只针对列出的实现与数据流，保护措施变化后需要重新审查。

## 逐项结论

| 告警 | 实际行为 | 处理 |
| --- | --- | --- |
| [#15：SSRF](https://github.com/chanhui800/Meridian/security/code-scanning/15) | 管理员通过“测试回源”或已保存站点诊断发起 HTTP(S) 请求。认证、同源检查有效，但原客户端允许访问云元数据等特殊地址，也会继承环境 HTTP 代理。 | 保留功能，加固诊断拨号与资源使用。拒绝元数据、链路本地、未指定与多播等特殊目标；验证解析地址后直接拨号，限制任意 URL 测试的并发与频率。正常内网回源继续可用。 |
| [#9：反射 XSS](https://github.com/chanhui800/Meridian/security/code-scanning/9) | 媒体清单中的 URL 经结构化重写后进入响应体。写出前强制 CSP 沙箱、`nosniff` 与 `DENY`，不接受上游宽松 CSP/管理 Cookie；资源响应拒绝 HTML、SVG、JavaScript 等活跃类型。 | 未复现可利用 XSS。保留原字节与响应隔离，用回归测试固定边界；不对媒体流做 HTML 转义。 |
| [#10：忽略证书校验](https://github.com/chanhui800/Meridian/security/code-scanning/10) | 只用于本机 `--healthcheck` 的固定 loopback 地址与端口标记，禁用跳转、不携带凭据。面板证书通常不包含 loopback 名称；业务回源不使用该客户端。 | 记录范围明确的本机健康检查例外，不更改正常业务 TLS 验证。 |
| [#16：SHA256 处理敏感数据](https://github.com/chanhui800/Meridian/security/code-scanning/16) | token/device/匿名标识生成保活计数的临时内存 map 键，不是登录密码存储。map 有容量和闲置过期限制，摘要不写入数据库。管理员密码实际使用 bcrypt。 | 不改成慢密码哈希，也不宣称摘要是匿名化保证。保留用途和数据生命周期说明。 |
| [#11](https://github.com/chanhui800/Meridian/security/code-scanning/11)、[#12：跳转检查](https://github.com/chanhui800/Meridian/security/code-scanning/12) | 路径只用于学习表和短时播放资格判断。SARIF 跨结构字段将其传播到输出大小和响应 Location，实际没有对应目标值流。 | 按误报复核；测试路径学习不修改请求或跳转的 Host/Scheme。 |
| [#13](https://github.com/chanhui800/Meridian/security/code-scanning/13)、[#14：跳转检查](https://github.com/chanhui800/Meridian/security/code-scanning/14) | 实际能力路由由固定 `/_meridian/d/` 和密封 token 构成；站点前缀只在已解析 URL 的 Path 中改写，有效入口前缀非空。 | 当前约束下未复现开放重定向，不为消提示改变路径语义。上游本身返回的外部 Location 按反代契约透传。 |
| [#7](https://github.com/chanhui800/Meridian/security/code-scanning/7)、[#8：Cookie Secure](https://github.com/chanhui800/Meridian/security/code-scanning/8) | Cookie 根据真实 TLS 或可信代理的 HTTPS 状态设置 `Secure`；始终启用 `HttpOnly` 与 `SameSite=Strict`。只有显式 HTTP 兼容部署不设置 Secure。 | HTTPS 部署的提示不是缺失保护；HTTP 部署存在明文会话风险，生产管理入口应使用 HTTPS。不为消提示破坏已有 HTTP 兼容模式。 |

## 诊断接口的权限范围

`/api/upstream-test` 仍需要有效管理员会话和严格同源 POST；已保存站点诊断也需要管理员认证。它们不会复制入站 Cookie、Bearer 或站点自定义凭据，即时测试也不返回原始上游响应体。HTTP 客户端正常验证证书，拒绝跨协议、主机或端口的跳转，并限制超时与响应读取。

访问正常 loopback、RFC1918 和 IPv6 ULA 回源属于管理员权限。特殊目标策略用于防止诊断误触云元数据等服务，不意味着所有内部服务都安全，或已限制拥有管理员权限的人配置业务反代。管理会话、服务器网络和容器出口仍应按实际部署保护。

任意 URL 测试每个 Controller 应用实例最多同时执行 4 个请求，允许 24 个请求的突发额度、每秒恢复 1 个额度；超过限制返回 `429` 与 `Retry-After`。普通线路逐个测试、站点列表延迟、节点调度和自动故障切换保持各自功能。审计日志只记录目标主机及结果，不记录 URL 查询、请求凭据或上游响应体。

## 审阅与发布

高风险结果应逐项处理：有效问题修代码；有明确安全边界的结果记录规则、指纹、边界文件与验证依据。不要仅加 `nosec`、按整条规则屏蔽，或把所有历史告警一次性关闭。

审阅记录必须随源码变化复核。若放宽 CSP、扩大可用响应类型、改变 capability 授权、放宽转发头信任、变更健康检查目标，或把临时身份键用于持久密码验证，不能继续沿用本次结论。

门禁只接受精确结果的原始 CodeQL 指纹，记录的保护实现与测试必须保持匹配，有效期最长 90 天。未审阅的严重或高危结果会阻止检查通过；中低风险仍保留在报告中。正式发布还需确认当前标签提交的主分支 CodeQL 已成功执行，并重新核对该提交的扫描结果。具体记录格式、单维护者更新方式和信任前提见[门禁政策](../.github/codeql-review-policy.md)。本文件中的复核不会自动关闭 GitHub 告警。

## 2026-11-21 实现变更复核

本轮修复重新核对了已有审阅记录涉及的实现。转发头的默认信任范围保持不变，新增的外部反代部署状态只用于判断 Host 入口是否可用；真实入口仍检查代理连接来源，诊断的目标地址、DNS、重定向和凭据限制继续生效。动态媒体传输遇到读取或写出错误时，在已发送响应头后终止响应，让播放器识别未完成的分片；响应的 CSP 沙箱、类型限制和会话 Cookie 隔离保持有效。

诊断安全、动态资源边界和真实 HTTP 分片回归分别验证这些约束，新增 `panel_ingress_configuration_test.go` 与 `proxy_response_reliability_test.go` 随审阅记录绑定。原有规则与 CodeQL 指纹保持不变，仅更新已复核实现、测试和本文的规范化哈希。这次源码复核不能代替新提交的 CodeQL 分析；后续正式发布仍需要该提交自己的成功扫描。

实际播放后的追加优化将动态连接池限制在单个运行站点，并按规范化目标、已验证 IP 集合、接口快照和策略代次隔离。每个请求继续检查目标与 DNS/IP，证书验证、禁环境代理、凭据和响应隔离继续生效；取消或未完整读取的连接不会复用。新增请求计时只使用程序自己的观察回调，动态上下文仍不接受外部 `Got1xxResponse`。已验证能力路由的后台路径分类仅在 capability 的密封、时效、站点与注册检查通过后生效。

`dynamic_transport_pool_test.go`、`request_diagnostics_test.go` 与独立真实 HTTP 101 回归检查了策略更新、DNS 重绑定、站点隔离、取消、响应头和双向传输。缓存诊断只记录固定原因和数值，不记录凭据、Cookie 或查询字符串。以上追加复核没有扩大原告警的例外范围；原规则、路径和精确指纹继续保持绑定。

逐次回源记录继续由程序自己的 transport 回调采集。配置回源保留 ReverseProxy 的信息响应处理，动态回源不继承调用者的 trace 或凭据；HTTP 101 的双向正文保持可读写。记录的目标只包含规范化的 HTTP(S) 协议、主机和端口，不包含路径、查询或 URL 用户信息。每条请求最多保留前七次与最后一次实际回源，并限制序列化大小；最后一次失败不会沿用前一次重定向的响应和连接信息。写入、展示及节点输入验证覆盖这些新增字段。`request_upstream_attempts_test.go` 使用真实重定向、动态回源、连接失败、连接池复用、103/101 和独立读写开关验证这些边界。

停止播放反馈只作用于已观察到成功播放的会话。请求的站点、媒体、会话、客户端凭据证明与已认证节点来源需要匹配；同批处理以最新成功播放的证明为准。客户端完整提交停止请求后可以显示未确认意图，只有实际源站返回 204 才记录成功停止和最终进度；拒绝、取消、乱序进度及重复上报分别处理。该功能不脱离客户端重放请求，也不新增明文播放令牌，观看历史响应不暴露内部会话证明。普通请求日志关闭时，节点的必要观看记录仍通过原有关键事件及 ACK 通路传送。

本轮性能优化将动态清单的同主机 DNS 结果限制在单次重写会话内复用。每个 URL 继续核对当前策略代次、接口自目标和完整地址集合，后续实际能力资源请求重新解析并固定允许的数字 IP。多地址拨号在原总期限内给后续已验证地址保留时间，不使用系统二次解析或放宽业务 TLS 校验。动态媒体的 MIME 限制、凭据过滤和 CSP 沙箱继续生效。

普通资源冷缓存改为有大小上限的临时文件流式填充；既有 Cookie、private/no-store、Vary、鉴权命名空间限制继续决定缓存资格。只有完整 EOF、长度与当前代次检查成功才发布，取消、截断、超限和磁盘错误不发布半对象。面板静态缓存仅适用于嵌入的 JS/CSS/SVG 精确内容指纹，不包含 API、账户、诊断或媒体响应；HTML 和旧资源 URL 继续禁止长期缓存。性能回归测试与原有安全边界测试共同覆盖这些变化，本次源码复核不代替新提交的 CodeQL 分析。

## v1.11.9 源码复核

2026-11-23 复核通用反代及节点接管实现后，原四条精确审查记录的理由仍适用于原告警数据流。管理员诊断继续经过认证、同源检查、独立速率与并发控制，以及已验证数字地址拨号；通用站点的诊断不会将缺失的固定回源当成有效测试目标。主控入口接管检查发生在观看正文捕获与回源之前，固定 loopback 健康检查的路径、无凭据、禁止重定向及 TLS 例外边界保持原样。账户保号的临时摘要和管理员 bcrypt 存储方式没有变更。

通用模式由管理员显式创建，HTTP(S) 目标在每次请求路径中指定；其允许访问承载主控或节点可连接的目标属于该模式的功能。它与管理员诊断、密封动态媒体能力路由是不同入口，不能套用原诊断或媒体能力告警记录接受新的数据流。新提交的 CodeQL 分析若产生新的指纹，需结合该入口单独复核。

原媒体能力路由仍保留强制 CSP 沙箱、类型限制和 Cookie 隔离。新增通用结构化响应读取器的大小、压缩比、解析额度与正文重放上限有回归覆盖；gzip 头初始化也被同一个读取期限包裹，避免上游只发响应头后占住解析额度。请求存在更短期限时使用该期限，早退时停止关闭器并保留原正文重放语义。`path_target_structured_body_timeout_test.go` 在修复前复现 gzip 头阻塞，修复后及竞态测试通过；相关媒体响应隔离、诊断、loopback 与保号回归也通过。

本次仅刷新原规则、路径和指纹对应实现与证据的规范化哈希，不增加宽泛例外，不降低发布门槛。正式发布仍要求最终主分支精确提交完成自身 CodeQL 分析并通过同一策略。

## 2026-11-25 发布前复核

本次检查了 `main.go`、`app_core.go`、`trusted_proxy.go`、`dynamic_rewrite_core.go` 和 `main_test.go` 的变化，并分别复核四条已有精确告警记录。没有改变原指纹、规则范围或安全例外。

- **#15 诊断 SSRF：** 新增的 `/api/agent/observed-address` 是独立的 Agent 上报路由，不调用管理员诊断 HTTP 客户端，也不接受客户端提交的地址值。路由由 `withAgentPreAuth` 验证 Bearer 凭据，处理器再要求已注册节点身份；请求只允许 POST，JSON 正文限制为 1 KiB，地址族只能是 `v4` 或 `v6`。地址来自 Controller 观察到的 socket 对端：直连请求使用对端 IP；可信代理请求仅接受单一、可解析的 `X-Real-IP`，启用外部代理模式时拒绝非 allowlist 对端，非可信链路带有转发头时不推测来源。入库前 `publicNodeAddressFamilies` / `nodeAddressIsGlobalUnicast` 排除私有、环回、链路本地、CGNAT、多播和未指定地址；节点更新仍在 token 哈希匹配的事务中执行。端点每节点有独立速率和并发上限，成功响应设 `Cache-Control: no-store`。Agent 按缺少的地址族分别经 `tcp4` / `tcp6` 探测 Controller，拨号不继承环境代理，TLS 校验保持开启，连接与响应头有短超时，重定向返回原响应且不会把 Bearer 凭据带到其他目标。原管理员诊断的认证、同源、DNS 固定拨号、特殊目标拒绝、限速和跳转边界未改变。
- **#9 媒体响应 XSS：** `dynamic_rewrite_core.go` 的变化只作用于通用反代的 `pathTargetMode` URL 路由生成。当 PlaybackInfo、HLS 或 DASH 引用切换 authority 时，地址使用 credentialless 路由；已有 credentialless 状态会继续传递到嵌套清单与资源。密封 capability 的响应服务、CSP 沙箱、活跃 MIME 类型拒绝和 Cookie 隔离逻辑没有变化。
- **#10 健康检查证书校验：** `app_core.go` 只增加 Agent 地址观察 limiter 的状态字段；`main_test.go` 的变更仅扩展 WebSocket 上报来源地址测试。`command_line.go` 中健康检查目标仍为固定 loopback 地址与持久化端口标记，路径固定，不携带凭据，TLS 例外仍只属于此客户端，重定向仍以 `http.ErrUseLastResponse` 终止。业务 HTTP 客户端的证书验证未放宽。
- **#16 临时身份摘要：** `main_test.go` 没有修改账号保号摘要逻辑。保号身份仍只用于有容量与过期限制的内存计数；管理员密码仍由 bcrypt 校验。测试变化仅验证 WebSocket 报告中的 Controller 观察来源地址能够被识别。

上述边界由对应的诊断、capability、healthcheck、账号保号、Agent 身份、代理来源、地址族及 WebSocket 测试覆盖。发布前 race 回归通过：诊断与 SSRF、防 XSS capability、loopback TLS healthcheck、保号、NAT 观察地址 admission/来源验证、Agent report fencing、WebSocket 与 Agent family probe。CodeQL 告警仍按原始指纹逐条记录；本次只刷新与这些实现、测试和本文直接相关的 `sha256-lf` 值，不关闭告警或扩大规则例外。

## 2026-11-29 通用反代目标范围收紧

通用反代不再允许匿名请求访问本机、私网或链路本地目标。回源地址和每次 DNS 解析均通过公网可路由策略校验；A/AAAA 结果含有不可路由地址时整次请求拒绝，并将实际连接固定到该次已验证的数字 IP。环境 HTTP(S) 代理不参与通用回源；媒体重定向、PlaybackInfo 与 HLS/DASH 改写后的后续请求，以及单独拨号的 WebSocket 隧道，都经过同一目标检查。通用入口可由访客调用，因此只应使用公开可访问的回源服务；确需访问内部服务时，使用面板中明确配置的固定回源。以上限制及绕过回归应与实现一同审查，不以解析阶段的单一主机名检查替代拨号时验证。

## 2026-12-02 地区策略与在线更新发布复核

复读主分支实际 CodeQL SARIF 的原始指纹与诊断请求数据流后，确认本次 `main.go` 的变化仅增加经 Agent 预认证的策略通知入口，以及管理员认证的策略状态入口；`app_core.go` 只增加策略通知 hub 和并发更新原子标记。原诊断入口仍需管理员认证，完整 DNS 答案检查、数字地址拨号、云元数据拒绝、环境代理隔离、重定向约束与独立限流均未放宽。`command_line.go` 的健康检查实现没有变化，仍只访问固定 loopback、受范围校验的端口和固定无凭据路径，禁止重定向；TLS 例外不影响业务客户端。

`request_diagnostics.go` 仅补充地区拒绝原因枚举，不改变密封媒体的响应头、正文或认证隔离。媒体响应与保号身份摘要的原审查结论保持不变。发布前重新执行诊断、上游测试、健康检查、主控入口与共享监听回归，全部通过。仅刷新上述变更文件和本文的规范化源码哈希；原规则、精确指纹、理由和过期时间保持不变，仍由新提交的 CodeQL 扫描及发布检查独立验证。

## 2026-12-04 HTTP/2 与协议日志复核

本次重新审查 `request_diagnostics.go` 的协议采集数据流：入站取实际请求版本，逐次回源在物理 RoundTrip 完成后读取响应版本，最终值来自末次尝试；不把请求头或任意上游字符串直接写入 HTML。协议只接受 `HTTP/1.0`、`HTTP/1.1`、`HTTP/2.0`，同时经过 JSON 清洗、上报字节预算及记录/显示字段过滤。未知协议不推断，未回源和最终失败不借用此前协议。

新增协议信息不改变 capability 的 URL 授权、数字地址拨号、动态连接池隔离、响应 MIME 白名单或浏览器安全响应头。媒体仍经过固定 CSP 沙箱、`nosniff` 和 `DENY`，正文按媒体契约传输；响应观察包装器仍只跟踪读取错误，不解释或放宽媒体内容。独立端口限连/TLS 顺序修复和 WebSocket 拒绝逻辑也不修改上述媒体边界。

复核关联测试包括 `TestCapabilityResourceCannotRelaxBrowserIsolation`、`TestDynamicCapabilityPreservesMediaTransferFailure`、固定地址拨号与结构化响应超时测试，以及 `request_protocol_test.go` 的固定枚举、旧数据、末次失败、持久化与独立读写过滤。精确绑定新增协议测试与当前诊断源码；其余原始规则、指纹、安全理由和到期时间保持原范围。更新绑定不代表已运行或通过当前提交的 GitHub CodeQL，合并与正式发布仍需对应提交的独立扫描。

## 2026-12-31 v1.11.27 源码复核

本次对 `v1.11.27` 涉及已有 CodeQL 审阅记录的实现进行了逐项复核，不扩大规则例外范围，并保持既有精确指纹：

- **#15 诊断 SSRF (`admin-diagnostic-egress`)**：`main.go` 仅在启动时写入规范化后的本机 `panel-health` 标记，不改变管理员诊断入口的认证、同源、DNS 全答案校验、数字地址固定拨号、云元数据拒绝与独立限流边界。
- **#9 动态媒体响应 XSS (`isolated-dynamic-media-response`)**：`dynamic_vod.go`、`dynamic_capability_issuer.go`、`dynamic_capability_service.go`、`dynamic_rewrite_core.go`、`dynamic_runtime_state.go` 与 `dynamic_authority.go` 新增静态 HLS VOD 播放列表随机活跃时钟与共享分片预算（含临近过期自动轮换新 ID），以及直连模式下对已知站点前缀/上游挂载路径的 307 识别。所有能力资源写出仍强制重建 CSP 沙箱、`nosniff`、`DENY`，拒绝活跃 MIME 类型且隔离会话 Cookie。
- **#10 本机健康检查 TLS 校验 (`fixed-loopback-healthcheck-tls`)**：`command_line.go` 在保留无凭据、禁重定向、固定 `/api/auth/check` 路径与独立业务 TLS 校验的前提下，支持当面板绑定到本机非回环接口并配置面板域名时，通过 `net.InterfaceAddrs()` 校验目标 IP 确属本机网卡后直连该数字 IP，仅将校验后的面板域名用于 HTTP `Host` 与 TLS `ServerName`（绝不对其发起 DNS 解析）。配套增加 `panel_health_target_test.go` 回归测试并绑定至审阅记录；原生安装器 `install.sh` 的更新助手同步收紧为严格 ASCII FQDN（字母开头 TLD）+ `--connect-to` 双重绑定。
