# ARTEX 企业版（Enterprise Edition）

> 面向企业安全团队的多用户协作、权限隔离与分布式执行架构方案，基于单一 Go 代码库 + PostgreSQL 16 + 对象存储（S3/MinIO），同时兼容**单机一键私有化部署**与**多副本控制面 + 跨网段分布式 Worker 集群**。

---

## 一、企业版整体架构

```mermaid
flowchart LR
    U["企业员工 / 管理员 / 审计员"] -->|"HTTPS + OIDC SSO"| LB["反向代理 / 负载均衡"]
    LB --> API1["artex-api 节点 1\n(--mode=api)"]
    LB --> API2["artex-api 节点 2\n(--mode=api)"]

    API1 <-->|"LISTEN / NOTIFY\nEventBus & ControlEvent"| PG[("PostgreSQL 16\n业务库 · 队列 · 选主 · 按月分区")]
    API2 <-->|"LISTEN / NOTIFY\nEventBus & ControlEvent"| PG

    API1 <-->|"BlobStore"| S3[("S3 / MinIO\n原件 · 签发报告 · 流量正文 · 冷归档")]
    API2 <-->|"BlobStore"| S3

    W1["artex-worker\n(--worker-zone=default)"] <-->|"SKIP LOCKED 认领 & 心跳租约"| PG
    W2["artex-worker\n(--worker-zone=intranet)"] <-->|"SKIP LOCKED 认领 & 心跳租约"| PG
    W1 <-->|"直传产物与流量正文"| S3
    W2 <-->|"直传产物与流量正文"| S3
```

---

## 二、核心能力一览

### 1. 多用户身份、权限与合规闭环
* **标准企业 SSO（OIDC）**：支持 OIDC Discovery、JWKS 公钥缓存与自动轮换、PKCE S256 与标准声明强校验；登录事务持久化在 `ent_login_states`，支持多副本 API 回调。保留 `ARTEX_DEMO_IDP=1` 仅用于本地演示。
* **会话与传输加固**：`HttpOnly` + `SameSite=Lax` + HTTPS `Secure` Cookie；企业模式下禁用 `?token=` URL 传参；状态变更接口校验同源 `Origin/Referer`；`TouchSession` 采用 2 分钟写入节流，降低高频并发下的数据库写压力。
* **项目级隔离与职责分离**：按项目维护基础角色（负责人 / 成员 / 只读）与独立职责（审批 / 复核签发 / 审计）；报告版本签发强制回避原作者与来源贡献人。只读、领导和复核岗位使用脱敏发现与企业报告投影；原始探索图、执行日志和工具输入输出须具备员工证据权限。
* **脱敏与原件限时审批**：内置凭据脱敏规则（口令键值、PEM 私钥、JWT、云 AK/SK、Cookie/Authorization 头）；原始截图/流量默认受限，须经独立审批签发限时 `ent_original_grants`（含凭据原件须双授权），撤权、停用或归档时即时失效。
* **脱敏出站通知**：企业审批、加入请求、报告送审/退回/签发等事件统一经 `notify/` 出站投递，正文严格脱敏，不泄露自由文本理由或凭据。

### 2. 控制面无状态化与分布式执行池
* **跨节点事件总线（`EventBus`）**：抽象 `MemoryBus`（单机默认）与 `PGNotifyBus`（基于 PostgreSQL `LISTEN/NOTIFY`，支持多副本 API 跨节点 SSE 实时推送与 `ControlEvent` 下发）。
* **调度器分布式选主**：`Scheduler` 通过独立连接持有 PostgreSQL session 级 Advisory Lock，多副本部署时保证同一时刻仅 Leader 触发定时任务、租约回收与分区维护，故障自动接管。
* **分布式 `artex-worker` 节点池**：
  * 单一二进制通过 `--mode=all|api|worker` 切换角色。
  * 基于 `worker_nodes` 与 `execution_jobs`（`SELECT ... FOR UPDATE SKIP LOCKED`）实现无重复抢占、心跳续约（Lease）与超时自动重调度。
  * 支持 `--worker-zone` 网段标签路由（如 `default` / `dmz` / `intranet`），将不同网段的扫描任务精准调度至对应探针节点。

### 3. 对象存储、数据治理与并行编排
* **统一对象存储抽象（`storage.BlobStore` / `StreamBlobStore`）**：支持 `LocalFSStore`（单机默认，防路径穿越与符号链接逃逸）与 `S3Store`（兼容 MinIO / AWS S3 / OSS），解耦受限原件、签发报告、任务冷归档与流量正文。
* **大表按月声明式分区与冷归档**：支持对 `activity`、`ent_audit`、`llm_records` 自动预建按月分区，并将超期历史分区流式导出为 gzipped JSONL 存入 `BlobStore` 后安全清理（同步维护仪表盘日用量索引 `idx_act_result_created`）。
* **分布式流量索引**：`traffic/` 索引存储接口化，单机默认 SQLite（含后台异步 FTS 队列与 `(host, ts)` 复合索引），分布式模式自动切换为 PostgreSQL 元数据索引 + `BlobStore` 按 SHA-256 去重正文。
* **轻量级 Fan-out / Fan-in 批处理**：基于 `batch_jobs` / `batch_shards` 将大批量目标（如资产测绘 `asset_recon`、批量复测 `finding_retest`）去重切片派发给多个 Worker 并行执行，收尾自动归并去重结果。企业模式下创建与执行均校验项目和目标归属，执行时重验创建者当前资格；`finding_retest` 仍按已存处置状态派生 `passed`/`open` 判定。
* **项目级多租户配额**：支持为每个项目配置最大并发任务数（`max_concurrent_tasks`）及日/月 LLM Token 预算（`daily_token_limit` / `monthly_token_limit`），超限时拦截返回 `429` 并记录审计。

