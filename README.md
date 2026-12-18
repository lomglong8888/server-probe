# Server Probe · 轻量服务器探针

一个用 Go 编写的极轻量服务器监控探针：**主从架构**（主控 + 节点 agent），采集 CPU / 内存 / 磁盘 / 网络 / 磁盘 IO / 温度 / 负载，提供 **Material 3 风格**的公开监控面板与管理员后台（白名单、周期流量统计）。

- 后端零第三方监控依赖：agent 直接解析 `/proc`、`/sys` 与 `statfs`
- 唯一外部依赖：`modernc.org/sqlite`（纯 Go SQLite 驱动，无需 CGO）
- 前端无框架、无 CDN、无构建步骤，全部资源 `go:embed` 进二进制
- 产出两个静态二进制：`probe-master`（约 11 MB，含 SQLite 与前端）、`probe-agent`（约 6.7 MB）

> 运行环境：agent 仅支持 Linux（依赖 `/proc`、`/sys`）；主控可用 Go 支持的任意平台。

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
12. [黑白主题](#12-黑白主题)
13. [前端实现](#13-前端实现)
14. [构建与部署](#14-构建与部署)
15. [已验证行为](#15-已验证行为)
16. [已知限制与后续方向](#16-已知限制与后续方向)

---

## 1. 架构与数据流

采用 **agent 主动推送（push）** 模型：节点无需被主控反向连接，天然穿过 NAT / 防火墙。

```
┌──────────────┐   POST /api/report (X-Token: 节点密钥)   ┌─────────────────────────┐
│ probe-agent  │ ────────────────────────────────────▶  │      probe-master       │
│  (每台机器)   │         JSON Snapshot (5s 默认)          │  ┌───────────────────┐  │
│              │                                          │  │ 白名单校验        │  │
│ 读 /proc     │ ◀──── 204 / 401 / 403 ─────────────────  │  │ 内存状态 + 历史环 │  │
│ /sys/statfs  │                                          │  │ SQLite 持久化     │  │
└──────────────┘                                          │  └───────────────────┘  │
                                                          │           │             │
┌──────────────┐   GET /api/state  (3s 轮询)               │           ▼             │
│   浏览器      │ ◀────────────────────────────────────── │  内嵌前端 (embed.FS)   │
│ 公开面板/后台 │   GET /api/history                       └─────────────────────────┘
└──────────────┘   GET /api/admin/*  (Cookie 会话)
```

一次上报的主控处理链路：

1. 校验节点 ID 在 `servers` 白名单中，且密钥常量时间比对通过；
2. 更新内存中的节点快照、追加一个历史采样点（内存环形裁剪到 `-history` 上限）；
3. 计算网卡累计计数增量，按“天”累加进 `traffic_daily`；
4. 同一事务内 upsert `nodes`（最新快照 JSON）、插入 `samples`，并删除该节点超过 `-retention` 保留期的旧采样。

主控重启时从 SQLite 恢复节点快照、历史（最近 `-history` 点）与网卡计数基准，流量统计不会重复计数；详情页的历史记录直接从 SQLite 按时间范围查询。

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
- 持久化历史：`samples` 按时间保留（默认 7 天，`-retention` 可调），详情页按 1h / 6h / 24h / 7d / 30d 查询并在服务端降采样
- 周期流量：今日 / 本月 / 累计的上下行字节，以及按自然日的流量明细
- 单管理员账号，PBKDF2 口令、内存会话、登录失败限流
- 主题：黑白主题，跟随访问者的系统明暗设置

**前端**

- Material 3 token 体系（颜色 / 排版 / 形状 / 动效），跟随系统深浅色
- 仪表盘：在线节点统计卡（含 30 分钟高负载提示）+ 每节点卡片（三环形指标、处理器/内存曲线、网络与磁盘速率、今日/本月流量）；点击卡片进入详情页
- 节点详情页：当前状态全量展示（点击磁盘分区可在卡片内展开或收起列表）+ 历史记录曲线（处理器/内存、磁盘使用率、网络速率，可切换时间范围）+ 近 30 天每日流量与近 12 个月每月流量的上下行折线图
- 后台：添加/删除服务器、复制启动命令、查看密钥、修改密码

---

## 3. 目录结构

```
.
├── build.sh                     # 用工程内 buildenv 工具链编译（不写系统目录）
├── go.mod / go.sum
├── cmd/
│   ├── master/main.go           # 主控入口与命令行参数
│   └── agent/main.go            # 节点 agent 入口
├── internal/
│   ├── auth/password.go         # PBKDF2-SHA256 口令哈希与校验
│   ├── master/master.go         # 路由、白名单校验、会话、后台接口
│   ├── model/model.go           # 主从共用数据结构（JSON 契约）
│   ├── proc/collector.go        # /proc /sys /statfs 采集与速率计算
│   └── store/store.go           # SQLite：建表、节点/采样/流量/服务器/配置
├── web/                         # 内嵌前端资源（package web + embed.FS）
│   ├── embed.go
│   ├── index.html app.css app.js      # 公开监控面板（总览）
│   ├── node.html node.js              # 节点详情页（当前状态 + 历史记录 + 每日流量）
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

```bash
./build.sh
# 产物：dist/probe-master、dist/probe-agent
```

`build.sh` 会把 `PATH`、`GOCACHE`、`GOMODCACHE`、`GOPATH` 全部指向工程内的 `buildenv/`，`CGO_ENABLED=0`，并附加 `-trimpath -ldflags "-s -w"`。

### 5.2 启动主控

```bash
./dist/probe-master -listen 0.0.0.0:9100 -data data/nodes.db
```

首次启动后访问 `http://<主控IP>:9100/admin`，按页面提示创建管理员（至少 6 位密码）。
也可以启动时直接初始化（避免网页初始化）：

```bash
./dist/probe-master -data data/nodes.db -admin-user admin -admin-pass '你的密码'
```

> `-admin-pass` 仅在数据库中没有管理员时生效；已有账号不会被覆盖。

### 5.3 添加服务器并接入 agent

后台「添加服务器」填写**节点 ID**（`[A-Za-z0-9._-]`，≤64 字符）与显示名称，提交后会弹出可直接复制的命令：

```bash
./dist/probe-agent -server http://<主控IP>:9100 -token <后台生成的密钥> -id <节点ID>
```

如需只统计指定网卡，可手动在命令末尾追加 `-iface eth0,eth1`（不指定则统计全部网卡，跳过 `lo`）。

在目标服务器执行即可，约 3~5 秒后面板出现数据。密钥可随时在后台列表点击复制。

### 5.4 访问

| 地址 | 说明 |
|---|---|
| `http://IP:9100/` | 公开监控面板（只读，无需登录） |
| `http://IP:9100/admin` | 管理后台（需登录） |

---

## 6. 命令行参数

### probe-master

| 参数 | 默认值 | 说明 |
|---|---|---|
| `-listen` | `0.0.0.0:9100` | HTTP 监听地址 |
| `-data` | `data/nodes.db` | SQLite 数据文件（必填，传空会启动失败） |
| `-history` | `720` | 内存中每节点保留的历史点数（首页曲线） |
| `-retention` | `168h`（7 天） | 历史采样在 SQLite 中的保留时长（详情页历史） |
| `-admin-user` | `admin` | 初始化管理员的用户名 |
| `-admin-pass` | 空 | 初始化管理员密码；为空则首次访问 `/admin` 网页设置 |
| `-session` | `12h` | 管理员登录有效期 |

### probe-agent

| 参数 | 默认值 | 说明 |
|---|---|---|
| `-server` | `http://127.0.0.1:9100` | 主控地址（自动拼接 `/api/report`） |
| `-token` | 空 | 后台为该节点生成的专属密钥（必填） |
| `-id` | 主机名 | 节点 ID，需与后台登记一致 |
| `-interval` | `5s` | 采集与上报间隔（最小 1s） |
| `-iface` | 空 | 只统计指定网卡，多张用逗号分隔（如 `eth0,eth1`）；留空统计全部网卡（不含 `lo`） |
| `-insecure` | `false` | 忽略 TLS 证书校验（自签证书场景） |

---

## 7. 数据模型（SQLite）

开启 `journal_mode=WAL`、`synchronous=NORMAL`、`busy_timeout=5000`，连接池限制为单连接以串行化写入。运行时会额外产生 `nodes.db-wal`、`nodes.db-shm`，备份时需一并处理（或用 `sqlite3 nodes.db ".backup ..."`）。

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
  tx      REAL NOT NULL
);
CREATE INDEX idx_samples_node_ts ON samples (node_id, ts DESC);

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

-- 累计流量（自服务器添加以来，永不清零）
CREATE TABLE traffic_total (
  node_id TEXT PRIMARY KEY,
  rx      INTEGER NOT NULL,
  tx      INTEGER NOT NULL
);

-- 键值配置（保留旧配置）
CREATE TABLE settings (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
```

**保留策略**

- `samples`：主控启动时清理一次超过 `-retention` 的采样；每次上报写入后在事务内删除该节点 `ts < 当前时间 - retention` 的记录。内存中仍只保留最近 `-history`（默认 720）个点用于首页曲线，不随保留期膨胀。
- `traffic_daily`：每节点每天一行，保留最近 30 天（含当天），写入时和启动时清理更早的记录。
- `traffic_monthly`：每节点每月一行，保留最近 12 个月（含当月），写入时和启动时清理更早的记录。
- `traffic_total`：自服务器添加以来的累计流量，只增不减、永不清理；仅当后台删除服务器时一并删除。
- 旧版本升级：启动时自动从现有 `traffic_daily` 回填缺失的 `traffic_monthly` 与 `traffic_total` 记录（`INSERT OR IGNORE`，重复启动不会重复累计），随后再执行清理。
- 删除服务器：同一事务内删除 `servers` / `nodes` / `samples` / `traffic_daily` / `traffic_monthly` / `traffic_total` 对应行。
- 保留期默认 7 天、上报间隔 5s 时，单节点最多约 12 万条采样，SQLite 可轻松承载；调大 `-retention` 时相应增长。

---

## 8. HTTP API

所有响应均为 JSON，`Cache-Control: no-store`。错误响应格式：`{"error":"说明"}`。

### 8.1 公开接口（无需登录）

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/state` | 所有白名单节点的最新状态 |
| GET | `/api/node?id=<节点ID>` | 单个节点的最新状态（结构同 `/api/state` 中元素），未注册 404 |
| GET | `/api/history?id=<节点ID>` | 该节点内存中最近的历史采样点（首页曲线用） |
| GET | `/api/history?id=<节点ID>&range=<范围>` | 从 SQLite 查询指定范围的历史并降采样，`range` 支持 `1h`/`6h`/`24h`/`7d`/`30d`，最多返回约 480 点；非法范围 400 |
| GET | `/api/traffic?id=<节点ID>&days=<N>` | 按自然日的流量记录（默认 14 天，记录保留最近 30 天，`N` 超过 30 时最多只能查到 30 天内的数据），返回 `[{"day":"2026-12-18","rx":...,"tx":...}]` |
| GET | `/api/traffic?id=<节点ID>&months=<N>` | 按自然月汇总的流量记录（最多最近 12 个月，`N` 超过 12 按 12 处理；更早记录已清理），返回 `[{"month":"2026-12","rx":...,"tx":...}]` |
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
      "online": true,
      "last_seen": 1781660000
    }
  ]
}
```

`GET /api/history?id=web-01` 响应：`[{"t":1781660000,"cpu":12.5,"mem":45.7,"disk":12.9,"rx":1024,"tx":512}, …]`；节点已注册但尚无数据时返回 `[]`，未注册返回 404。带 `range` 参数时按桶取平均降采样（`GROUP BY ts / 桶宽`），例如 `1h` 在 5s 间隔下约 720 点会合并为约 480 点，`7d` / `30d` 查询也只需一次聚合。

### 8.2 上报接口（agent 使用）

`POST /api/report`

- 请求头：`X-Token: <节点密钥>`（或 `Authorization: Bearer <节点密钥>`）
- 请求体：完整 `Snapshot`（`id` 必填，其余字段见上）
- 响应：`204` 成功；`400` 缺 ID / JSON 错误；`401` 密钥错误；`403` 节点未在后台注册；`405` 方法错误
- 请求体上限 1 MB

### 8.3 管理接口（需 Cookie 会话）

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/admin/me` | `{setup, authed, username}` |
| POST | `/api/admin/setup` | 首次初始化管理员 `{username,password}`，已初始化返回 409 |
| POST | `/api/admin/login` | `{username,password}`，失败 401，限流时 429 |
| POST | `/api/admin/logout` | 注销当前会话，204 |
| POST | `/api/admin/password` | `{old,new}`，原密码错误 401 |
| GET | `/api/admin/servers` | 服务器列表（含在线状态、CPU、内存、流量、密钥） |
| POST | `/api/admin/servers` | 新增 `{id,name}`，返回含 `key` 的记录，冲突 409 |
| DELETE | `/api/admin/server?id=<节点ID>` | 删除服务器及其全部数据，204 |

未登录访问以上任意接口返回 `401 {"error":"未登录或登录已过期"}`。

---

## 9. 认证与安全

**口令存储**（`internal/auth`）

- PBKDF2-HMAC-SHA256，120000 次迭代，16 字节随机盐，32 字节派生密钥
- 存储格式：`pbkdf2-sha256$120000$<base64盐>$<base64哈希>`（RawStdEncoding）
- 校验使用 `subtle.ConstantTimeCompare`，避免时序侧信道

**会话**

- 登录成功后生成 32 字节随机 ID，服务端保存在内存 Map（`session{user, exp}`）
- Cookie：`probe_sid`，`HttpOnly`、`SameSite=Lax`、`Path=/`、有效期 = `-session`
- 过期会话在每次校验时清理；主控重启后所有会话失效
- 当前未设置 `Secure` 标记（默认 HTTP 部署）；公网部署建议前置 TLS 反代后再开启

**登录限流**

- 按客户端 IP 计数，5 次失败后锁定 1 分钟（返回 429），成功登录清零

**上报鉴权**

- 双重校验：节点 ID 必须存在于 `servers` 表，密钥必须逐字节匹配（常量时间）
- 未注册节点返回 403，密钥错误返回 401，不回显期望值

**其它**

- 请求体大小限制：上报 1 MB、管理接口 16 KB
- 服务器 ID 有格式白名单校验
- 面板公开只读；所有写操作只走 `/api/admin/*`

---

## 10. 指标采集实现

采集器 `internal/proc.Collector` 在 agent 启动时记录一次“基准计数器”，之后每 `-interval` 采集一次，用两次采样的差值算速率与利用率。启动时额外等待 300ms 作为首个基准，避免首帧全为 0。

| 指标 | 数据来源 | 算法 |
|---|---|---|
| CPU 总体占用 | `/proc/stat` 的 `cpu` 行 | 只读取总体 `cpu` 行（不采集 `cpuN` 分核），`usage = 1 - Δidle/Δtotal`，其中 idle 含 `idle+iowait`；前 8 个时间片字段求和 |
| 负载 | `/proc/loadavg` | 前三个字段直接取值 |
| 内存 / Swap | `/proc/meminfo` | `used = MemTotal - MemAvailable`；Swap 同理 |
| 磁盘容量 | `/proc/mounts` + `syscall.Statfs` | 过滤：仅保留 ext2/3/4、xfs、btrfs、zfs、f2fs、vfat、exfat、ntfs、ntfs3、fuseblk、hfsplus、apfs、jfs、reiserfs、ufs；排除 `/dev/loop*`；总量 < 16 MiB 视为伪分区丢弃；按路径去重；根分区排首位；最多 8 个 |
| 磁盘 IO | `/proc/diskstats` | 物理设备名正则 `^(sd[a-z]+|vd[a-z]+|hd[a-z]+|nvme\d+n\d+|mmcblk\d+|md\d+)$`（排除分区与 loop/ram/dm/sr），`sectors_read/written × 512` |
| 网络 | `/proc/net/dev` | 跳过 `lo`，累加各接口的 rx/tx 字节；指定 `-iface eth0,eth1` 时只累加这些网卡 |
| 速率 | 上述累计值 | `rate = Δbytes / Δt`；计数器回退（重启）时返回 0 |
| 温度 | `/sys/class/thermal/thermal_zone*/temp`、`type` | 取所有 zone 最大值 ÷ 1000，仅接受 0~150 之间；同时记录该 zone 的传感器名称（`temp_sensor`） |
| 运行时长 | `/proc/uptime` | 第一个字段 |
| 系统信息 | `os.Hostname`、`/etc/os-release`、`/proc/sys/kernel/osrelease`、`/proc/cpuinfo` | 启动时读取一次 |

数值统一通过 `round(v, digits)` 收敛精度（速率保留 1 位小数），减少上报体积。

**agent 行为**

- 无本地状态、无本地落盘，进程重启不影响主控侧的累计计数（用的是网卡总计数）
- 上报失败只记录日志（相同错误去重打印），恢复后打印“上报已恢复”，不阻塞采集循环
- 非 2xx 响应会把主控返回的错误信息拼进日志，便于排查白名单/密钥问题

---

## 11. 周期流量统计

**增量计算**（`master.add`）

- agent 上报的是网卡**累计**收发字节（`net.rx_bytes/tx_bytes`）
- 主控内存中为每个节点保存上一轮累计值（`prevRx/prevTx/hasPrev`）
- 每次上报：`delta = cur - prev`（仅当 `cur >= prev`），写入当天记录；`cur < prev` 说明机器重启计数器归零，跳过本次增量并重置基准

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

`day` 取主控本机时区的 `2006-01-02`，`month` 取 `day[:7]`，即按自然日 / 自然月切分；跨天后的第一笔增量记入新的一天。

**汇总**（`GET /api/state`、`/api/node` 与后台列表各查一次）

- 今日：`SELECT node_id, rx, tx FROM traffic_daily WHERE day = ?`
- 本月：`SELECT node_id, rx, tx FROM traffic_monthly WHERE month = ?`
- 累计：`SELECT node_id, rx, tx FROM traffic_total`

三份结果按节点 ID 合并为 `Traffic{rx_today, tx_today, rx_month, tx_month, rx_total, tx_total}`。累计值来自独立表，不随每日 / 每月清理而减少；本月来自月表，因此不会因每日记录只保留 30 天而在 31 天的月份丢数据。

**主控重启**：从 `nodes.snapshot` 里的最后一次累计计数恢复基准，因此不会漏算或重复；但主控停机期间产生的流量会在恢复后的第一次上报中一次性补记到当天。

---

## 12. 黑白主题

首页、节点详情和管理后台自动跟随访问者的系统深浅色设置。旧的主题配置不再生效。

在线和离线状态点分别保留绿色和红色。图表中处理器和下行使用实线，内存和上行使用虚线。切换模式后，页面通过系统偏好变化事件重绘曲线。

---

## 13. 前端实现

**文件分工**

- `index.html` / `app.css` / `app.js`：公开面板
- `admin.html` / `admin.css` / `admin.js`：管理后台

**Material 3 token**

`app.css` 的 `:root` 与 `@media (prefers-color-scheme: dark)` 定义了完整的 `--md-sys-color-*`（primary/on-primary/…/surface-container-lowest～highest/outline-variant/inverse-*）、`--md-sys-typescale-*`（display/headline/title/body/label × 大中小）、`--md-sys-shape-corner-*`（4/8/12/16/28/9999）与 `--md-sys-motion-*`（标准曲线 `cubic-bezier(0.2,0,0,1)` 及 200/350/500ms 时长）。组件全部使用 token，没有散落的硬编码颜色。

**仪表盘**

- 布局网格 `repeat(auto-fill, minmax(360px, 1fr))`；≤860px 单列
- 第一格是「在线节点」统计卡（在线数 / 总数、负载告警）；宽屏时网格行高统一（`grid-auto-rows: 1fr`），与同行的服务器卡片**等宽等高**
- 负载告警按处理器、内存、磁盘分组，列出近 30 分钟平均使用率超过 85% 的节点和对应均值，告警节点总数按节点 ID 去重。未超限的指标显示最高均值和对应节点，告警过多时列表可独立滚动。
- 节点卡片：状态点、名称 + 节点 ID、系统信息、标签（运行时长 / 负载 / 温度 / 核心数 / 主机名 / 今日与本月流量）、三个同色 SVG 环形指标（圆周 `2πr`，用 `stroke-dashoffset` 过渡）、Canvas 曲线（直接复用详情页的 6 小时 处理器/内存图，共用 `chart.js` 渲染器）、网络与磁盘速率（不显示磁盘分区，分区仅在详情页展示）
- 数据刷新：`/api/state` 每 3s 轮询；`/api/history?range=6h` 每 15s 拉取并绘制首页曲线；DOM 按节点 ID 增量更新（不整体重建，避免闪烁与画布重置）
- 卡片跳转：整张服务器卡片（`role="link"`，支持键盘 Enter/空格）点击进入 `/node?id=<节点ID>`
- 节点详情页（`node.html` / `node.js`）：每 3s 轮询 `/api/node`，每 15s 拉当前范围历史，每 60s 拉每日和每月流量；时间范围按钮切换后立即重查并丢弃过期响应；三张历史趋势图按 DPR 绘制、带 Y 轴刻度与时间刻度，时间轴固定为所选完整范围，未统计到数据的时段置灰且断开曲线不补全，窗口缩放/主题切换时重绘
- 详情页在宽度达到 1024px 时将实时状态和历史趋势左右并排。每日和每月上下行流量折线图支持悬停、触摸和方向键查看各期数值，单期仅显示数据点，缺失日期或月份不连线。
- Canvas 按 `devicePixelRatio`（上限 2）缩放绘制；窗口缩放、主题变化时重绘

**后台**

- 登录 / 首次初始化 / 面板三态切换，会话失效（401）自动回到登录页
- 服务器列表每 5 秒刷新，可按在线、离线和待接入筛选。桌面端按列显示，窄屏下每个节点一张卡片。点击节点名称查看详情，点击密钥复制，铅笔图标可修改显示名称（`PATCH /api/admin/server`），删除需二次确认。
- 添加成功后弹窗给出完整 `probe-agent` 启动命令，可一键复制

**无障碍与细节**：语义标签、`aria-live` 状态区、`focus-visible` 焦点环、`prefers-reduced-motion` 下禁用动效、按钮均有 aria-label。

---

## 14. 构建与部署

### 14.1 工程内工具链

所有编译产物与缓存都留在工程目录，不污染系统：

```
buildenv/go        Go 工具链（解压的官方发行包）
buildenv/cache     GOCACHE
buildenv/pkg       GOMODCACHE
buildenv/gopath    GOPATH
```

首次准备（示例）：

```bash
mkdir -p buildenv tmp
curl -L -o tmp/go.tar.gz https://mirrors.aliyun.com/golang/go1.27.5.linux-amd64.tar.gz
tar -C buildenv -xzf tmp/go.tar.gz
export PATH="$PWD/buildenv/go/bin:$PATH" GOCACHE="$PWD/buildenv/cache" \
       GOMODCACHE="$PWD/buildenv/pkg" GOPATH="$PWD/buildenv/gopath" \
       GOPROXY=https://goproxy.cn,direct
go mod download
```

之后直接 `./build.sh`。

### 14.2 交叉编译

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 ./build.sh
```

（`modernc.org/sqlite` 为纯 Go 实现，交叉编译无需 C 工具链。）

### 14.3 systemd 示例

```ini
# /etc/systemd/system/probe-master.service
[Unit]
Description=Server Probe Master
After=network.target

[Service]
Type=simple
WorkingDirectory=/opt/probe
ExecStart=/opt/probe/probe-master -listen 0.0.0.0:9100 -data /opt/probe/data/nodes.db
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
ExecStart=/opt/probe/probe-agent -server http://10.0.0.10:9100 -token <节点密钥> -id <节点ID> -interval 5s
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
```

### 14.4 反向代理（建议）

主控本身只跑 HTTP。公网部署时建议由 Caddy/Nginx 终结 TLS：

```caddy
probe.example.com {
    reverse_proxy 127.0.0.1:9100
}
```

启用 HTTPS 后，可再把会话 Cookie 的 `Secure` 标记打开（当前代码为 `Secure: false`）。

### 14.5 备份

```bash
sqlite3 data/nodes.db ".backup 'backup/nodes-$(date +%F).db'"
```

或停服后复制 `nodes.db`、`nodes.db-wal`、`nodes.db-shm` 三个文件。

---

## 15. 已验证行为

接口层（curl 实测）：

- 管理员初始化、登录、改密、退出；未登录访问后台接口 401
- 添加服务器返回 201 与 32 位密钥；重复 ID 409；非法 ID 400
- 未注册节点上报 403；密钥错误 401；正确 204
- 删除服务器 204，级联清空 `nodes`/`samples`/`traffic_daily`/`traffic_monthly`/`traffic_total`，随后该节点上报立即 403
- 重启主控后历史曲线、服务器列表、流量累计均保持
- `-history 5` 时采样表精确保持 5 行（写后裁剪）

浏览器（无头浏览器实测）：

- 公开面板、后台均无 JS 报错、无横向滚动
- 环形指标数字与 `%` 同行、曲线绘制正常、分区折叠正常
- 白名单名称显示为卡片标题、节点 ID 以标签展示
- 深浅模式均为黑白主题，在线绿点和离线红点清晰可见
- 在线节点统计卡与服务器卡片等宽等高（宽屏 760×595）

---

## 16. 已知限制与后续方向

**限制**

- agent 仅支持 Linux；容器内采集依赖宿主机 `/proc` 挂载可见（否则读不到真实数据）
- 单管理员账号，无多用户 / 角色 / 操作审计
- 会话保存在内存，主控重启后需重新登录
- 依赖 `navigator.clipboard` 的复制功能要求 HTTPS 或 localhost
- 主控停机期间跨天的流量会补记到恢复当天（因为只按“恢复时那一天”落库）
- 采样历史按时间保留（默认 7 天），超过保留期的分钟级曲线会被清理；更长期趋势看最近 30 天的每日流量与最近 12 个月的每月流量
- 主控停机期间没有写入采样点，历史曲线在停机区间会出现断档；每日流量也只按“恢复当天”补记

**可扩展方向**

- 告警：CPU/内存/磁盘阈值、离线通知（Webhook / 邮件）
- 小时级流量表 `traffic_hourly` 与 30 天柱状图
- 多用户与只读角色、API Token 访问
- 节点分组、标签与批量导入
- 主控侧指标聚合缓存（当前 `/api/state` 每次查一次流量汇总）

## 许可

本项目基于 [MIT License](LICENSE) 开源。
