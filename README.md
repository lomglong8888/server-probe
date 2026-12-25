# Server Probe · 轻量服务器探针

一个用 Go 编写的极轻量服务器监控探针：**主从架构**（主控 + 节点 agent），采集 CPU / 内存 / 磁盘 / 网络 / 磁盘 IO / 温度 / 负载，提供 **Material 3 风格**的公开监控面板与管理员后台（白名单、周期流量统计）。

- 后端零第三方监控依赖：agent 直接解析 `/proc`、`/sys` 与 `statfs`
- 直接使用的外部模块：`modernc.org/sqlite`（纯 Go SQLite 驱动，无需 CGO）
- 前端无框架、无 CDN、无构建步骤，全部资源 `go:embed` 进二进制
- 产出两个静态二进制：`probe-master`（约 11 MB，含 SQLite 与前端）、`probe-agent`（约 6.7 MB）
- 支持通过 ntfy 频道发送掉线提醒（默认离线超过 20 分钟）

> 运行环境：agent 仅支持 Linux（依赖 `/proc`、`/sys`）；主控的目标平台还需受 SQLite 驱动支持。

---

## 目录

1. [架构与数据流](#1-架构与数据流)
2. [功能特性](#2-功能特性)
3. [目录结构](#3-目录结构)
4. [技术栈](#4-技术栈)
5. [快速开始](#5-快速开始)
6. [命令行参数](#6-命令行参数)
7. [数据模型（SQLite）](#7-数据模型sqlite)
8. [HTTP API](#8-http-api)
9. [认证与安全](#9-认证与安全)
10. [指标采集实现](#10-指标采集实现)
11. [周期流量统计](#11-周期流量统计)
12. [掉线提醒（ntfy）](#12-掉线提醒ntfy)
13. [黑白主题](#13-黑白主题)
14. [前端实现](#14-前端实现)
15. [构建与部署](#15-构建与部署)
16. [已验证行为](#16-已验证行为)
17. [已知限制与后续方向](#17-已知限制与后续方向)

---

## 1. 架构与数据流

采用 **agent 主动推送（push）** 模型：节点无需被主控反向连接，天然穿过 NAT / 防火墙。

```
┌──────────────┐   POST /api/report (X-Token: 节点密钥)   ┌─────────────────────────┐
│ probe-agent  │ ────────────────────────────────────▶  │      probe-master       │
│  (每台机器)   │         JSON Snapshot (5s 默认)          │  ┌───────────────────┐  │
│              │                                          │  │ 白名单校验        │  │
│ 读 /proc     │ ◀──── 204 / 401 / 403 ─────────────────  │  │ 实时快照与计数器  │  │
│ /sys、statfs │                                          │  │ SQLite 持久化     │  │
└──────────────┘                                          │  └───────────────────┘  │
                                                          │           │             │
┌──────────────┐   GET /api/state  (3s 轮询)               │           ▼             │
│   浏览器      │ ◀────────────────────────────────────── │  内嵌前端 (embed.FS)   │
│ 公开面板/后台 │   GET /api/history                       └─────────────────────────┘
└──────────────┘   /api/admin/*  (管理操作需会话)
```

主控按以下顺序处理一次上报。

1. 在 `servers` 白名单中查找节点 ID，校验节点密钥。
2. 按主控接收时间记录采样，根据最近一次有效的网卡计数计算增量，跨天时按自然日分摊。
3. 在同一个 SQLite 事务中更新节点快照、写入采样、按分钟批量归档旧数据，并把流量增量记入日表、月表和累计表。
4. 事务提交后更新内存快照并返回 `204`。写入失败时回滚并返回 `500`，下次上报仍从上次成功提交的计数开始计算。

主控重启时从 SQLite 恢复最新快照和计数基准。首页与详情页都按需查询 SQLite 中的历史数据。

---

## 2. 功能特性

**监控指标**

- CPU：总占用率、核心数、型号、1/5/15 分钟负载（不采集各核心占用率）
- 内存：总量 / 已用 / 可用、Swap 总量与已用
- 磁盘：容量与使用率、最多 8 个真实挂载点（过滤伪文件系统与 loop 设备）
- 磁盘 IO：累计读写字节与实时速率
- 网络：累计收发字节与实时速率（排除 `lo`）
- 其它：运行时长、CPU 温度（`thermal_zone`）、发行版 / 内核 / 架构

**主控**

- 白名单：只有后台登记过的节点 ID + 专属密钥才能上报
- 历史趋势固定保留最近 24 小时的原始采样，之前 29 天按小时保存均值。详情页支持 1h / 6h / 24h / 7d / 30d 查询。
- 周期流量包括今日、本月、累计的上下行字节，以及按自然日和自然月统计的明细
- 单管理员账号，使用 PBKDF2 存储密码哈希，会话保存在主控内存中
- 掉线提醒：节点离线超过阈值（默认 20 分钟）后向 ntfy 频道推送提醒，后台可配置服务地址、频道、令牌与阈值
- 主题：黑白主题，跟随访问者的系统明暗设置

**前端**

- Material 3 token 体系（颜色 / 排版 / 形状 / 动效），跟随系统深浅色
- 仪表盘：在线节点统计卡（含 30 分钟高负载提示）+ 每节点卡片（三环形指标、处理器/内存曲线、网络与磁盘速率、今日/本月流量）；点击卡片进入详情页
- 节点详情页：实时状态显示 Swap 已用量 / 总量，未配置时显示「Swap 未启用」。点击磁盘分区可在卡片内展开或收起列表。历史趋势可按时间范围查看处理器、内存、磁盘使用率、温度及网络速率。流量折线图按最近 30 天和最近 12 个月两个范围查询上下行流量。
- 后台支持按状态筛选节点、添加和删除服务器、修改显示名称、复制启动命令与密钥、修改密码

---

## 3. 目录结构

```
.
├── build.sh                     # 构建主控和 agent，优先使用工程内 Go
├── go.mod / go.sum
├── cmd/
│   ├── master/main.go           # 主控入口与命令行参数
│   └── agent/main.go            # 节点 agent 入口
├── internal/
│   ├── auth/password.go         # PBKDF2-SHA256 口令哈希与校验
│   ├── master/master.go         # 路由、白名单校验、会话、后台接口
│   ├── master/notify.go         # ntfy 掉线提醒配置、定时检查与推送
│   ├── model/model.go           # 主从共用数据结构（JSON 契约）
│   ├── proc/collector.go        # /proc、/sys、statfs 采集与速率计算
│   └── store/
│       ├── store.go             # SQLite 建表、快照、流量与后台数据
│       └── history.go           # 采样归档、清理与历史查询
├── web/                         # 内嵌前端资源（package web + embed.FS）
│   ├── embed.go favicon.svg
│   ├── index.html app.css app.js      # 公开监控面板（总览）
│   ├── node.html node.js              # 节点详情页（当前状态 + 历史趋势 + 每日和每月流量）
│   ├── admin.html admin.css admin.js  # 管理后台
│   └── chart.js                       # 共享图表绘制
├── buildenv/                    # 工程内 Go 工具链与模块缓存（构建用，不必提交）
├── dist/                        # 编译产物
└── data/                        # 默认数据目录（运行时生成 nodes.db）
```

---

## 4. 技术栈

| 层 | 选型 | 说明 |
|---|---|---|
| 语言 | Go 1.26+ | 单二进制、交叉编译、`embed` 静态资源 |
| HTTP | 标准库 `net/http` | 无 Web 框架，`ServeMux` 路由 |
| 存储 | SQLite（`modernc.org/sqlite`） | 纯 Go 实现，`CGO_ENABLED=0` 可用；WAL 模式 |
| 口令 | 标准库 `crypto/pbkdf2` | PBKDF2-HMAC-SHA256，12 万次迭代 |
| 采集 | 标准库 + `syscall.Statfs` | 直接读 `/proc`、`/sys`，无 gopsutil |
| 前端 | 原生 HTML/CSS/JS | 无框架、无 npm、无 CDN；M3 token 用 CSS 变量实现 |
| 图表 | Canvas 2D | 自绘折线 / 面积图，按 DPR 适配 |

外部模块树（均来自 `modernc.org/sqlite` 的传递依赖）：`modernc.org/libc`、`modernc.org/memory`、`modernc.org/mathutil`、`golang.org/x/sys` 等。

---

## 5. 快速开始

### 5.1 编译

在项目根目录运行以下命令。需要 Bash 和 Go 1.26.0 或更高版本。脚本优先使用 `buildenv/go/bin/go`，也可以直接使用系统 `PATH` 中的 Go。

```bash
./build.sh
# 产物：dist/probe-master、dist/probe-agent
```

构建时关闭 CGO，依赖和编译缓存放在 `buildenv/`。修改 `web/` 后需要重新编译并重启主控，浏览器才能加载新的内嵌资源。

> **旧版升级**　先[备份数据库](#155-备份)，再从启动脚本或 systemd 的 `ExecStart` 中移除已废止的 `-history` 和 `-retention`。继续传入这两个参数会导致启动失败。新版本首次启动会自动归档旧库中超过 24 小时的明细，只保留最近 30 天内的历史趋势。

### 5.2 启动主控

先在主控本机完成管理员初始化。

```bash
./dist/probe-master -listen 127.0.0.1:9100 -data data/nodes.db
```

在本机访问 `http://127.0.0.1:9100/admin`，按提示创建管理员。网页要求用户名至少 2 个字符，密码至少 6 个字符。也可在首次启动时通过 `-admin-user` 和 `-admin-pass` 初始化。已有账号不会被这两个参数覆盖。

远端节点无法直接访问主控的回环地址。可使用[反向代理](#154-反向代理建议)，或在可信内网将 `-listen` 改为主控的内网地址和端口后重启。

### 5.3 添加服务器并接入 agent

在后台添加服务器，填写节点 ID（1～64 个英文字母、数字、点、下划线或短横线）和显示名称。提交后可复制启动命令。下面以同一台机器上的节点 `web-01` 为例，请先替换密钥。

```bash
./dist/probe-agent -server http://127.0.0.1:9100 -token '替换为该节点密钥' -id web-01
```

- 远端节点请将 `-server` 换成可达的主控地址。后台生成的命令会使用当前页面的协议、主机和端口。通过 HTTPS 反代访问后台时，命令也会使用 HTTPS。若浏览器通过本机地址或隧道访问，请核对远端节点能否连接该地址。
- 默认统计除 `lo` 外的全部网卡。可追加 `-iface eth0,eth1` 限定网卡范围。
- 首次上报后可看到节点状态。首次上报只建立计数基准，后续有增量时才显示周期流量。

### 5.4 访问

| 地址 | 说明 |
|---|---|
| `/` | 公开监控面板（只读，无需登录） |
| `/node?id=web-01` | 节点详情、历史趋势、流量明细 |
| `/admin` | 管理后台（需登录） |

---

## 6. 命令行参数

### probe-master

| 参数 | 默认值 | 说明 |
|---|---|---|
| `-listen` | `0.0.0.0:9100` | HTTP 监听地址 |
| `-data` | `data/nodes.db` | SQLite 文件路径，可省略，显式传空会启动失败 |
| `-admin-user` | `admin` | 初始化管理员的用户名 |
| `-admin-pass` | 空 | 初始化管理员密码；为空则首次访问 `/admin` 网页设置 |
| `-session` | `12h` | 管理员会话有效期，非正值回退到 12 小时 |

### probe-agent

| 参数 | 默认值 | 说明 |
|---|---|---|
| `-server` | `http://127.0.0.1:9100` | 主控地址（自动拼接 `/api/report`） |
| `-token` | 空 | 成功上报需要该节点的专属密钥，缺失时主控拒绝上报 |
| `-id` | 主机名 | 节点 ID，需与后台登记一致 |
| `-interval` | `5s` | 每次上报结束后的等待时间，最短 1 秒 |
| `-iface` | 空 | 只统计指定网卡，多张用逗号分隔（如 `eth0,eth1`）；留空统计全部网卡（不含 `lo`） |
| `-insecure` | `false` | 忽略 TLS 证书校验（自签证书场景） |

---

## 7. 数据模型（SQLite）

开启 `journal_mode=WAL`、`synchronous=NORMAL`、`busy_timeout=5000`，连接池限制为单连接以串行化写入。运行中可能存在 `nodes.db-wal` 和 `nodes.db-shm`。建议使用 [SQLite 在线备份](#155-备份)。

```sql
-- 白名单
CREATE TABLE servers (
  id         TEXT PRIMARY KEY,   -- 节点 ID
  name       TEXT NOT NULL,      -- 显示名称
  key        TEXT NOT NULL UNIQUE,-- 节点专属密钥（32 位十六进制）
  created_at INTEGER NOT NULL    -- Unix 秒
);

-- 单管理员（CHECK 保证只有一行）
CREATE TABLE admin_user (
  id         INTEGER PRIMARY KEY CHECK (id = 1),
  username   TEXT NOT NULL,
  pass_hash  TEXT NOT NULL,      -- pbkdf2-sha256$迭代$盐$哈希
  updated_at INTEGER NOT NULL
);

-- 节点最新快照
CREATE TABLE nodes (
  id        TEXT PRIMARY KEY,
  snapshot  TEXT NOT NULL,       -- 完整 Snapshot 的 JSON
  last_seen INTEGER NOT NULL     -- Unix 秒
);

-- 历史采样（曲线用）
CREATE TABLE samples (
  node_id TEXT NOT NULL,
  ts      INTEGER NOT NULL,
  cpu     REAL NOT NULL,
  mem     REAL NOT NULL,
  disk    REAL NOT NULL,
  rx      REAL NOT NULL,         -- 字节/秒
  tx      REAL NOT NULL,
  temp    REAL NOT NULL DEFAULT 0
);
CREATE INDEX idx_samples_node_ts ON samples (node_id, ts DESC);

-- 历史小时汇总，hour 为小时起点的 Unix 秒
CREATE TABLE samples_hourly (
  node_id TEXT NOT NULL,
  hour INTEGER NOT NULL,
  n INTEGER NOT NULL,
  ts_sum INTEGER NOT NULL,
  cpu_sum REAL NOT NULL,
  mem_sum REAL NOT NULL,
  disk_sum REAL NOT NULL,
  rx_sum REAL NOT NULL,
  tx_sum REAL NOT NULL,
  temp_sum REAL NOT NULL,
  temp_n INTEGER NOT NULL,
  PRIMARY KEY (node_id, hour)
) WITHOUT ROWID;

-- 按天流量（保留最近 30 天）
CREATE TABLE traffic_daily (
  node_id TEXT NOT NULL,
  day     TEXT NOT NULL,         -- 本地时区 YYYY-MM-DD
  rx      INTEGER NOT NULL,      -- 当日下行字节
  tx      INTEGER NOT NULL,
  PRIMARY KEY (node_id, day)
);

-- 按月流量（保留最近 12 个月）
CREATE TABLE traffic_monthly (
  node_id TEXT NOT NULL,
  month   TEXT NOT NULL,         -- 本地时区 YYYY-MM
  rx      INTEGER NOT NULL,
  tx      INTEGER NOT NULL,
  PRIMARY KEY (node_id, month)
);

-- 累计流量（首次建立基准后开始记账，删除节点时清除）
CREATE TABLE traffic_total (
  node_id TEXT PRIMARY KEY,
  rx      INTEGER NOT NULL,
  tx      INTEGER NOT NULL
);

-- 键值配置（offline_notify 保存掉线提醒配置，offline_alerted 保存已提醒记录）
CREATE TABLE settings (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
```

**保留策略**

- `samples` 固定保留滚动 24 小时的原始采样。主控启动时处理旧数据，运行时每次上报都立即保存采样和流量。同一节点距上次归档满 60 秒后，在下一次上报事务中批量归档，因此明细可能短暂超过 24 小时。每分钟检查停止上报的节点。
- `samples_hourly` 按节点和小时保存各项指标的总和与样本数。汇总和删除明细在同一事务中完成，已完全超出最近 30 天的小时记录会被清理。温度只统计有效读数。查询按原始采样数加权，避免数据稀疏的小时权重过高。
- 升级时会利用数据库中仍存在的明细生成汇总。已删除的采样无法补回，小时均值也无法还原短时峰值。需要保留原始明细时，请在升级前备份数据库。
- `traffic_daily`：按日写入，保留最近 30 个自然日（含当天）。日表和月表在启动时全局清理，运行中仅在写入流量时清理该节点的旧记录。
- `traffic_monthly`：按月写入，从当月 1 日回推 11 个月，保留含当月在内的最近 12 个自然月。
- `traffic_total`：首次上报建立基准后记入的累计流量，不随日表和月表过期而清理；仅当后台删除服务器时一并删除。
- 旧版本升级：启动时自动从现有 `traffic_daily` 回填缺失的 `traffic_monthly` 与 `traffic_total` 记录（`INSERT OR IGNORE`，重复启动不会重复累计），随后再执行清理。
- 删除服务器：同一事务内删除 `servers` / `nodes` / `samples` / `samples_hourly` / `traffic_daily` / `traffic_monthly` / `traffic_total` 对应行。
- 每 5 秒采样一次时，每个节点约有 1.73 万条原始采样和约 700 条小时汇总。SQLite 会复用释放的页面，磁盘文件可能不会立即缩小。

---

## 8. HTTP API

业务接口通常返回 JSON 并设置 `Cache-Control: no-store`，错误格式为 `{"error":"说明"}`。状态码 `204` 表示没有响应体。`/api/health` 仅返回存活状态，不检查数据库。

### 8.1 公开接口（无需登录）

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/state` | 所有白名单节点的最新状态，含近 30 分钟的平均使用率 `avg30` |
| GET | `/api/node?id=<节点ID>` | 单个节点的最新状态，未注册返回 404。结构同上，但此接口未计算 `avg30`，其各字段为 0 |
| GET | `/api/history?id=<节点ID>` | 从 SQLite 读取该节点最近的原始采样，按时间升序返回，最多 720 个点 |
| GET | `/api/history?id=<节点ID>&range=<范围>` | 从 SQLite 查询指定范围的历史并降采样，`range` 支持 `1h`、`6h`、`24h`、`7d` 和 `30d`，以约 480 点为目标分组。非法范围返回 400 |
| GET | `/api/traffic?id=<节点ID>&days=<N>` | 按自然日查询，默认 14 天，查询窗口最多 366 天，通常只保留 30 天的记录。返回 `[{"day":"2026-12-18","rx":1024,"tx":512}]` |
| GET | `/api/traffic?id=<节点ID>&months=<N>` | 按自然月查询，`months` 优先于 `days`，无效值或超过 12 时按 12 个月查询。返回 `[{"month":"2026-12","rx":1024,"tx":512}]` |
| GET | `/api/health` | `{"ok":true}` |
| GET | `/` `/node` `/admin` … | 内嵌静态资源 |

`GET /api/state` 响应示例：

```json
{
  "now": 1781660000,
  "nodes": [
    {
      "id": "web-01",
      "name": "北京 · Web 01",
      "interval": 5,
      "host": { "name": "web-01", "os": "Fedora Linux 45", "kernel": "6.8.0", "arch": "amd64" },
      "cpu": { "model": "...", "cores": 16, "percent": 12.5, "load1": 0.5, "load5": 0.4, "load15": 0.3 },
      "mem": { "total": 32827000000, "used": 15000000000, "available": 17827000000,
               "swap_total": 8589934592, "swap_used": 0, "percent": 45.7 },
      "disk": { "total": 512000000000, "used": 66000000000, "percent": 12.9,
                "mounts": [{ "path": "/", "fs": "btrfs", "total": 512000000000,
                             "used": 66000000000, "percent": 12.9 }] },
      "net": { "rx_bytes": 123456789, "tx_bytes": 98765432, "rx_rate": 1024, "tx_rate": 512 },
      "io":  { "read_bytes": 111, "write_bytes": 222, "read_rate": 0, "write_rate": 4096 },
      "temp": 55, "temp_sensor": "acpitz", "uptime": 180000, "time": 1781660000,
      "traffic": { "rx_today": 684000000, "tx_today": 12000000,
                   "rx_month": 684000000, "tx_month": 12000000,
                   "rx_total": 9000000000, "tx_total": 300000000 },
      "avg30": { "cpu": 11.2, "mem": 45.3, "disk": 12.9 },
      "online": true,
      "last_seen": 1781660000
    }
  ]
}
```

主控用接收时间判断在线状态。距离上次上报不超过 `max(15 秒, 3 × 节点上报间隔)` 即为在线。尚未上报的节点返回 `last_seen: 0`。页面上的「已连接」表示浏览器能访问主控，节点本身仍可能离线。

`GET /api/history?id=web-01` 的单点响应示例

```json
[{"t":1781660000,"cpu":12.5,"mem":45.7,"disk":12.9,"rx":1024,"tx":512,"temp":55}]
```

- `t` 为 Unix 秒，`cpu`、`mem`、`disk` 为百分比，`rx`、`tx` 为字节/秒，`temp` 为摄氏度，0 表示无有效读数。
- 未注册节点返回 404，已注册但没有记录时返回 `[]`。无 `range` 时的 720 点只限制单次查询结果。
- 指定 `range` 时，响应头 `X-Server-Now` 给出主控当前 Unix 秒。主控合并原始采样与小时汇总，按时间分组。包含汇总的点会带有 `"hourly":true`，详情页提示「含小时均值」。

### 8.2 上报接口（agent 使用）

`POST /api/report`

- 请求头：`X-Token: <节点密钥>`（或 `Authorization: Bearer <节点密钥>`）
- 请求体：完整 `Snapshot`（`id` 必填，其余字段见上）
- 响应：`204` 已提交；`500` 数据库读取或写入失败；`400` 缺 ID / JSON 错误；`401` 密钥错误；`403` 节点未在后台注册；`405` 方法错误
- 请求体读取上限 1 MiB

### 8.3 管理接口

`me`、`setup`、`login` 允许未登录访问。其余接口要求有效的 `probe_sid` 会话 Cookie，否则返回 `401 {"error":"未登录或登录已过期"}`。

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/admin/me` | `{setup, authed, username}` |
| POST | `/api/admin/setup` | 首次初始化管理员 `{username,password}`，已初始化返回 409 |
| POST | `/api/admin/login` | `{username,password}`，凭据错误返回 401，锁定期间返回 429 |
| POST | `/api/admin/logout` | 注销当前会话，204 |
| POST | `/api/admin/password` | `{old,new}`，原密码错误 401 |
| GET | `/api/admin/servers` | 默认返回完整列表。后台使用 `?compact=1` 获取基本信息、密钥和在线状态，省略处理器、内存和流量，跳过流量查询 |
| POST | `/api/admin/servers` | 新增 `{id,name}`，返回含 `key` 的记录，冲突 409 |
| PATCH / PUT | `/api/admin/server` | 修改显示名称 `{id,name}`，ID 也可通过查询参数传入。名称为 1～64 个字符 |
| DELETE | `/api/admin/server?id=<节点ID>` | 删除服务器及其全部数据，204 |
| GET | `/api/admin/notify` | 读取掉线提醒配置 `{enabled,server,topic,token,minutes}` |
| POST / PUT | `/api/admin/notify` | 保存掉线提醒配置，字段校验失败返回 400，保存后立即生效并清空已提醒记录 |

初始化或登录成功后，主控返回用户名并设置会话 Cookie。

---

## 9. 认证与安全

**口令存储**（`internal/auth`）

- PBKDF2-HMAC-SHA256，120000 次迭代，16 字节随机盐，32 字节派生密钥
- 存储格式：`pbkdf2-sha256$120000$<base64盐>$<base64哈希>`（RawStdEncoding）
- 校验使用 `subtle.ConstantTimeCompare`，避免时序侧信道

**会话**

- 登录成功后生成 32 字节随机 ID，服务端保存在内存 Map（`session{user, exp}`）
- Cookie：`probe_sid`，`HttpOnly`、`SameSite=Lax`、`Path=/`、有效期 = `-session`
- 主控在验证会话时检查有效期，每分钟清理过期会话。修改密码后仅保留发起改密的会话，重启主控后所有会话失效。
- 当前 Cookie 未设置 `Secure`。主控没有对应的命令行开关。

**登录限流**

同一来源 IP 连续 5 次登录失败后锁定 1 分钟，锁定期间返回 `429`。登录成功或距上次失败满 10 分钟后清零。主控以直接连接的来源地址计数，经过同一反向代理的访客可能共用计数。

**上报鉴权**

- 双重校验：节点 ID 必须存在于 `servers` 表，密钥必须逐字节匹配（常量时间）
- 未注册节点返回 403，密钥错误返回 401，不回显期望值

**其它**

- 上报请求体读取上限为 1 MiB，管理接口的 JSON 请求体读取上限为 64 KiB
- 服务器 ID 有格式白名单校验
- 公开接口可读取主机名、系统、挂载点、历史指标与流量。节点通过 `/api/report` 写入数据，管理操作通过 `/api/admin/*` 完成

---

## 10. 指标采集实现

采集器 `internal/proc.Collector` 在 agent 启动时读取初始计数，等待 300 毫秒后进行首次采集和上报。速率使用相邻两次采样之间的实际时间差计算。

| 指标 | 数据来源 | 算法 |
|---|---|---|
| CPU 总体占用 | `/proc/stat` 的 `cpu` 行 | 只读取总体 `cpu` 行（不采集 `cpuN` 分核），`usage = 1 - Δidle/Δtotal`，其中 idle 含 `idle+iowait`；当前实现累加该行所有数值字段，包括 guest 和 guest_nice |
| 负载 | `/proc/loadavg` | 前三个字段直接取值 |
| 内存 / Swap | `/proc/meminfo` | `used = MemTotal - MemAvailable`，交换空间已用量为 `SwapTotal - SwapFree` |
| 磁盘容量 | `/proc/mounts` + `syscall.Statfs` | 过滤：仅保留 ext2/3/4、xfs、btrfs、zfs、f2fs、vfat、exfat、ntfs、ntfs3、fuseblk、hfsplus、apfs、jfs、reiserfs、ufs；排除 `/dev/loop*`；总量 < 16 MiB 视为伪分区丢弃；按路径去重；根分区排首位，最多 8 个。磁盘总览取首个有效挂载点 |
| 磁盘 IO | `/proc/diskstats` | 汇总设备名符合 `sd*`、`vd*`、`hd*`、`nvme数字n数字`、`mmcblk数字` 或 `md数字` 的整盘设备（排除分区与 loop/ram/dm/sr），`sectors_read/written × 512` |
| 网络 | `/proc/net/dev` | 跳过 `lo`，累加各接口的 rx/tx 字节；指定 `-iface eth0,eth1` 时只累加这些网卡 |
| 速率 | 上述累计值 | `rate = Δbytes / Δt`；计数器回退（重启）时返回 0 |
| 温度 | `/sys/class/thermal/thermal_zone*/temp`、`type` | 各读数除以 1000，取大于 0 且小于 150 °C 的最高温，同时记录该 zone 的传感器名称（`temp_sensor`） |
| 运行时长 | `/proc/uptime` | 第一个字段 |
| 系统信息 | `os.Hostname`、`/etc/os-release`、`/proc/sys/kernel/osrelease`、`/proc/cpuinfo` | 启动时读取一次 |

处理器、内存和磁盘使用率、温度及各项速率保留 1 位小数。

**agent 行为**

- agent 只在内存中保留计算速率所需的上次计数。仅重启 agent 进程时，系统网卡累计计数通常会延续
- 采集和上报串行执行，HTTP 请求超时为 10 秒。上报失败时相同错误只打印一次，恢复后打印「上报已恢复」。失败的采样不会排队重传
- 非 2xx 响应会把主控返回的错误信息拼进日志，便于排查白名单/密钥问题

---

## 11. 周期流量统计

**增量计算**（`master.add`）

- agent 上报的是网卡**累计**收发字节（`net.rx_bytes/tx_bytes`）
- 首次有效读数只建立基准，零值也是有效基准。后续按收发方向分别计算增量，某个计数回退时只跳过该方向本次增量。
- 新版 agent 用 `net.scope` 标记统计的网卡集合。检测到集合变化或主机运行时间回退时，主控重新建立基准，避免把旧累计值当作新增流量。
- 读数异常或指定网卡缺失时，agent 上报 `net.unavailable: true`。主控保留上次有效计数，用 `net.last_valid` 记录其时间。恢复后若网卡集合和计数连续，就从该基准补记。

- 按主控本地时区划分自然日。跨天时以两次接收时间之间每天所占的时长分摊增量。例如 23:00 到次日 01:00 新增 10 GB，两天各记 5 GB。跨月时按各天所属月份入账。这只能估算分布，不能还原实际流量发生时间。
- 主控重启后从 `nodes.snapshot` 恢复计数基准，包括有效的双零读数和缺测前的读数。计数连续且写入正常时，恢复后的首次上报会补记停机期间的增量。

**写入三张表（同一事务）**

```sql
-- 当日（保留 30 天）
INSERT INTO traffic_daily (node_id, day, rx, tx) VALUES (?, ?, ?, ?)
ON CONFLICT(node_id, day) DO UPDATE SET rx = rx + excluded.rx, tx = tx + excluded.tx;

-- 当月（保留 12 个月）
INSERT INTO traffic_monthly (node_id, month, rx, tx) VALUES (?, ?, ?, ?)
ON CONFLICT(node_id, month) DO UPDATE SET rx = rx + excluded.rx, tx = tx + excluded.tx;

-- 累计（永不清零）
INSERT INTO traffic_total (node_id, rx, tx) VALUES (?, ?, ?)
ON CONFLICT(node_id) DO UPDATE SET rx = rx + excluded.rx, tx = tx + excluded.tx;

-- 清理超期记录
DELETE FROM traffic_daily   WHERE node_id = ? AND day   < ?;  -- 30 天前
DELETE FROM traffic_monthly WHERE node_id = ? AND month < ?;  -- 12 个月前
```

每个有增量的自然日分别更新日表和月表，再将本次增量的合计写入累计表。没有流量记录的日期不会补零。

**查询**

主控按节点 ID 关联日表、月表和累计表，一次查询取得今日、本月和累计流量。首页查询所有注册节点，详情页仅查询指定节点。后台列表使用精简模式，不查询流量。累计值不随明细清理而减少。

---

## 12. 掉线提醒（ntfy）

主控每分钟检查一次白名单内的节点：节点最近一次上报距今严格超过「离线超过」阈值（默认 20 分钟）且尚未提醒过时，向 ntfy 频道推送一条消息。消息通过 ntfy 的 JSON 发布接口 `POST <服务地址>` 发送，正文包含节点名称、ID、已离线分钟数和最后上报时间（主控本地时间），优先级为 4（高），标签为 `warning`。

在管理后台「掉线提醒（ntfy）」面板或 `POST /api/admin/notify` 配置：

| 字段 | 说明 |
|---|---|
| `enabled` | 是否启用掉线提醒 |
| `server` | ntfy 服务地址，默认 `https://ntfy.sh`，自建服务填写自己的地址（可带路径前缀） |
| `topic` | 频道名，1～64 个字母、数字、下划线或短横线；启用时必填 |
| `token` | 访问令牌（可选），填写后以 `Authorization: Bearer <令牌>` 发送，用于受保护的频道 |
| `minutes` | 离线阈值，1～1440 分钟，默认 20 |

行为说明：

- 只提醒已上报过、且离线超过阈值的节点；从未上报的「待接入」节点不会提醒。
- 同一节点持续离线期间只提醒一次；恢复上报后再次离线会重新提醒。发送失败（网络错误或 ntfy 返回非 2xx）不标记已提醒，下一分钟重试。
- 配置保存在 `settings` 表的 `offline_notify` 键中，已提醒记录保存在 `offline_alerted` 键中（节点 ID 到已提醒时最后上报时间的映射），重启后继续生效，同一段离线不会重复提醒。
- 保存配置（含启用/停用、切换频道等）会清空已提醒记录，当前仍离线的节点将按新配置重新提醒。
- 所有节点共用同一频道和阈值，暂不支持按节点单独配置。

---

## 13. 黑白主题

首页、节点详情和管理后台自动跟随访问者的系统深浅色设置。旧的主题配置不再生效。

在线和离线状态点分别保留绿色和红色。图表中处理器和下行使用实线，内存和上行使用虚线。切换模式后，页面通过系统偏好变化事件重绘曲线。

---

## 14. 前端实现

**文件分工**

- `index.html` / `app.css` / `app.js`：公开面板
- `node.html` / `node.js` 负责节点详情、历史范围切换和流量图交互
- `chart.js` 由首页和详情页共享
- `admin.html` / `admin.css` / `admin.js` 负责管理后台

**Material 3 token**

`app.css` 使用 CSS 变量管理颜色、字号、圆角和动效，通过 `prefers-color-scheme` 适配系统深浅色。

**仪表盘**

- 布局网格 `repeat(auto-fill, minmax(360px, 1fr))`；≤860px 单列
- 第一格是「在线节点」统计卡（在线数 / 总数、负载告警）；宽屏时网格行高统一（`grid-auto-rows: 1fr`），与同行的服务器卡片**等宽等高**
- 负载告警按处理器、内存、磁盘分组，列出近 30 分钟平均使用率超过 85% 的节点和对应均值，告警节点总数按节点 ID 去重。未超限的指标显示最高均值和对应节点，告警过多时列表可独立滚动。
- 节点卡片：状态点、名称 + 节点 ID、系统信息、标签（运行时长 / 负载 / 温度 / 核心数 / 主机名 / 今日与本月流量）、三个同色 SVG 环形指标（圆周 `2πr`，用 `stroke-dashoffset` 过渡）、Canvas 曲线（直接复用详情页的 6 小时 处理器/内存图，共用 `chart.js` 渲染器）、网络与磁盘速率（不显示磁盘分区，分区仅在详情页展示）
- 浏览器缓存：JS、CSS 和图标链接带内容版本，资源更新后自动换用新地址。HTML 每次重新检查，实时接口不缓存。客户端支持 gzip 时，主控压缩较大的静态资源和至少 32 个点的历史响应。
- 慢请求处理：同一视图的上次轮询尚未完成时，跳过本轮重复请求。支持 `AbortSignal.timeout` 的浏览器中，状态请求限时 12 秒，历史和流量请求限时 30 秒。
- 数据刷新：`/api/state` 每 3s 轮询；`/api/history?range=6h` 每 15s 拉取并绘制首页曲线；DOM 按节点 ID 增量更新（不整体重建，避免闪烁与画布重置）
- 卡片跳转：整张服务器卡片（`role="link"`，支持键盘 Enter/空格）点击进入 `/node?id=<节点ID>`
- 节点详情页（`node.html` / `node.js`）：每 3s 轮询 `/api/node`，每 15s 拉当前范围历史，每 60s 拉每日和每月流量；时间范围按钮切换后取消旧查询并立即重查；历史趋势图按 DPR 绘制、带 Y 轴刻度与时间刻度，时间轴固定为所选完整范围，未统计到数据的时段置灰且断开曲线不补全，窗口缩放/主题切换时重绘
- 详情页在宽度达到 1024px 时将实时状态和历史趋势左右并排。每日和每月上下行流量折线图支持悬停、触摸和方向键查看各期数值，单期仅显示数据点，缺失日期或月份不连线。
- Canvas 按 `devicePixelRatio`（上限 2）缩放绘制；窗口缩放、主题变化时重绘

**后台**

- 登录 / 首次初始化 / 面板三态切换，会话失效（401）自动回到登录页
- 服务器列表每 5 秒刷新，可按在线、离线和待接入筛选。桌面端按列显示，窄屏下每个节点一张卡片。点击节点名称查看详情，点击密钥复制，铅笔图标可修改显示名称（`PATCH /api/admin/server`），删除需二次确认。
- 添加成功后弹窗给出完整 `probe-agent` 启动命令，可一键复制
- 「掉线提醒（ntfy）」面板：进入后台时读取现有配置，可设置是否启用、ntfy 服务地址、频道、访问令牌与离线阈值（1～1440 分钟）

页面使用 `aria-live` 提示状态变化，为键盘操作提供焦点样式，并响应 `prefers-reduced-motion` 偏好。

---

## 15. 构建与部署

### 15.1 工程内工具链

`build.sh` 将二进制写入 `dist/`，将缓存放在以下目录。

```
buildenv/go        可选的本地 Go 工具链
buildenv/cache     GOCACHE
buildenv/pkg       GOMODCACHE
buildenv/gopath    GOPATH
```

如果系统已有满足 `go.mod` 要求的 Go，可直接执行 `./build.sh`。也可将适合当前构建平台的 Go 发行包解压到 `buildenv/`，确认 `buildenv/go/bin/go version` 可用。首次构建需要下载尚未缓存的依赖。

### 15.2 交叉编译

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 ./build.sh
```

（`modernc.org/sqlite` 为纯 Go 实现，交叉编译无需 C 工具链。）

### 15.3 systemd 示例

将对应的二进制复制到 `/opt/probe/`。主控示例使用 `probe` 用户，请先确保该用户可以写入 `/opt/probe/data/`。示例中主控仅监听本机，由下一节的反向代理提供远程访问。请将 agent 示例中的域名、密钥和节点 ID 替换为实际值。

```ini
# /etc/systemd/system/probe-master.service
[Unit]
Description=Server Probe Master
After=network.target

[Service]
Type=simple
WorkingDirectory=/opt/probe
ExecStart=/opt/probe/probe-master -listen 127.0.0.1:9100 -data /opt/probe/data/nodes.db
Restart=always
RestartSec=3
User=probe

[Install]
WantedBy=multi-user.target
```

```ini
# /etc/systemd/system/probe-agent.service
[Unit]
Description=Server Probe Agent
After=network.target

[Service]
Type=simple
ExecStart=/opt/probe/probe-agent -server https://probe.example.com -token <节点密钥> -id <节点ID> -interval 5s
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
```

### 15.4 反向代理（建议）

主控本身只跑 HTTP。公网部署时建议由 Caddy/Nginx 终结 TLS：

```caddy
probe.example.com {
    reverse_proxy 127.0.0.1:9100
}
```

示例仅转发请求。对外开放前先完成管理员初始化，并按需限制管理页面和 `/api/admin/*` 的访问范围。

### 15.5 备份

```bash
mkdir -p backup
sqlite3 data/nodes.db ".backup 'backup/nodes-$(date +%F).db'"
```

以上命令使用默认数据路径。自定义 `-data` 时请替换为对应路径。备份包含管理员密码哈希和节点密钥，请妥善保管。

---

## 16. 已验证行为

在项目根目录运行自动化检查。指定项目包可避开 `buildenv/` 下的 Go 工具链和依赖源码。

```bash
export PATH="$PWD/buildenv/go/bin:$PATH" GOCACHE="$PWD/buildenv/cache" \
       GOMODCACHE="$PWD/buildenv/pkg" GOPATH="$PWD/buildenv/gopath"
go test -count=1 ./cmd/... ./internal/... ./web
go vet ./cmd/... ./internal/... ./web
```

| 测试文件 | 覆盖范围 |
|---|---|
| [history_test.go](internal/store/history_test.go) | 24 小时归档边界、升级与重复启动、加权均值、离线清理、删除节点、事务回滚、最近 720 点及顺序 |
| [traffic_split_test.go](internal/master/traffic_split_test.go) | 按自然日拆分、跨月、长间隔和拆分前后的收发总量 |
| [report_test.go](internal/master/report_test.go) | 写入失败回滚、重启恢复、缺测补记、网卡变化、状态响应锁释放 |
| [admin_test.go](internal/master/admin_test.go) | 登录计数、锁定与解除、修改密码后撤销其他会话、后台精简列表 |
| [notify_test.go](internal/master/notify_test.go) | 掉线阈值边界、单次离线只提醒一次、恢复后重新提醒、失败重试、配置变更重置、ntfy 请求格式、后台配置接口校验、配置与已提醒记录重启持久化 |
| [traffic_test.go](internal/store/traffic_test.go) | 月末保留与查询边界、白名单节点的近期均值 |
| [collector_test.go](internal/proc/collector_test.go) | 网卡筛选、缺失和无效计数、零流量、网卡顺序变化 |

自动化测试不覆盖浏览器交互。

## 17. 已知限制与后续方向

**部署与认证**

- agent 只支持 Linux。容器内的采集结果取决于可见的文件系统、网卡和挂载点。
- 目前支持单个管理员，无角色和操作审计。主控重启后需重新登录。登录失败计数和改密后的会话行为见[认证与安全](#9-认证与安全)。
- 后台复制功能使用 `navigator.clipboard`，通常需要 HTTPS 或 localhost。通过 HTTPS 部署时请核对复制命令中的主控地址。

**采样与流量**

- 主控停机期间不会产生历史采样，恢复后只能根据连续的网卡计数估算流量。超过 24 小时的历史仅保留小时汇总，无法还原短时峰值。
- 主机重启、网卡集合变化或计数重置时，两个有效基准之间的实际增量可能无法还原。旧版 agent 无法标记统计范围改变，建议先更新主控，再更新 agent。
- 旧版本已清理的采样和月流量记录无法通过升级恢复。

**后续方向**

- 支持更多告警方式（处理器/内存阈值、邮件、Webhook）、按节点单独配置通知、节点分组和批量导入。
- 掉线提醒依赖主控能访问 ntfy 服务；已提醒记录随配置一起保存在 SQLite 中，主控重启后不会对同一段离线重复提醒。

## 许可

本项目基于 [MIT License](LICENSE) 开源。