### 4. 安全加固、Agent 纵深防御与高级流量能力（BaaRai 融合特性）
* **纵深安全基线与子进程权限隔离**：
  * 启动后自动擦除环境变量中的数据库/OIDC/S3/LLM 凭据（Linux 支持 `SealProcessEnv` 清除内核环境块，同时保留 `--mode=worker` 节点配置）。
  * **Linux 执行器降权与隔离自检（`execpriv` + `isolation`）**：服务端以 root 运行时（如容器环境），Agent 启动的全部子进程（前后台 `Bash`、自定义命令/Python 工具、stdio MCP）统一降权至非特权 UID/GID（默认 `10001:10001`，设 `PR_SET_NO_NEW_PRIVS`）并重建最小化环境变量白名单，同时完整继承 `toolguard` 的 cgroup 内存/PIDs 与超时上限；内置文件工具基于 `os.Root` + 执行器身份严格限制在运行目录叶节点（`tasks/<id>/main`、`tasks/<id>/i<N>`、`sessions/<id>`）内，超大输出独立落盘至只读共享 `spill/`；启动前执行隔离自检探针，状态通过 `GET /api/version` 暴露。
  * 非企业单机模式首装校验一次性 `setup_token`；登录/改密按 IP 限流；全站两层安全响应头（不阻断 OIDC 跳转、SSE 与 `/mcp`）；归档自动跳过特殊设备文件并随包备份/恢复 `spill`；静态加密密钥 `secret.key` 独立存放于 `ARTEX_JWT_KEY_DIR`（与 `jwt.key` 同目录，远离可浏览数据目录）。
* **Agent 防注入、契约自进化（RSI）与证据可验证性**：
  * 非受信数据随机 Nonce 信封隔离；事实溯源标记（`source` / `origin`）；闭卷式审批裁判（与既有 `freeform` 及 Jev System One 共存）；`argv` 级精确命令拦截与危险前缀黑名单；任务专属测试凭据管理（`task_credentials`，口令经 `secret.key` 静态加密，前端详情页独立维护并通过工具按需读取）；`ask_operator` 人工协同提问与非目标来源域名告警标记。
  * 结构化 `set_goals` 目标提取契约（校验重试，仅在未配置 LLM 时回退原始描述）、提供商安全拒答识别（`providerstop`）与 `noa` 上下文预算前置拦截（`ErrNoaBudget` 免无效重试）；System One 辅助漏洞去重研判（`triage_profile_id` / `triage_min_confidence`，内网 SSRF 防护，支持 `force_register` 显式放行）；POE 证据原文逐字核验、报告证据强度质量建模（`report/quality` 过期提示、反证与置信依据、CSV 公式注入防护，并与人工 `remark` 和归并案件共存）；RSI 任务复盘经验注入（`lessons`）、能力缺口登记（`skill_gaps`）与任务完成结果量化（`task_outcome`）。
* **高级流量引擎与前端工作台**：支持 HAR 1.2 导入/导出（含截断/丢包统计提示）、WebSocket/SSE 流消息分页检视与二进制/Hex 载荷拉取（`StreamMessagesPanel`）、内联单包改包重放面板（`ReplayPanel`，支持一键叠加 `apply_rules` 在线验证改写规则与篡改脚本，与独立 Repeater 并存）、声明式流量改写规则（Rewrite Rules，敏感值静态加密）及受限 Go 沙箱篡改 Hook 全生命周期管理面板（`TamperHooksPanel`：匹配器构建、代码编辑、版本回滚、带 HMAC 脱敏轨迹的 Dry-run 试跑）；支持 Opt-in SOCKS5（TCP/UDP）与 Linux 透明 TCP 代理；附带 Chrome 抓包扩展（`extension/`）与可选容器级 DNS 出网白名单（`egress-guard/` + `docker-compose.egress.yml`）。
* **模型、可观测与运维扩展**：支持 7 种 LLM 协议共存（`openai`、`anthropic`、`openai-responses`、`gemini`、`jev`、`ollama`、`bedrock-gateway`）、任务级多 LLM 并发轮转（与运行中 Worker 并发热更新及 Worker 池并存）、`GET /api/ready` 就绪探针、全局公司视图切换、批量漏洞状态处置、资产范围通配符域名（`*.example.com`），以及可选的 Telegram 双向 Chat Bridge（企业模式下仅平台管理员可配置，与 `notify/enterprise.go` 脱敏通知彻底隔离）。

---

## 三、快速启动与部署方式

### 模式 1：单机本地演示（含演示身份源）
适合快速体验企业版完整权限与审批流程（沿用默认 `--mode=all`）：

