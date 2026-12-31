# 普通运维资产：离线合成契约 v1.0

这是 Matrix 与 Warden 共同的合成 JSON 载荷，不是 HTTP 端点。OpenAPI 3.0.3 组件见 [ordinary-asset-contract.openapi.yaml](ordinary-asset-contract.openapi.yaml)。它不属于 Matrix 运行时稳定路径，也不替换 Warden 现有环境地图、星枢发现或安全调查投影。

| 字段 | v1.0 语义 |
| --- | --- |
| `major`, `minor` | 生产方写 `1`, `0`；同一主版允许增加可忽略的字段，高次版本不自动代表已验证兼容。删除或改变已有字段、枚举或授权语义须升主版；不同主版不提供上下文。 |
| `scope` | `tenant`, `space`, `environment`, `partition` 均为精确、不透明标识；两端从可信本地授权解析同一组值，不使用显示名、通配符或前缀匹配。 |
| `reader` | `service_id`, `grant_revision` 必须等于当前可信只读授权。载荷中的字段仅用于绑定，不认证读者、不签发服务身份或授予权限。消费者只接受来自可信合成来源的注入字节。 |
| `observed_at`, `expires_at` | RFC3339 时间；不得采自未来，最长一小时，并受当前授权到期时间限制；到期时不使用旧资产。两端由调用方传入本地时点及同一时点的可信授权快照。 |
| `coverage`, `assets` | `complete` / `partial`，资产列表必须非 null。已知完整空数组不同于缺数据；不完整视图中缺项不代表不存在。每个已确认资产仅含 `key` 和 `kind`，最多 512 项、总载荷不超过 256 KiB。 |

资产键由生产方的合成映射提供，在精确分区内唯一且稳定，不解码、不拼接业务名、不按显示名称合并，不包含 IP、命令、连接信息或凭据。同一资源须由映射重用同一键；不同分区的相同字符串不是同一资产。种类仅 `cluster`、`namespace`、`workload`、`service`、`host`。

消费者区分 `current`、`partial`、`stale`（过期）、`unavailable`（无载荷）、`denied`（授权不可用或错绑）、`invalid` 及 `incompatible`。仅 `current` / `partial` 提供合成上下文；任何缺失或拒绝不退役资产、不提升权限、不自动查询替代来源，也不阻断本地既有能力。没有真实网络、SSO、签发、生产路由、环境地图写入、自动同步、任务、执行、UI 或迁移。跨仓运行兼容、旧在线客户端兼容和生产身份均未验证。
