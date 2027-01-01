<p align="center"><img src="website/favicon.svg" width="96" height="96" alt="Meridian"></p>

# Meridian

[![CI](https://github.com/chanhui800/Meridian/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/chanhui800/Meridian/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/chanhui800/Meridian)](https://github.com/chanhui800/Meridian/releases/latest)
[![License](https://img.shields.io/github/license/chanhui800/Meridian)](LICENSE)
[![官网](https://img.shields.io/badge/官网-emby.fydivine.com-10a165)](https://emby.fydivine.com)

Meridian 是面向 Emby / Jellyfin 的轻量级多站点反向代理与边缘节点调度面板，同时支持在请求路径中动态指定目标的通用 HTTP(S) 反代。单个 Go 二进制集成入口管理、播放改写、物理网卡账单、请求日志、观看历史治理、ACME TLS、加密备份与可选 Linux Agent 调度。

当前正式版：[v1.11.29](https://github.com/chanhui800/Meridian/releases/tag/v1.11.29)（[发布说明](docs/releases/v1.11.29.md) · [在线 Wiki](https://emby.fydivine.com)）

快捷导航：[快速安装](#快速安装) · [核心功能](#核心功能) · [回源模式](#固定回源与通用反代) · [节点调度](#节点调度与-agent) · [环境变量](#常用环境变量) · [详细文档](docs/generic-proxy.md)

## 界面预览

以下截图使用演示数据展示主要界面布局。

| 仪表盘 | 站点管理 |
| --- | --- |
| ![仪表盘](docs/images/dashboard.png) | ![站点管理](docs/images/sites.png) |
| 节点调度 | 请求日志 |
| ![节点调度](docs/images/node-scheduling.png) | ![请求日志](docs/images/request-logs.png) |
| 观看历史 | 全局设置 |
| ![观看历史](docs/images/watch-history.png) | ![全局设置](docs/images/global-settings.png) |
| TLS 设置 | Telegram 日报 |
| ![TLS 设置](docs/images/tls-certificate.png) | ![Telegram 日报](docs/images/telegram-report.png) |

<details>
<summary>查看添加站点弹窗</summary>

![添加站点](docs/images/site-form.png)

</details>

## 核心功能

- **双模式反代与播放改写**：固定回源支持 1 主 7 备自动切换、独立端口 / 路径前缀 / 域名前缀三种入口及主视频流反代或 307 直连；通用反代允许客户端在路径中指定公网 HTTP(S) 目标，强制拒绝本机与私网地址。完整改写 PlaybackInfo、HLS/DASH、HTTP 重定向、字幕、图片与 WebSocket，客户端 UA 默认原样透传。
- **原生 HTTP/2 与逐跳协议日志**：HTTPS 入站与回源自动协商 `h2` / HTTP/1.1，WebSocket 保持 HTTP/1.1 升级；请求日志展示入站协议、末次回源协议、连接复用、TTFB、缓存状态与双源客户端 IP 归属地（`ip9.com.cn` + `ip-api.com`）。
- **仪表盘与双平面物理网卡账单**：2 秒实时 SSE 刷新 + 双层 Canvas 趋势图，支持「代理流量」与「整机网卡」双口径切换；主控本机与边缘节点并排展示物理网卡账单，支持 4 种 VPS 计费口径（双向 `RX+TX`、单向出站 `TX`、单向入站 `RX`、取大 `max`）、多网卡指定、商家已用量一键校准与 Meridian / 其他业务流量拆分。
- **站点卡片与精准媒体库统计**：站点卡片直接展示回源延迟（点击即测）与全局不去重媒体库数量（电影 / 剧集 / 总集数）；针对 `/Items/Counts` 返回全 `0` 或小占位假值的源站，自动通过 `/Users/{uid}/Items` 与 `/Users/{uid}/Views` 回退获取真实数量并回填给客户端。
- **节点调度与轻量边缘 Agent**：按站点启用全局自动择优或固定节点，支持 V4 / V6 / 双栈 DNS 自动发布与按族监听隔离、NAT 公网发现、Cloudflare 精确记录管理、热同步计费网卡与后台 SHA-256 自动升级。
- **观看历史治理与通知**：播放记录 / 账号统计（增量活跃观看时长）/ 跨节点实时封禁三标签页工作区，支持 TMDB 元数据补全、保号提醒与 Telegram 日报及额度预警（`host → node → site`）。
- **图标、TLS 与加密备份**：内置离歌 / Sakura / 良友媒体站点图标包与 422 家 VPS 服务商同源图标（点击头像快捷换图 + 本地上传）；内置 ACME DNS-01 自动签发续签、分块加密备份 `.mrbak`（含本地上传图标）与面板内一键在线更新。

## 快速安装

### Docker Compose（推荐）

```yaml
services:
  meridian:
    image: ghcr.io/chanhui800/meridian:latest
    container_name: meridian
    restart: unless-stopped
    network_mode: host
    volumes:
      - ./data:/app/data
      - /var/run/docker.sock:/var/run/docker.sock
    environment:
      PORT: "9090"
      DB_PATH: /app/data/meridian.db
      MERIDIAN_SELF_CONTAINER: "meridian"
```

```bash
mkdir -p data && docker compose up -d && docker compose logs -f meridian
```

首次启动日志会打印一次管理员初始化令牌，打开 `http://服务器地址:9090` 完成初始化。挂载 `docker.sock` 可在面板内一键在线更新，不需要时可移除该挂载；生产环境建议将 `latest` 固定为具体版本标签（如 `v1.11.29`）。

### Linux 原生安装

```bash
# 交互式管理菜单（安装 / 更新 / 改密 / 卸载）
curl -fsSL https://github.com/chanhui800/Meridian/releases/latest/download/install.sh | sudo bash

# 自动化安装 / 卸载（默认保留数据，加 --purge 删除数据目录）
curl -fsSL https://github.com/chanhui800/Meridian/releases/latest/download/install.sh | sudo bash -s -- install -y --no-domain
curl -fsSL https://github.com/chanhui800/Meridian/releases/latest/download/install.sh | sudo bash -s -- uninstall -y
```

原生安装默认数据库为 `/opt/meridian/meridian.db`，服务名为 `meridian`（`sudo systemctl status meridian`）。

## 固定回源与通用反代

| 能力 | 固定回源（默认） | 通用反代 |
| --- | --- | --- |
| 回源地址 | 面板配置 1 主 + 最多 7 备线路 | 请求路径指定完整公网 HTTP(S) URL |
| 入口方式 | 独立端口、路径前缀、域名前缀 | 独立端口、域名前缀 |
| 主视频流 | 反代或 307 直连（失败自动回退原线路） | 经站点反代（跨源不泄露凭据） |
| 观看历史 | 按固定站点记录 | 按来源服务器与挂载路径隔离 |
| 缓存 / 备用线路 / 保号 / 固定请求头 | 支持 | 不启用 |

通用反代客户端示例（完整指南见 [通用反代文档](docs/generic-proxy.md) 与 [HTTP/2 协议说明](docs/http2.md)）：

```text
服务器地址：https://gateway.example.com:9090
路径：http://api.example.com:8096/emby   （或 /_proxy/v1/http/api.example.com:8096/emby）
```

> 通用模式仅允许公网可路由目标，回环、私网、链路本地、CGNAT 及混杂私网解析均会被拒绝；内网媒体库请使用固定回源模式。

## 节点调度与 Agent

主控模式按站点启用：**未启用**（主控承载）、**跟随全局**（按健康、优先级与额度自动择优）或**固定节点**（不静默漂移）。详见 [节点调度指南](docs/node-scheduling.md) 与 [Agent 安装与卸载](docs/agent-installation.md)。

- **一键接入与自动跟随升级**：在面板“节点调度”创建节点并复制一次性安装命令到目标 Linux `amd64` / `arm64` 服务器执行；升级 Controller 后，在线 Agent 自动校验 SHA-256 并平滑跟随升级。
- **地址族按需监听**：`V4` 仅发布 `A` 并只监听 IPv4；`V6` 仅发布 `AAAA` 并启用 `V6ONLY`；`auto` 按公网地址单栈或双栈监听。Agent 正式接管后，Controller 对该站点的新请求返回 HTTP `421`（已播连接不受影响）。
- **独立边缘证书**：在「TLS 与域名」填写同注册域但不同的面板域名与节点泛域名（及 Cloudflare DNS API Token），新节点自动入队签发，也可手动执行：

```bash
docker exec meridian /app/meridian admin issue-edge-certificate
```

## 常用环境变量

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `PANEL_BIND_ADDR` / `PORT` | `0.0.0.0` / `9090` | 面板监听地址与端口 |
| `PANEL_DOMAIN` | 无 | 固定面板域名（防止与站点域名前缀冲突） |
| `DB_PATH` | `meridian.db` | SQLite 数据库路径 |
| `SETUP_TOKEN` | 自动生成 | 首次初始化令牌（手动指定须 ≥ 32 字节） |
| `JWT_SECRET` / `UPSTREAM_HEADER_KEY` / `DYNAMIC_ROUTE_KEY` | 自动生成 | 会话、固定请求头与动态路由签名密钥 |
| `TRUSTED_PROXY_CIDRS` | 回环 + RFC1918 + ULA | 可信前置代理网段（读取单值 `X-Real-IP` / `X-Forwarded-Proto`） |
| `PANEL_EXTERNAL_PROXY_ENABLED` | `false` | 外部反代承载 Host 入口时显式设为 `true` |
| `ASSET_CACHE_DIR` / `TLS_STATE_DIR` | 数据目录下 `asset-cache` / `tls` | 静态缓存与托管 TLS 状态目录（绝对路径） |
| `PANEL_TLS_CERT_FILE` / `_KEY_FILE`、`EDGE_TLS_*` | 托管证书 | 指定外部维护证书，备份恢复不覆盖 |
| `CLIENT_IP_REGION_ENDPOINT` / `CLIENT_COUNTRY_ENDPOINT` | 内置双源 / 地区源 | 自定义 IP 归属地与地区判定端点模板（含 `{ip}`） |
| `DNS_PROPAGATION_RESOLVERS` / `_TIMEOUT` | 系统默认 / `120s` | ACME DNS-01 传播检查服务器与超时 |
| `MERIDIAN_SELF_CONTAINER` | 自动探测 | Docker 在线更新容器名（建议设为 `meridian`） |

## 升级、备份与开发检查

- **版本与备份**：当前使用数据库 Schema `71`，跨 Schema 升级自动生成回滚快照与试用期验收标记；如需降级旧版程序，必须停止服务并恢复对应版本的 `.mrbak` 加密备份。完整变更见 [GitHub Releases](https://github.com/chanhui800/Meridian/releases) 与 `docs/releases/`。
- **仓库布局**：`cmd/meridian/`（Controller 与 Agent 主包及测试）、`web/`（面板静态资源）、`scripts/`（安装与入口脚本）、`tests/`（前端与安装器测试）、`docs/`（文档与发布记录）、`website/`（Cloudflare Pages 官网）。
- **基础检查**（最低 Go `1.26.12`）：

```bash
go mod verify && go test ./... && go vet ./...
find web/static/js -name '*.js' -print0 | xargs -0 -n1 node --check
node --test tests/*.test.js
bash -n install.sh scripts/agent-install.sh scripts/docker-entrypoint.sh
```

项目采用 [MIT 许可证](LICENSE)；安全漏洞请按 [SECURITY.md](SECURITY.md) 私下报告。