```bash
export ARTEX_PG_DSN="postgres://artex:password@127.0.0.1:5432/artex?sslmode=disable"
export ARTEX_ENTERPRISE=1
export ARTEX_DEMO_IDP=1
export ARTEX_PUBLIC_ORIGIN="http://127.0.0.1:5173"

go run ./cmd/artex --mode=all --addr=:8787
```

### 模式 2：单机生产模式（接入真实 OIDC + S3/MinIO）
```bash
export ARTEX_PG_DSN="postgres://artex:password@pg.internal:5432/artex?sslmode=require"
export ARTEX_ENTERPRISE=1
export ARTEX_PUBLIC_ORIGIN="https://artex.corp.example"
export ARTEX_OIDC_ISSUER="https://idp.corp.example/realms/security"
export ARTEX_OIDC_CLIENT_ID="artex-enterprise"
export ARTEX_OIDC_CLIENT_SECRET="your-client-secret"

# 可选：接入 S3 / MinIO 对象存储（不配置则默认使用本地 restricted 目录）
export ARTEX_S3_ENDPOINT="https://minio.corp.example"
export ARTEX_S3_BUCKET="artex-prod"
export ARTEX_S3_REGION="us-east-1"
export ARTEX_S3_ACCESS_KEY="your-access-key"
export ARTEX_S3_SECRET_KEY="your-secret-key"

./artex --require-enterprise-oidc --mode=all --addr=:8787
```

#### 正式 OIDC 首装、员工目录核验与项目开通

在部署主机上使用与服务相同的数据库、`ARTEX_ENTERPRISE=1`、`ARTEX_OIDC_ISSUER` 和 `ARTEX_OIDC_CLIENT_ID`。请从身份提供方核对首位管理员的准确 subject，运行一次初始化命令。

```bash
./artex bootstrap-admin -subject "$ADMIN_OIDC_SUBJECT" -name "$ADMIN_DISPLAY_NAME"
```

首次 SSO 前，部署方可以更正写错的身份或姓名。将 `ARTEX_OIDC_ISSUER` 配置为目标 issuer，传入原绑定和目标 subject/实名（仅更正姓名时 `-replace-issuer` 与 `-replace-subject` 填当前预置值即可）。重复执行同一次更正只产生一条审计记录。管理员已成功登录、已停用或已撤权时，更正会失败。

```bash
./artex bootstrap-admin -replace-issuer "$OLD_ISSUER" -replace-subject "$OLD_SUBJECT" \
  -subject "$ADMIN_OIDC_SUBJECT" -name "$ADMIN_DISPLAY_NAME"
```

管理员使用预置身份完成 SSO 后，进入「平台管理」：
- **创建项目**：空库的第一个项目可填写管理员本人的姓名和 subject（单人即可跑通开通），也可指定其他已通过企业 SSO 登录的员工；第二个项目起须指定已完成 SSO 的非平台管理员作为负责人。
- **员工目录核验与在职管理**：普通员工首次完成企业 SSO 后会处于待核验状态（页面显示其准确 OIDC Subject）；平台管理员在「平台管理 → 企业目录核验与在职状态」核对并录入员工实名后，员工重新登录即可提交项目加入回执或由项目负责人直接添加；员工离职停用与恢复在职同样在此完成并全量记入审计（停用时自动触发受限原件撤权）。

#### 企业版 Docker 镜像与升级

使用仓库根目录的 `.env` 保存以下设置（或直接交互运行 `./install.sh` 自动引导填写），同时按上文配置 HTTPS `ARTEX_PUBLIC_ORIGIN`、OIDC 和 `POSTGRES_PASSWORD`。镜像仓库和 64 位十六进制摘要取自组织已验证的企业版 Release（`IMAGE_DIGEST.txt` 或 Release 说明中的 `sha256:` 后 64 位十六进制）。

```dotenv
ARTEX_ENTERPRISE=1
ARTEX_ENTERPRISE_REPOSITORY=<企业镜像仓库/镜像名>
ARTEX_ENTERPRISE_DIGEST=<企业镜像发布摘要>
```

默认入口直接读取 `docker-compose.yml`（如需显式运行社区单机版，须单独指定 `COMPOSE_FILE=docker-compose.community.yml` 或在 `./install.sh` 菜单显式选择第 3 项）。GHCR 配置与双文件叠加配置同样强制校验镜像摘要、入口参数与 HTTPS OIDC 配置。升级时运行 `./update.sh`：脚本会先通过规范化 JSON 校验 Compose 配置，并在重建容器前自动检测并从旧版容器可写层导出未挂载的 `/app/jwt.key`、`/app/secret.key` 与 `/app/restricted`（若存在且导出失败则中止重建，防止静态加密密钥与本地冷归档丢失）。容器内执行管理员初始化可用 `docker compose exec artex /app/artex bootstrap-admin -subject "$ADMIN_OIDC_SUBJECT" -name "$ADMIN_DISPLAY_NAME"`。发布验收时，使用管理员登录检查版本与提交号，并确认 `/api/enterprise/status` 返回 `enterprise=true`、`idp=oidc`。

### 模式 3：分布式多节点部署（多副本 API + 多网段 Worker）
所有节点共享同一套 PostgreSQL 16 与 S3/MinIO：

