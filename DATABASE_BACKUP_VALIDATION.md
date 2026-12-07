# 数据库备份与恢复验证记录

适用版本为合并 QuantumNous/new-api 官方 `v1.0.0-rc.52` 的 Cengyj/new-api 定制版，上游提交 `04dfcbb7128982d78b63a2ecb15f6d20c7305f44`。下文分别记录 2026-12-03 至 12-04 的备份与恢复验收，以及 2026-12-08 的备份日志清理回归。

## 数据与验证范围

在线备份包含主库和同库日志表。独立日志库及 ClickHouse 位于此次备份范围之外。执行节点完成数据库导出后释放快照，归档上传并完整读回、核对 SHA-256 后才记入每日成功额度。删除最后一个可恢复云端副本前，会重新核对持久卷上对应归档的 ID、大小和 SHA-256。

配置、任务、上传意图、额度、恢复预检和已消费的授权证明保存在独立的 SQLite 控制库。主库中的系统任务记录供系统任务页展示。恢复前需要验证归档和目标库、取得绑定到本次恢复的单次授权、协调全部写入节点停写和排空，再建立本地回滚点。恢复中断后，执行器按持久化阶段决定回滚或继续开放服务。[部署与多节点配置](README.zh_CN.md)

## 备份与恢复实测（2026-12-03 至 12-04）

| 主库 | 实际客户端 | 已验证的行为 |
| --- | --- | --- |
| SQLite 3.50.4，WAL | 应用自带驱动 3.50.4 | 在线快照包含 WAL 中已提交的数据。恢复后唯一约束有效，可以继续写入。 |
| MySQL 8.4.13，InnoDB | mysql、mysqldump 8.4.13 | 单事务在线导出、隔离试恢复、实际覆盖及恢复后的自增写入通过。MySQL 5.7.44 缺少所需备份锁时在导出前拒绝。 |
| PostgreSQL 18.0、18.6、19.0 | pg_dump、pg_restore、psql 分别为 18.0、18.7、19.0 | custom 归档导出、隔离试恢复、实际覆盖及恢复后的序列写入通过。另测 18.6 配 19.0 工具成功；17.12 服务端以及 18.6 服务端配 17.12 客户端均在导出前拒绝。 |

- **真实 Cloudflare R2**。在隔离验收前缀中，SQLite 3.50.4、MySQL 8.4.13 和 PostgreSQL 18.6 分别从页面发起备份、完成预检和敏感验证，再覆盖各自的测试主库。三组均核对快照前的数据保留、快照后插入的记录消失、恢复后能够重新登录并写入，配置和额度持续有效。另验证分片 Content-MD5、完整下载 SHA-256、重新发现已有归档，以及按快照时间删除到期的 SQLite 归档。
- **本地 HTTPS S3 测试服务**。逐分片延迟响应用于观测慢上传，三库均完成并发业务读写。上传阶段 SQLite 能完成 WAL 检查点，MySQL 没有已授予的备份锁，PostgreSQL 没有导出工具占用的活动快照事务。对象存储成功后断开一次上传响应，网关按同一备份 ID 读回验证并记账一次。配置完备但关闭 R2 的实例重启并浏览各标签后，测试服务收到的请求数为零。
- **中断与多节点**。SQLite 在覆盖未提交、恢复已提交和回滚已提交三个阶段分别被强制终止，同卷重启验证了回滚和新写入保全。另在真实 R2 的 MySQL 验收中，覆盖期间终止网关，同卷重启恢复到操作前的数据并可继续写入。两个实际网关共用 PostgreSQL 时，同时发起备份返回同一任务 ID，每日额度增加一次。
- **运行镜像**。历史轮次在本地构建了完整 linux/amd64 镜像并实际调用 PostgreSQL 18.7、19.0 及 MySQL 8.4.13 客户端。linux/arm64 的真实 R2 页面验收采用包含这些工具的独立运行环境。

恢复授权回归参考 OWASP ASVS 5.0.0 的 7.4.1、7.5.3、8.2.1、8.3.1 和 8.3.2，验证了具体备份与目标绑定、证明过期和重放拒绝，以及恢复后旧会话失效。独立恢复进度凭证的权限仅覆盖对应任务。[OWASP ASVS](https://owasp.org/www-project-application-security-verification-standard/) · [Transaction Authorization Cheat Sheet](https://cheatsheetseries.owasp.org/cheatsheets/Transaction_Authorization_Cheat_Sheet.html)

仍待验证的场景包括真实 10 GiB 容量轮换、自然跨日与保留期边界、其他 R2 管辖区、大规模分片及分页、生产负载，以及全部引擎和多节点的中断组合。已有容量边界覆盖来自确定性小对象测试，跨日与到期边界使用指定时间。历史实测中使用的 R2 凭据权限范围未单独审计。

## 手动清理备份日志（2026-12-08）

超级管理员在「备份日志」打开确认框时，页面固定当前可清理的任务 ID，覆盖所有分页，单次最多 1,000 条。服务端在一个控制库事务内复核这些任务并返回实际删除数。排队、运行、未知状态、仍可确认的恢复预检，以及仍承担恢复或进度查询职责的任务都会保留；自动淘汰旧记录也使用相同规则。清理仅操作执行器控制库中的任务历史，R2 关闭时可用，额度账本、归档及系统任务历史各按原有规则保留。

在 SQLite 3.50.4、MySQL 8.4.13 和 PostgreSQL 18.6 三个独立主库上，分别通过真实 HTTP 接口验证匿名请求返回 401、普通用户返回 403、无效选择返回 400。同一选择重复提交，第二次实际删除数为零。重启后核对了受保护的预检和恢复进度、主库系统任务记录、额度及归档校验。三库还分别验证了任务完成和清理交错时，系统任务页能够记录终态。

Chrome 在 1440×900 和 390×844 两种视口下取消确认均未发出清理请求。从第二页打开确认框的 14 条记录中，另一管理员先清理 1 条，本次实际删除 13 条；页面保留 2 条受保护记录并回到第一页。前端备份模块 158 项测试、类型检查、定向 lint、格式检查、七种语言的键与占位符检查和生产构建均通过。

后端使用 Go 1.26.10 执行了下列检查。三库专项需要将 `TEST_BACKUP_MYSQL_DSN` 和 `TEST_BACKUP_POSTGRES_DSN` 指向各自可丢弃的专用库，库名须以 `backup_validation` 或 `newapi_backup_` 开头。验收时三个子测试均执行并通过；未配置相应 DSN 时，对应子测试会跳过。

```sh
go test -count=1 ./service/databasebackup
go test -race -count=1 ./service/databasebackup -run 'TestClearTaskLogs|TestBackupLogLimit|TestTaskReceiptsFollowCommittedControlState'
go test -count=1 -v ./service/databasebackup -run '^TestClearTaskLogsKeepsConcurrentTerminalSystemTaskProjection$'
go test -count=1 ./router -run 'TestAccessTokenRouteRulesCoverEveryDashboardRoute|TestRestoreProgressKeepsIndependentAuthorizationAndNoStoreDuringStartup'
go vet ./controller ./router ./service/databasebackup
```

前端在 `web/` 目录执行。

```sh
bun run test src/features/system-settings/database-backup
bun run typecheck
bun run i18n:sync
bun run build
```

本轮日志清理验收使用隔离数据，验证范围为本地持久化、权限、系统任务投影和页面交互。此前的远端端到端验收对应上表所列构建。本轮交付记录限于源码与本地预览，镜像发布和生产部署另行记录。
