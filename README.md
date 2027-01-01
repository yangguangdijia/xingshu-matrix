<div align="center">

# 星枢 Matrix

面向企业私有化部署的研发运维平台

![version](https://img.shields.io/badge/version-v1.34.1-2f6bff)
![go](https://img.shields.io/badge/Go-1.23-00add8)
![kubernetes](https://img.shields.io/badge/Kubernetes-1.26%2B-326ce5)
![deploy](https://img.shields.io/badge/deploy-Kubernetes%20%7C%20Docker%20%7C%20Linux-0b1a33)

[产品概述](#产品概述) · [主要特点](#主要特点) · [功能](#功能) · [技术架构](#技术架构) · [部署指南](#部署指南) · [安全](#安全) · [文档](#文档)

</div>

---

## 产品概述

星枢 Matrix 是面向企业私有化场景的研发运维平台。它以多集群 Kubernetes 管理为底座，覆盖应用交付、可观测与告警、值班与故障、主机与堡垒机、中间件、研发协作、权限与审计。研发、运维、测试与安全团队使用同一套账号、资源模型和审批规则。

平台按「环境 → 集群 → 命名空间 → 应用」组织资源：环境决定权限范围与审批策略，集群提供算力，应用串联代码、构建、发布与运行态。所有写操作都经过 RBAC 校验、按环境审批并记录审计；页面数据直接读取集群、数据库与外部系统，不使用演示数据。

## 主要特点

- 交付链路在一个平台内：需求、迭代、缺陷，代码仓库、流水线、发布与回滚，监控告警、值班与故障复盘，数据互相关联。
- 两种集群接入方式：kubeconfig 直连，或在成员集群部署 Agent 主动连出到平台。Agent 方式不需要平台入站访问成员集群，适合 NAT、跨 VPC、跨机房和边缘集群，平台也不保存成员集群凭据。
- 生产变更走审批：按环境配置审批策略，生产环境的资源变更、发布、命令执行与高危删除需要审批，未配置策略时默认拒绝。写操作、终端会话与录像都有记录，可用于内控审计。
- 部署依赖少：管理面是一个 Go 服务加 PostgreSQL，可部署在 Kubernetes、Docker Compose 或 Linux 主机上；数据库迁移在启动时自动执行，支持多副本。
- 统一的新建表单：复杂对象使用分步向导，可切换到 YAML 编辑，也可以用自然语言让 AI 生成草稿，校验通过后再提交。界面为中文。
- AI 辅助运维：接入兼容 OpenAI 接口的大模型后，可用于告警诊断、日志分析、配置生成和自然语言转命令。AI 产出都是草稿，执行前要经过权限校验和人工确认，敏感字段不发送给模型。
- 外部集成：Prometheus、Alertmanager、Loki、Elasticsearch、Jaeger、Tempo、Jenkins、Argo CD、Helm 仓库、Harbor；通知支持钉钉、飞书、企业微信、邮件、Slack 和签名 Webhook；企业身份支持 OIDC 与 LDAP。

## 功能

| 领域 | 主要能力 |
| --- | --- |
| 多集群管理 | 直连与 Agent 两种接入；集群健康检查与总览；节点管理（封锁、驱逐、标签、污点、批量操作）；在 Linux 主机上一键安装 K3s 集群；Web kubectl 终端（变更命令走审批） |
| 工作负载 | Deployment、StatefulSet、DaemonSet、Job、CronJob、Pod 与自定义资源；分步创建向导；扩缩容、重启、版本回滚；HPA 与定时伸缩；ConfigMap 与 Secret |
| 网络与存储 | Service、Ingress、NetworkPolicy、网关路由；PV、PVC、StorageClass、卷快照与恢复；证书管理 |
| 项目与配额 | 命名空间项目化管理，ResourceQuota 与 LimitRange；系统命名空间保护，删除需输入名称确认 |
| 组件中心 | 自动发现集群已安装组件；按目录预检并在线安装；Helm 仓库、Chart 目录与 Release 查看 |
| 应用交付 | 从代码仓库创建应用（自动识别语言与构建方式）；凭证管理；流水线可视化与 YAML 双向编排；Kaniko 无特权构建与编译缓存；发布单、审批与回滚；对接 Jenkins、Argo CD |
| 可观测 | 指标、日志、链路数据源统一接入；集群与工作负载监控面板；告警规则与告警事件；告警定位到资源 |
| 通知中心 | 钉钉、飞书、企业微信、邮件、Slack、Webhook；消息模板与订阅规则；按级别、环境、事件类型路由；发送记录与失败重发；外发地址白名单 |
| 值班与故障 | 分层轮值排班与代班；故障声明后自动指派值班人；认领、处理记录、升级与解决全程时间线；SLO 与错误预算 |
| 主机与自动化 | 主机 Agent 执行命令与分发文件；Ansible 剧本与自动化工作流 |
| 堡垒机 | 资产树（环境 → 资产组）、托管账号与授权；SSH Web 终端与文件传输（SFTP，带传输审计）；数据库资产与 Web SQL 控制台；命令过滤、命令审批与访问审批；会话录像回放（可归档到 S3 兼容存储）、在线旁观与强制断开；非交互执行接口（AI / MCP 调用需在平台内确认）；数据脱敏；账号改密计划。RDP / VNC 图形会话暂未开放 |
| 中间件 | Kafka、RabbitMQ、RocketMQ、MySQL、PostgreSQL、Redis 的接入、概览与控制台 |
| 研发中心 | 工作台、需求全流程（评审 → 开发 → 测试 → 验收）、迭代与看板、缺陷、测试用例、代码仓库、统计报表、AI 辅助开发 |
| 权限与审计 | 用户、角色、部门与用户组；OIDC 单点登录与 LDAP；按环境限定数据范围；审批流；会话管理；完整审计日志 |
| 平台设置 | 平台名称与品牌、系统邮件与自助找回密码、密码与登录安全策略、AI 模型管理 |

## 技术架构

```mermaid
flowchart LR
  user["浏览器 / API 客户端"] --> server

  subgraph control["管理面"]
    server["matrix-server<br/>集群 · 交付 · 可观测 · 堡垒机 · 研发 · 审批 · 审计 · AI"]
    pg[("PostgreSQL")]
    redis[("Redis（可选）")]
    obj[("MinIO / NFS（录像、制品）")]
    server --- pg
    server --- redis
    server --- obj
  end

  server -- "kubeconfig / client-go" --> c1["成员集群 A（直连）"]
  agent["matrix-cluster-agent"] -- "WebSocket 反向隧道（主动连出）" --> server
  agent --> api["成员集群 B<br/>kube-apiserver"]
  hostagent["matrix-agent（主机）"] -- "WebSocket" --> server
  server -- "SSH / SFTP / 数据库协议" --> assets["堡垒机资产"]
```

| 组件 | 说明 |
| --- | --- |
| matrix-server | 平台服务，Go 实现，按领域划分为集群、CI/CD、可观测、堡垒机、主机、中间件、自动化、研发中心等模块；模块间只通过核心接口交互，凭据互不可见 |
| PostgreSQL | 元数据、权限、审计与后台任务队列；各模块独立维护版本化迁移，启动时自动执行并加锁 |
| matrix-cluster-agent | 部署在成员集群中，主动连出并通过多路复用隧道代理 kube-apiserver 访问，支持 exec、日志跟随与 watch |
| matrix-agent | 部署在 Linux 主机上，负责心跳、主机信息上报、命令执行与文件分发 |
| 多副本 | 平台可水平扩展；集群隧道归属登记在数据库中，副本间通过 HMAC 签名的内部转发访问；后台任务通过数据库锁保证只执行一次 |

## 部署指南

### 环境要求

| 项 | 要求 |
| --- | --- |
| 管理面 | Linux x86_64 / arm64，最低 2 核 4 GB，推荐 4 核 8 GB |
| 数据库 | PostgreSQL 13 及以上（必需）；Redis 6 及以上（可选） |
| 存储 | 堡垒机录像需要 S3 兼容对象存储或共享 NFS（单副本可使用本地卷） |
| 成员集群 | Kubernetes 1.26 及以上；Agent 接入时成员集群需能访问平台地址并拉取 Agent 镜像 |

### 方式一：Kubernetes（推荐）

```bash
# 1. 构建并推送镜像
docker build --build-arg VERSION=v1.34.1 -t <镜像仓库>/matrix-server:v1.34.1 .
docker push <镜像仓库>/matrix-server:v1.34.1

# 2. 修改 deploy/k8s/xingshu-matrix-dev.yaml 中的镜像地址、matrix-secrets 密钥与 Ingress 域名
kubectl apply -f deploy/k8s/xingshu-matrix-dev.yaml
kubectl -n xingshu-system get pods,svc,ingress
```

- 清单包含命名空间、密钥、单实例 PostgreSQL 与 Redis、两副本平台服务、Service 与 Ingress，适合测试与预发环境。
- 生产环境建议删除清单中的 PostgreSQL，将 `MATRIX_DB_DSN` 指向外部高可用 PostgreSQL；平台副本数不少于 2。
- 堡垒机录像的共享存储参考 `deploy/k8s/bastion-storage.yaml`，Istio 网关接入参考 `deploy/k8s/istio-gateway.yaml`。

### 方式二：Docker Compose

```bash
cp .env.example .env      # 设置 MATRIX_JWT_SECRET、MATRIX_ENCRYPTION_KEY、POSTGRES_PASSWORD 等
docker compose up -d --build
docker compose ps
```

访问 `http://<服务器地址>:8080`。Compose 会同时启动 PostgreSQL、Redis、MinIO 与 guacd（RDP / VNC 图形会话暂未开放，guacd 当前不使用）。

### 方式三：Linux 主机

支持 CentOS、RHEL、Rocky Linux、openEuler、麒麟、Ubuntu 与 Debian：

```bash
sudo bash deploy/baremetal/install.sh --port 8080 --dir /opt/xingshu-matrix
sudo bash deploy/baremetal/uninstall.sh /opt/xingshu-matrix   # 卸载
```

### 关键配置

| 环境变量 | 说明 |
| --- | --- |
| `MATRIX_DB_DSN` | PostgreSQL 连接串（必填） |
| `MATRIX_JWT_SECRET` | 会话签名密钥，至少 32 个字符的随机值（必填） |
| `MATRIX_ENCRYPTION_KEY` | 敏感数据加密主密钥，32 字节，base64 或 hex 编码（必填，务必妥善备份） |
| `MATRIX_ADMIN_INITIAL_PASSWORD` | 初始管理员密码，首次登录后强制修改 |
| `MATRIX_REDIS_ADDR` | Redis 地址（可选） |
| `MATRIX_BASTION_S3_*` | 堡垒机录像归档到 S3 兼容对象存储，设置 `MATRIX_BASTION_S3_BUCKET` 即启用，其余项见 `docs/api/bastion.md` |
| `MATRIX_BASTION_WS_ACCESS_TOKEN` | 设为 `true` 时堡垒机 WebSocket 仍接受 `?access_token=`，仅用于旧脚本过渡，默认关闭 |

完整配置项见 `server/config.example.yaml`。

### 首次使用

1. 使用 `admin` 与初始密码登录，按提示修改密码。
2. 在「系统设置」中填写平台访问地址、系统邮件、登录安全策略，按需配置单点登录。
3. 在「集群管理」中通过 kubeconfig 或 Agent 接入集群，并指定所属环境。
4. 配置角色、用户与环境审批策略。
5. 接入代码仓库、镜像仓库、可观测数据源与通知渠道；在「AI 模型」中接入大模型后可使用 AI 相关功能。

### 集群接入

| | kubeconfig 直连 | Agent 接入 |
| --- | --- | --- |
| 网络方向 | 平台访问成员集群 API Server | 成员集群主动连出到平台 |
| 平台保存的凭据 | 加密存储的 kubeconfig | 仅接入令牌哈希 |
| 适用场景 | 同一网络 | NAT、跨 VPC、跨机房、边缘 |
| 接入方式 | 上传 kubeconfig 并测试连接 | 生成接入清单后在成员集群 `kubectl apply` |

接入令牌只显示一次，首次连接后与成员集群身份绑定，不能被其他集群复用；重新生成清单会使旧令牌立即失效。

## 安全

| 方面 | 措施 |
| --- | --- |
| 身份认证 | 本地账号与 OIDC 单点登录、LDAP；密码复杂度、有效期与登录失败锁定；会话列表与远程吊销；刷新令牌重放检测 |
| 权限控制 | 基于角色的细粒度权限（资源 + 动作），按环境限定可见范围；后台任务执行前重新校验申请人权限 |
| 变更审批 | 按环境配置审批策略，生产写操作与高危命令强制审批；未配置策略时默认拒绝 |
| 凭据保护 | kubeconfig、主机与数据库密码、Git 令牌等以 AES-256-GCM 加密存储，接口只返回掩码；堡垒机托管账号对使用者不可见 |
| 会话审计 | 写操作全量审计；堡垒机会话强制录像、命令记录与实时监控；终端输出数据脱敏 |
| 通信安全 | Agent 隧道会话密钥校验；副本间转发 HMAC 签名并限制时间窗口；通知外发地址白名单 |
| 失败关闭 | 权限、审批、模型或集群 API 不可用时操作明确失败，不伪造成功 |

## 开发与构建

```bash
# 后端
cd server && go build ./... && go vet ./... && go test ./...

# 前端
node --test tests/frontend/*.test.mjs

# 平台镜像
docker build --build-arg VERSION=v1.34.1 --build-arg COMMIT=$(git rev-parse --short HEAD) \
  -t xingshu/matrix-server:v1.34.1 .

# 集群 Agent 镜像
docker build -f Dockerfile.cluster-agent --build-arg VERSION=v1.34.1 \
  -t xingshu/matrix-cluster-agent:v1.34.1 .
```

版本号采用 `vMAJOR.MINOR`，构建时写入二进制，可通过 `GET /api/v1/version` 查询。

| 路径 | 内容 |
| --- | --- |
| `server/cmd/` | 平台服务、主机 Agent、集群 Agent 入口 |
| `server/internal/modules/` | 业务模块 |
| `server/internal/tunnel/` | 集群隧道与多副本转发 |
| `public/` | Web 管理界面 |
| `deploy/` | Kubernetes、Docker、Nginx 与 Linux 部署文件 |
| `docs/` | 架构、开发规范与接口文档 |
| `tests/` | 前端、后端与浏览器测试 |

## 稳定 API 契约（未发布）

此功能仅在开发分支，未包含在本页标注的发布版本中。

- 已认证调用者可用 `GET /api/v1/openapi.json` 获取完整 OpenAPI 3.0 JSON，或加 `?envelope=1` 获取平台信封。用于比较或客户端的文件，请从 `GET /api/v1/openapi.json?view=stable` 导出并保存为本地 JSON。导出不会改变接口的认证、权限或数据范围。
- [普通运维资产离线契约 v1.0](docs/api/warden.md) 只提供合成资产键、精确只读授权绑定、覆盖和失效语义；不新增在线路由、服务身份、同步或执行。跨仓运行兼容未验证。
- 从 `server/` 目录运行 `go run ./cmd/matrix-contract compare <基线快照.json> <候选快照.json>`。命令仅读本地文件，输出 JSON。独立可执行文件返回 `0`（兼容）、`1`（破坏性变化）、`2`（输入或执行错误）。比较范围仅限稳定快照中的已声明契约，不代替业务行为验证。
- Go 源码入口为 [`server/pkg/matrixclient`](server/pkg/matrixclient/client.go)：调用 `matrixclient.New(baseURL, token, snapshot, nil)` 创建客户端，再用 `Get` 按 `operationId` 读取数据。Python 源码入口为 [`sdk/python/matrixclient`](sdk/python/matrixclient/__init__.py)：将 `sdk/python` 加入 `PYTHONPATH`，调用 `matrixclient.Client(base_url, token, snapshot)`，再用 `client.get("getClusters")`。两者都接收同一份本地快照；基地址应为平台地址，可带反代前缀，不带 `/api/v1`。

稳定视图目前仅覆盖集群、主机、堡垒机资产和节点、数据源、告警及值班/故障的部分 `GET`。客户端不自动发现、不跟随重定向、不提供写操作；MCP 为 beta，不纳入稳定视图。弃用元数据支持 `Deprecation` 与 `Sunset`，本次未给现有操作设置退役日期。Go/Python 客户端尚未作为 SDK 发布。

## 普通运维事件人工交办（合成预览）

仅对预先提供且经人工授权的合成普通事件生成离线关联。只读进度必须匹配已有绑定及当前授权，缺失时显示未知，不重发、不改事件。详见[离线契约](docs/api/offline-ordinary-handoff.md)。

## 文档

| 文档 | 说明 |
| --- | --- |
| [平台技术说明](docs/PLATFORM.md) | 架构、组件边界与运维能力 |
| [后端架构](docs/backend-architecture.md) | 模块划分与核心接口 |
| [开发指南](docs/dev-guide.md) · [编码规范](docs/dev-guidelines.md) | 新增模块、迁移、权限与审批的接入方式，以及代码规范 |
| [接口文档](docs/api/) | 按模块划分的 REST API |
| [更新日志](CHANGELOG.md) | 各版本变更 |