**1. 启动控制面节点（可部署 2+ 个副本挂在负载均衡后）**
```bash
export ARTEX_PG_DSN="postgres://artex:password@pg.internal:5432/artex?sslmode=require"
export ARTEX_ENTERPRISE=1
export ARTEX_EVENT_BUS=pg
export ARTEX_TRAFFIC_STORE=pg
export ARTEX_PUBLIC_ORIGIN="https://artex.corp.example"
export ARTEX_OIDC_ISSUER="https://idp.corp.example/realms/security"
export ARTEX_OIDC_CLIENT_ID="artex-enterprise"
export ARTEX_OIDC_CLIENT_SECRET="your-client-secret"
# 加上 ARTEX_S3_* 对象存储配置

./artex --mode=api --addr=:8787
```

**2. 启动默认网段执行节点（Worker）**
```bash
export ARTEX_PG_DSN="postgres://artex:password@pg.internal:5432/artex?sslmode=require"
export ARTEX_EVENT_BUS=pg
export ARTEX_TRAFFIC_STORE=pg
# 加上 ARTEX_S3_* 对象存储配置

./artex --mode=worker --worker-zone=default --worker-concurrency=4
```

**3. 启动内网隔离网段执行节点（Worker）**
```bash
./artex --mode=worker --worker-id=intranet-node-01 --worker-zone=intranet --worker-concurrency=4
```

---

## 四、CLI 参数与环境变量速查

### 命令行参数（`cmd/artex`）

| 参数 | 对应环境变量 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--mode` | `ARTEX_MODE` | `all` | 进程角色：`all`（单机一体）、`api`（控制面）、`worker`（执行节点） |
| `--addr` | — | `:8787` | HTTP API 监听地址（`worker` 模式下不监听） |
| `--data` | — | `./data` | 本地数据目录 |
| `--proxy` | — | `127.0.0.1:8788` | 流量录制代理监听地址（空字符串禁用） |
| `--worker-id` | `ARTEX_WORKER_ID` | `<hostname>-<rand>` | Worker 节点唯一标识 |
| `--worker-zone` | `ARTEX_WORKER_ZONE` | `default` | Worker 认领任务的网段标签 |
| `--worker-concurrency` | `ARTEX_WORKER_CONCURRENCY` | `4` | 单 Worker 最大并发作业数 |
| `--exec-uid` / `--exec-gid` | — | `10001` / `10001` | Linux root 启动时 Agent 子进程降权目标 UID/GID（`--exec-uid=-1` 显式关闭降权） |
| `--dev-insecure-no-isolation` | — | `false` | 仅限开发排障：允许 Linux root 在隔离自检失败时降级启动 |
| `--shared-browser` | `ARTEX_SHARED_BROWSER` | `false` | 启用宿主机共享 Chromium 实例与控制台 `/function/browser` 实时画面协同 |
| `--shared-browser-port` | — | `9222` | 共享浏览器 CDP 监听端口 |
| `--shared-browser-display` | `ARTEX_SHARED_BROWSER_DISPLAY` | 空（Headless） | 可选 Linux Xvfb `DISPLAY`（有头调试时指定） |
| `--rotate-secrets` | — | `false` | 使用新主密钥离线轮换数据库中全部 `secret.key` 静态加密列后安全退出 |
| `--export-egress-guard-scope` | — | `false` | 导出已审批任务范围域名列表（供 `egress-guard/export-scope.sh` 生成 CoreDNS 白名单）后退出 |

### 核心环境变量

| 环境变量 | 说明 |
| :--- | :--- |
| `ARTEX_PG_DSN` | PostgreSQL 16 连接串（必填） |
| `ARTEX_ENTERPRISE` | 设为 `1` 开启企业模式（关闭共享密码登录，启用项目级权限与 SSO） |
| `ARTEX_PUBLIC_ORIGIN` | 对外访问根地址（如 `https://artex.corp.example`），用于 OIDC 回调、Cookie `Secure` 与同源校验 |
| `ARTEX_OIDC_ISSUER` / `ARTEX_OIDC_CLIENT_ID` / `ARTEX_OIDC_CLIENT_SECRET` | 标准 OIDC 身份源配置 |
| `ARTEX_DEMO_IDP` | 设为 `1` 启用本机演示身份源（仅限本地测试） |
| `ARTEX_EVENT_BUS` | 事件总线后端：`memory`（单机默认）或 `pg`（`api`/`worker` 模式默认启用 PG `LISTEN/NOTIFY`） |
| `ARTEX_TRAFFIC_STORE` | 流量索引后端：`sqlite`（单机默认）或 `pg`（分布式模式默认启用 PG + `BlobStore`） |
| `ARTEX_S3_ENDPOINT` / `ARTEX_S3_BUCKET` / `ARTEX_S3_REGION` / `ARTEX_S3_ACCESS_KEY` / `ARTEX_S3_SECRET_KEY` | S3/MinIO 对象存储配置（全部配置时自动切换为 `S3Store`） |
| `ARTEX_PARTITION_RETENTION_DAYS` | 分区保留天数（默认 `0` 不自动清理；设置正整数后 Leader 定期将过期分区归档至 `BlobStore` 并删除） |

### 安全加固与 Opt-in 扩展环境变量（以下高影响开关均默认关闭）

| 环境变量 | 默认值 | 说明 |
| :--- | :--- | :--- |
| `ARTEX_BIND_ADDR` | `127.0.0.1` | Docker Compose 宿主机监听地址（远程访问需显式设为 `0.0.0.0`） |
| `ARTEX_JWT_KEY_DIR` | 进程基目录 | `jwt.key` 与静态加密密钥 `secret.key` 存放目录（与工作区 `data/` 隔离） |
| `ARTEX_SECRET_KEY` | 空 | 可选外部静态加密主密钥；为空时自动生成于 `ARTEX_JWT_KEY_DIR/secret.key` |
| `ARTEX_TRUSTED_PROXIES` | 空 | 逗号分隔可信反代 CIDR/IP，仅来自可信代理的 `X-Forwarded-Proto: https` 会下发 HSTS |
| `ARTEX_NOISE_PROFILE` | `off` | 目标噪音限速档位：`off` \| `quiet` \| `balanced` \| `aggressive`（可在设置页热切换） |
| `ARTEX_TARGET_USER_AGENT` | 空 | 在启用噪音档位时覆盖缺省目标请求 `User-Agent` |
| `ARTEX_TOOL_RAG` | 关闭 | 设为 `1` 启用按意图动态裁剪工具列表的 Tool RAG |
| `ARTEX_TASK_BUDGET_TOKENS` / `ARTEX_TASK_BUDGET_TURNS` | `0`（不限） | 任务级层级 Token / 轮次预算上限（与企业项目配额独立互补） |
| `ARTEX_INTENT_BUDGET_TOKENS` / `ARTEX_INTENT_BUDGET_TURNS` | `0`（不限） | 单意图层级 Token / 轮次预算上限 |
| `ARTEX_TAMPER_HOOKS_ENABLED` | 关闭 | 设为 `1` 启用受限 Go 沙箱流量篡改 Hook（`traffic/hookvm`） |
| `ARTEX_SOCKS5_ENABLED` / `ARTEX_SOCKS5_ADDR` | 关闭 / `127.0.0.1:1080` | 设为 `1` 启用回环 SOCKS5 入站代理与原始 TCP 流录制 |
| `ARTEX_SOCKS5_UDP_ENABLED` | 关闭 | 设为 `1` 启用 SOCKS5 `UDP ASSOCIATE` 与原始 UDP 录制 |
| `ARTEX_TRANSPARENT_TCP_ENABLED` / `ARTEX_TRANSPARENT_TCP_ADDR` | 关闭 / `127.0.0.1:1081` | Linux 专用，设为 `1` 启用透明 TCP 入站录制（需宿主机重定向规则） |
| `ARTEX_CONTEXT_TELEMETRY` | 关闭 | 设为 `1` 记录脱敏后的每轮 LLM 上下文大小遥测至 `llm_context` 表 |
| `ARTEX_CACHE_PREFIX` | 打开 | Worker System Prompt 静态/动态缓存前缀拆分。设为 `0` / `false` / `off` / `no` 恢复整段系统提示 |
| `ARTEX_WORKER_FULL_OVERVIEW` | 关闭 | 设为 `1` 时 Worker 启动恢复全量探索图；默认只下发当前意图相关的子图 |
| `ARTEX_SANDBOX` | `off` | 容器沙箱模式：`off`（默认）、`optional`、`required`（搭配 `docker-compose.sandbox.yml` 强制启用） |
| `ARTEX_RUNNER_URL` / `ARTEX_RUNNER_TOKEN` | 空 | `artex-runner` 守护进程地址与鉴权令牌（支持 Docker 与 Kubernetes Job 后端） |
| `ARTEX_TASK_DNS` | 空 | 容器沙箱自定义任务级 DNS 解析器地址 |
| `ARTEX_LLM_PRIVATE_ENDPOINTS` | 关闭 | 设为 `1` 才允许 LLM / 探针 / 被动同步自定义端点访问内网或回环地址（默认 SSRF 防护拦截） |
| `ARTEX_GHIDRA_URL` | 空 | 可选加固版 Ghidra 反编译侧车地址（见 `docker-compose.ghidra.yml` 与 `docs/ghidra.md`） |
| `VERTEX_PROJECT` / `VERTEX_LOCATION` / `GOOGLE_APPLICATION_CREDENTIALS` | 空 / `global` / 空 | Google Cloud Vertex AI（Claude & Gemini）配置与 ADC 凭据路径 |

### 升级与兼容注意事项
* **单机首装 vs 企业 SSO**：`ARTEX_ENTERPRISE=1` 时跳过一次性 `setup_token`；单机全新部署初始化 `/setup` 需从服务端标准错误输出读取 `Setup token`。
* **密钥迁移**：首次升级启动时若发现旧路径 `data/secret.key`，会自动迁移至 `ARTEX_JWT_KEY_DIR/secret.key` 并清理旧文件。
* **备份与换机恢复**：通用迁移包使用 v2 格式，记录主密钥指纹与对象存储依赖，并携带本地 `restricted` 文件及完整性清单；主密钥通过独立安全渠道迁移，不随下载包导出。上传及启动恢复前均核验源 `secret.key`（或同值 `ARTEX_SECRET_KEY`），不匹配时拒绝替换数据库。共享 S3 对象仍留在原对象库，目标须配置相同 endpoint、bucket 和 region。旧 v1 包因缺少依赖信息不再自动恢复，请保留原包和配套密钥，并从源实例重新导出 v2。企业模式继续使用既有备份入口权限，不因此开放通用迁移接口。
* **数据库幂等升级**：所有新增表、列与索引均通过 `db/schema.sql` 幂等追加；`llm_profiles_format_check` 同时保留全部 7 种模型格式，既有按月分区与企业表不受影响。

---

## 五、新增企业版与分布式核心 API

* **身份与企业工作台**：`/api/enterprise/login`、`/api/enterprise/callback`、`/api/enterprise/me`、`/api/enterprise/workbench`、`/api/enterprise/todos`
* **项目成员、加入与配额**：
  * `POST /api/enterprise/join`、`POST /api/enterprise/join/{id}/approve|reject`
  * `GET /api/enterprise/projects/{id}/members`、`POST /api/enterprise/projects/{id}/members`
  * `GET /api/enterprise/projects/{id}/quota`、`PUT /api/enterprise/projects/{id}/quota`（平台管理员）
* **报告签发与原件限时审批**：
  * `POST /api/enterprise/reports/{id}/versions/{vid}/submit|return|withdraw|issue`
  * `POST /api/enterprise/reports/{id}/original-requests`
  * `POST /api/enterprise/original-requests/{id}/approve|reject`
  * `GET /api/enterprise/originals/{id}`
* **分布式集群与批处理编排**：
  * `GET /api/workers`（平台管理员查看在线 Worker 节点及各 zone 队列状态）
  * `POST /api/batches`、`GET /api/batches/{id}`、`POST /api/batches/{id}/cancel`

---

## R3 与 RuoJi 全量融合特性

* **Planner 双账本与收敛门控**：假设与利用能力记在 `exploration_nodes.payload.subtype`（`hypothesis` / `capability`），支持任务发现预算（Discovery Gate）、运行中延长预算（`/extend`）与目标重定（`POST /api/tasks/{id}/retarget`，企业模式复用项目写权限校验），不新增表，也不改 `activity`、`ent_audit`、`llm_records` 的按月分区。
* **按主机变更租约**：`intercept` 的 mutation lease 只存在于当前进程。`--mode=worker` 的各节点不共享这把租约，避免跨进程互相等待。
* **共享浏览器（按项目 RBAC 隔离）**：默认关闭，需 `--shared-browser` 或 `ARTEX_SHARED_BROWSER=true`。企业模式下 `task-<N>` 作用域严格按任务所属项目校验读写权限（SSE 帧流实时重检作用域切换），非任务作用域（`operator`）仅平台管理员可查看与接管。
* **Chat Bridge 远程审批与任务指令**：配置与启用仅平台管理员可用，网络拨号与 `notify/enterprise.go` 彻底隔离。`share_text` 默认关闭；支持基于 `chat_bridge_approvals` 的 Telegram 内联按钮一次性原子远程放行/拒绝，以及 `/tasks`、`/status`、`/pause`、`/resume`、`/stop`、`/say` 任务协同指令。
* **只读任务复盘工具**：主 Agent 工具 `get_task_review` 支持只读分页审阅任务产出与轨迹，企业模式下缺省身份严格拒绝放行（Fail-closed），并在独立会话与任务对话后台轮次中透传操作者身份。
* **代理故障合并探测与自动恢复（RuoJi PR #159 / #65）**：结构化识别代理不可达错误，`singleflight` + 3s TTL 合并探测并设 60s 暂停冷却，代理暂停期间保持 MainAgent 对话可用；任务环境变量中的特殊字符口令脱敏更严密。
* **Claude 兼容层、安全拒答回退与英文输出同步（RuoJi PR #164 / #174 / #205）**：新增 `agent/claude_compat.go` 与 `llmrec.WireAdjuster`（不影响 `bedrock-gateway`），支持模型安全拒答自动降级备用模型；英文界面（`X-Artex-Locale: en`）创建任务或自动生成会话标题时自动同步英文输出，同时保持 Worker Prompt Cache 静态前缀不断裂。
* **单漏洞 Markdown 导出与全量分页（RuoJi PR #127 / #104）**：漏洞详情页支持一键导出含 Mermaid 溯源图、概览、流量证据与完整报告的 Markdown 文件；仪表盘、任务漏洞列表与缺失技能统计升级为无截断服务端分页并完整遵循企业项目隔离与证据脱敏。
* **S3 单遍流式分片上传与内嵌前端缓存优化**：`storage.S3Store` 在对象超过 16MiB 时单遍流式分片上传（不再双读临时文件），失败或取消自动 Abort 残留分片；`embedui` 静态资源对 `/_next/static/*` 下发长期 `immutable` 缓存、HTML 壳使用 `no-cache`，支持 `Accept-Encoding` 权重协商 gzip、`HEAD` 空包体与企业动态路由壳兜底。
* **前端历史导航与交互增强**：全站 Tab、会话选区、工作区目录与流量/命令/LLM 记录抽屉全面接入 URL 查询参数历史栈（前进/后退/刷新精确还原），新增自定义 OpenAI 兼容接口预设、服务资产 `httpHref` 协议白名单校验、Bash 退出码 `127` 诊断提示与 `Neon` 主题预设。

---

## R4 上游双源融合（RuoJi6 + BaaRai）

* **BaaRai 容器沙箱体系（Docker + Kubernetes 双后端，`sandbox/`）**：
  * 提供 `cmd/artex-runner`、`cmd/artex-egress-proxy` 与 `cmd/artex-exec-wrap` 三套独立组件及生产级编排 [docker-compose.sandbox.yml](file:///Users/sycpro/artex/docker-compose.sandbox.yml)（完整部署说明见 [docs/SANDBOX.md](file:///Users/sycpro/artex/docs/SANDBOX.md)）。
  * 支持 `--cap-drop=ALL`、只读根文件系统、`pids_limit` / CPU / 内存配额、任务级工作区挂载与受控出口代理；自定义命令/Python 工具、内置 WebFetch 重定向校验及漏洞复测（`finding_retest`）统一接入沙箱边界，优雅停机通过 `Engine.Wait` / `Server.Wait` 排空在途执行。
* **目标门禁态势、审批范围冻结与工作区防竞态加固**：
  * 新增已审批资产范围冻结标记（`approved_by_operator`）与按任务细粒度出网例外（`task_scope_egress`），配合 `--export-egress-guard-scope` 导出可信 DNS 白名单；新增 `GET /api/target-gate/posture` 与顶部态势告警横幅（企业模式下按当前租户可见项目严格过滤，未登录响应强制 `Cache-Control: no-store`）。
  * LLM 运行时连接、Vertex `token_uri` 与 FOFA 自定义端点全面接入拨号期 SSRF 守卫（拦截回环、内网、链路本地与云元数据地址）；任务文件浏览与归档打包全面采用 `os.Root` 防符号链接/TOCTOU 竞态，备份恢复防截断损坏，`secret.key` 支持 `--rotate-secrets` 离线全表轮换，私有运行目录统一收紧至 `0700`/`0600`。
* **引擎自愈、预算闭环与持久化意图结算**：
  * Planner 退避自愈状态机（`planner_progress`）持久化并在任务详情可视化；补齐对话/复测/重开预算记账闭环与启动恢复；进程中断遗留的 `running` 意图重启后先进入 `settling` 持久化结算总结再归档，避免半途探索上下文丢失；`enrich` HTTP 探针新增挑战页与纯 JS 风控壳识别。
* **多模型与企业实用工具链扩展**：
  * **Google Cloud Vertex AI**：新增第 8 种 LLM 格式 `vertex`（支持 Vertex Claude 与 Gemini，兼容 API Key 与 GCP ADC 服务账号鉴权）。
  * **MCP 漏洞详情与统一编号展示**：对外 `/mcp` 新增 `get_finding` 工具（企业模式下自动执行 `enterprise.Sanitize` 脱敏），全站 11 处漏洞标题统一呈现 `#id 名称`。
  * **FOFA 被动资产同步、Slack 通知、自建 SearXNG 搜索与可选 Ghidra 侧车**：新增 `/function/fofa` 被动测绘预览与导入、Slack Webhook 通知渠道、SearXNG 自建元搜索后端（[docker-compose.searxng.yml](file:///Users/sycpro/artex/docker-compose.searxng.yml) / [docs/searxng.md](file:///Users/sycpro/artex/docs/searxng.md)）以及可选加固版 Ghidra 反编译侧车（[docker-compose.ghidra.yml](file:///Users/sycpro/artex/docker-compose.ghidra.yml) / [docs/ghidra.md](file:///Users/sycpro/artex/docs/ghidra.md)）。
* **定时日历工作台、按任务/会话/计划代理池路由与 `@task` / `@schedule` 引用**：
  * `/function/schedules` 升级为日/周/月泳道/年/议程多视图交互式日历（支持拖拽调时、跨夜排期、服务器/北京/本地时钟基准切换），并开放 `list_task_schedules` / `create_task_schedule` / `update_task_schedule` / `delete_task_schedule` 对话工具。
  * 支持按任务、对话会话或计划任务独立绑定出口路由（继承全局 / 强制直连 / 代理池自动轮换 / 指定节点或自定义 URL），经 `traffic` 上下文标记在抓包开启与关闭两种路径下实时热生效（自动剥离内部 `Proxy-Authorization` 标记，绝不外泄至目标站点），并开放 `list_proxy_pool` / `set_task_proxy` 工具与 `@task`、`@schedule` 引用（企业模式下按项目权限严格过滤）。
  * 修复漏洞列表工具栏窄屏裁剪，并为漏洞复现请求/响应包查看器恢复独立滚动上限与大包截断“加载更多”分页。

---

## R5 上游双源续融合（RuoJi6 v0.3.33–v0.3.39 + BaaRai 近两周）

* **列表服务端分页（RuoJi #237）**：`GET /api/tasks` / `conversations` / `schedules` / `companies` 支持搜索、筛选、排序与分页；未传分页参数时保持兼容（任务等返回首页，公司列表仍可返回裸数组并带 `X-Total-Count`）。企业模式先按 `VisibleTaskIDs` 与项目过滤，再分页与按页聚合指标。
* **任务级临时目录隔离（RuoJi #239）**：每个任务使用私有 `tasks/<id>/.tmp`，经 `TMPDIR` / `TEMP` / `TMP` / `ARTEX_TMPDIR` 下发给 Bash、后台命令、自定义工具与 stdio MCP；沙箱 Worker 显式使用容器内 `/tmp`。本地文件工具继续锁在各自 run 目录的 `os.Root` 内，不跨意图互读。
* **失败循环守卫（BaaRai #1007）**：Worker 对同一工具、同一规范化输入、同一错误结果连续失败 3 次后以 `ErrFailLoopDetected` 取消运行，意图结算为暂停并发出 `OPERATOR INPUT REQUESTED`；预算收尾拒答不计入。与既有 poll-loop / constant-response 守卫并存。
* **沙箱出网与目标门禁加固（BaaRai）**：拨号期保留 hostname pin（含自定义 HTTP 工具自带代理）、NAT64 / Docker bridge never-list、`insert_assets` DNS 仅在 scope 批准后解析；argv deny 对 trap/alias/xargs/rcfile 等不透明命令 fail-closed；内置破坏性规则扩展等价拼写；`config.Redact` 覆盖无密码 userinfo / fragment / 畸形 URL；Worker 启用 `PYTHONNOUSERSITE`、独立 pycache 前缀，自定义 Python 工具加 `-P`。
* **2026 年度总结（RuoJi #229）**：`GET /api/reports/annual` / `POST /api/reports/annual/seen` 仅返回计数（无域名、IP、企业名、任务名、漏洞标题）。企业模式按当前用户 `VisibleTaskIDs`（及所选项目）聚合，已阅标记按用户隔离；控制台 8 屏翻页与本地分享卡。
* **离线证据校验（BaaRai #1009）**：新增 `cmd/artex-evidence-verify` 与 `evidence/exportverify`，对导出 md-zip 做报文/manifest/SHA-256 核验，并对未受信 ZIP/JSON 施加深嵌套与体积上限。
* **网络范围申报与 nmap 任务代理（BaaRai #815 / #1111 / #1067）**：`network_access` 可在不拨号的情况下申报主机；Worker 内 `cmd/artex-nmap` 经任务代理做 TCP connect，filtered-only 主机扫描按 inconclusive 入库。
* **任务出网可见性与范围批准横幅（BaaRai #1036 / #1028）**：`GET /api/tasks/{id}/egress` 返回强制白名单与近期代理判定（企业按可见任务过滤）；未批准范围并入既有目标门禁态势条，总览增加只读出网卡片。
* **任务容器内 stdio MCP（BaaRai #947）**：`ARTEX_SANDBOX=required` 时面板不再本地拉起 stdio MCP；Docker runner 可按 `ARTEX_MCP_PROFILES_FILE` 在任务网络启动 MCP 容器（流量走任务出口代理）。Kubernetes runner 暂不提供此路径。可选示例镜像见 `Dockerfile.mcp-rea`。
* **技能与 Helm**：新增 `skills/nuclei-scan`、`skills/gsc-sast`（公开镜像 digest 钉死）；新增 `deploy/helm/artex`（面板 / PostgreSQL / runner / 准入与 NetworkPolicy），企业 OIDC/S3 仅作可选 `panel.env` / `existingSecret` 键。`persistence.restricted` 为 `/app/restricted` 提供独立持久化挂载，配置 S3 时仍需保留该可写目录。
* **升级命令与登出**：设置页宿主机升级命令与企业 digest 钉死路径对齐（不引入 RuoJi `docker-socket-proxy` / TUN 网关栈）。企业 OIDC 仍走 `/api/enterprise/logout`；社区补充 `POST /api/auth/logout` 清 cookie（无服务端会话行，复制出的 JWT 仍有效至过期）。
* **明确未并入**：RuoJi 的 `docker-socket-proxy` + `artex-gateway` TUN/netstack 与现有 BaaRai runner 架构冲突；提供商 cache affinity（缺 `llmpolicy` 面）；上游设置页整页拆卡片（会盖掉企业专有项）；社区 IAM session 行整表替换（会冲 OIDC）。

---

## 六、测试验证

```bash
# 全量编译检查
go build ./...

# 无数据库依赖的核心单元测试
go test ./cmd/artex/... ./storage/... ./notify/... ./traffic/...

# 全量集成测试（需提供本地 PostgreSQL 16 测试实例）
ARTEX_PG_DSN="postgres://artex:password@127.0.0.1:5432/artex_test?sslmode=disable" go test ./...
```

### 双源融合回归

企业 PR 工作流使用独立的 PostgreSQL 16。数据库测试设置 `ARTEX_ENT_PG_DSN` 和 `ARTEX_PG_DSN` 指向一次性测试库，测试会清理该库中的测试数据。工作流执行 Go race 检查、正式 OIDC 和演示登录回归、原件撤权、归档失败重试、Compose 配置校验与前端类型检查。

归档前释放沙箱挂载的顺序参考 [BaaRai #1034](https://github.com/BaaRai/ARTEX/pull/1034)。企业版会在清理热数据前流式回读归档对象，校验大小和 SHA-256，远端对象存储因此增加一次读取。升级脚本更新后重新执行的处理参考 [RuoJi dd57f6b1](https://github.com/RuoJi6/ARTEX/commit/dd57f6b18a60b3831315a3395f51abc179706c7d)。
