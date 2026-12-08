# 数据库备份与恢复验证记录

适用版本为合并 QuantumNous/new-api 官方 `v1.0.0-rc.52` 的 Cengyj/new-api 定制版，上游提交 `04dfcbb7128982d78b63a2ecb15f6d20c7305f44`。下文分别记录 2026-12-03 至 12-04 的备份与恢复验收，以及 2026-12-08 的备份日志清理回归和后续稳定性复审；历史结果与本轮结果分开记录。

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

## 稳定性复审与修复（2026-12-08，本轮）

本轮在 `/Users/ceng/.codex/worktrees/database-backup-rc52/new-api` 继续，分支为 `codex/database-backup-rc52`。开始时 HEAD 和 `origin/v1.0.0-rc.52` 均为 `e9cdc88e5db6be4c39f196dc857644aa18cac9e1`；重新查询远端该分支也返回同一提交，未使用 main 作为目标。起始已有 19 个文件、567 行增加/48 行删除的未提交修改，已保留并保存独立起始补丁。它们包含启动故障隔离、同库日志连接门禁、控制库缺失检查、跨目的地额度预留及若干尚未通过的回归，不全部归为本轮成果。原 Downloads 工作区未编辑。

### 风险与实施结果

| 分类/优先级 | 触发条件、代码依据与影响 | 本轮处理与验证 |
| --- | --- | --- |
| 已确认缺陷 / 数据安全 | `service/backup_coordination.go:load` 将缺失 node/members 当成新安装，可重建身份、丢失成员；空成员文档和执行器卷改作成员卷也被接受 | 先只读核对原身份、成员、阶段及代际，损坏时不写替代状态。已有失败测试转绿，并补未知阶段及空成员身份回归；真实进程验证同卷重启、缺成员拒绝和冲突身份拒绝 |
| 已确认缺陷 / 数据安全 | 已用卷丢失 node-token 后重新生成密钥，使原成员失联，无法正确判断恢复条件 | 只在新卷首次生成并同步密钥所在目录。原密钥缺失时拒绝心跳和新的恢复，不接受空密钥签名；健康主库可启动，未完成恢复保留停写。必须恢复原密钥，不自动退役成员 |
| 已确认缺陷 / 数据安全 | `r2.go` 清点之后对象变化仍可无条件删除/覆盖清单；`local_copy.go` 的同 ID Rename 可替换原本地有效字节 | 清单按 ETag 条件创建/更新；删除重验命名空间、清单、归档并使用条件 DELETE。同 ID 内容冲突保留旧本地文件和控制记录。已有失败回归转绿，真实 R2 核验条件请求及完整工作流 |
| 已确认缺陷 / 数据安全 | `inventory.go` 的待删清单只比较 SHA；同 ID、同 SHA、不同原始快照时间的新清单可被旧删除意图误删 | 清点、补偿删除和删除回执均比较完整 `sameArchive` 身份。两种路径均先复现误删再通过回归，包含控制库关闭重开和本地副本校验 |
| 已确认缺陷 / 恢复能力 | `engine_preflight.go` 的 CREATE DATABASE 已提交但确认丢失时删除本地标记，隔离库失去可清理身份 | 错误路径保留持久标记，只有 DROP 确认后才删除。真实 MySQL/PostgreSQL 在已执行 CREATE 的驱动边界注入丢确认，检查实际残留、清理和重复清理 |
| 已确认缺陷 / 恢复正确性 | `main.go` 将普通插件热同步用作恢复重载；编译失败或路由冲突时普通同步会保留 incumbent 并返回 nil，恢复可能带着旧插件状态提交 | 恢复专用入口在同一同步锁内要求完整插件代际，失败返回既有固定文案，不回显源码。普通热同步保留原可用性策略；回滚复用有效旧源码时清除已失效的编译错误，路由错误仍由 registry 判断 |
| 已确认缺陷 / 可用性 | `engine_verify.go` 的临时写入探针清理无截止时间，错误后可把带临时表的连接放回池 | 清理使用 3 秒截止；清理结果不明时丢弃物理连接，表随该会话回收。覆盖 CREATE/DROP 确认丢失，核对无临时表残留且连接池继续可用 |
| 已确认缺陷 / 资源 | R2 每次创建私有 HTTP transport，却未在任务/连接测试结束释放；取消上下文还阻止探测对象补偿删除 | 所有远端使用者 defer Close，guard 转发关闭连接；实际 HTTP 请求负责取消，补偿使用有界清理上下文并继续复核配置。HTTPS 回归在修改前保留连接，修改后成功/失败路径均关闭；取消后的探测对象得到清理 |
| 已确认缺陷 / 故障处理 | 协调器 Close 只释放卷锁，轮询/命令仍可能运行；恢复 execute 响应丢失后页面仍停留在可重复确认状态 | Close 取消并等待轮询、等待本地命令退出后释放卷。前端提交后只读对账，后端记录可选 `Task.preflight_id` 并沿现有受权 GET 返回精确关联任务；不重放恢复、不补发进度凭证、不放宽维护和会话权限 |
| 已确认缺陷 / 可用性 | 真实 QueryClient 的 10 秒 staleTime 与预检 initialData 组合，使已完成预检重新打开时不再读取结果；悬挂 execute 响应则一直锁住确认框 | 预检查询显式 staleTime=0；execute 等待响应最多 30 秒，关闭 mutation 重试，超时进入只读对账。使用实际应用 QueryClient 的回归及独立 Chrome 真实交互验证 |
| 已确认缺陷 / 结果正确性 | `task_projection.go` 对主库写入失败只记日志；随后清理备份日志会丢掉唯一终态，系统任务永久显示旧状态；主库覆盖后只补最新 100 条也会遗漏旧终态 | 终态与待投影标记在同一控制事务提交；确认前禁止淘汰，每分钟只重试投影，整批主库写入限时 5 秒。覆盖前失效全部保留终态并与旧确认互斥；新通知不延后旧重试。三库拒写、重开及真实 SQLite 120 条历史恢复回归通过 |
| 已有保护，保留 | 独立控制库、回滚点、单次授权、持久额度、最后云端副本本地复核、终态任务与恢复回执原子保存 | 聚焦回归及三库矩阵复验；未以跳过读回校验、减少 fsync、删账本或放松 Ready 检查优化 |
| 覆盖不足/运行假设 | 外部数据库写入者、复制到不同机器的同一节点卷、其他工具同时改受管 R2 前缀 | 网关以外写入者必须另行停写并隔离；同一节点身份/持久卷不得克隆成并发实例；固定执行器独占受管前缀。对象条件请求不提供跨清单与归档的多对象事务 |

### 状态权威与中断处理

| 状态/材料 | 权威、提交点与所有者 | 中断、重试及清理边界 |
| --- | --- | --- |
| 配置、计划、任务、额度、上传意图、授权消费 | 执行器独占卷锁下的 SQLite `control/state.sqlite`，FULL 同步事务提交；凭据由独立 credential.key 保护 | 主库恢复不回退；未确认上传按同 ID 对账并保留额度预留。配置 revision、物理目的地和 namespace 分别校验。终态投影失败不改变控制库结果 |
| 节点身份/阶段及成员命令 | `coordination/node.json` / `members.json`，文件 Sync、Rename、目录同步之后才承认提交；执行器发布代际，成员持久确认 | 新节点在恢复中不能加入写入集合；重启 Ready 不继承。失联不等于停机或退役。原成员/身份损坏不能当成空状态 |
| `queued` / `draining` / `frozen` | 独立 Recovery 记录，覆盖尚未开始；全节点门禁及缓冲写入排空后才能生成并验证回滚点 | 取消/失败可按原操作释放；节点释放未确认保留记录继续等待，不执行覆盖。回滚点生成/验证失败不触碰主库 |
| `restoring` / `rolling_back` | 覆盖开始前先提交阶段及全部保留终态的投影失效标记，保留预检文件、已验证回滚点和协调停写证据 | 失效与旧主库投影确认串行；失败或进程终止按同操作恢复原库。回滚/验证/重载未完成时保持停写，不开放半恢复主库。无法确认时保留全部材料 |
| `committed` / `rollback_committed` | 恢复或回滚验证、节点重载完成后先持久提交，再发布开放命令 | 重启只继续开放/确认/终态记账，绝不再次覆盖或回滚已允许的新写入。部分成员未确认时本地安全状态与集群未完成状态分别保留 |
| `completed` / `failed` 与主库系统任务 | 控制库终态及 `projection_pending` 为结果权威；主库 `system_tasks` 是展示投影 | 新终态先持久标记，主库写入后比对完整回执才清除标记；未确认前不能清理。重启或每分钟重试只补投影，不重执行原任务。旧历史缺省保持原策略。有效预检、未终结恢复及有效进度凭证继续受保护 |
| 本地 latest / work / 隔离库标记 | 已提交 LocalCopy、上传意图及 Recovery 指定路径决定用途，内容以大小/SHA-256 核验 | 不清理仍承担上传对账、预检或回滚职责的材料；同 ID 不同内容拒绝替换。CREATE 结果未知的隔离库标记保留到实际清理成功 |
| R2 归档、清单、分片 | 归档完整读回 SHA-256 后才记成功；ETag 仅用于对象条件操作，不替代内容校验 | 删除成功/清单删除失败保留待删清单回执；响应丢失按清点对账；本地更新失败保留旧有效副本。跨配置补偿仍受 revision/权限限制 |

新增控制 JSON 中可选的 `Task.preflight_id` 和 `Task.projection_pending`，旧任务仍可由当前 Recovery 关联；旧终态缺省不追溯补记待投影标记。无主库 schema、数据库依赖或独立模块 API 变更。原有控制状态按既有兼容解码保留，不拆表、不清空历史。新协调检查会拒绝此前被错误接受的不完整卷；这类卷需要恢复原始文件，不能用新生成状态解除停写。

### 本轮验证记录

本轮本机证据根目录为 `/Users/ceng/.local/share/new-api-backup-review/20261208`；引擎及恢复中断日志另在 `/Users/ceng/.local/share/new-api-backup-audit-1208.gNY65Q`。这些目录位于持久位置，交付记录不包含 runtime.json、DSN、密码、密钥、签名或可用凭证。

- **基线**：存储包原有对象变化/同 ID 文件保护测试失败；协调层原有身份/成员缺失及密钥缺失测试失败。本轮修复后通过。新增引擎丢确认、连接清理和前端响应丢失测试均先复现失败，再验证修复。
- **真实三库**：SQLite **3.50.4**（WAL）、MySQL **8.4.13**（mysql/mysqldump **8.4.13**）、PostgreSQL **18.6**（pg_dump/pg_restore/psql **18.7**）。完成导出→修改数据→预检/覆盖→核对数据→约束/自增/序列→再次写入；同库日志连接排空/重开及缓冲写入回执也在三库运行。网络数据库子测试明确执行，未因缺 DSN 跳过。缓冲回执既有用例覆盖旧数据、重复 AutoMigrate 与继续写入；本轮未引入 schema 迁移。
- **真实 R2**：只使用独立 `review-20261208-<UUID>` 前缀。错误 If-Match 的 PutObject/DeleteObject 返回 PreconditionFailed，原对象保留；正确条件删除成功。实际 Manager 使用 SQLite 导出 **49,152 字节**归档，完整读回、额度 1、本地副本通过；第二份触发容量轮换后额度 2；本地重传同 ID 额度仍为 2。验收剩余 3 个对象已清理，残留分片为 0。此轮没有重复真实 R2 的 MySQL/PostgreSQL 覆盖验收。
- **本地 HTTPS S3**：覆盖对象在清点/HEAD/条件删除之间变化、删除响应丢失、清单部分失败、取消探测、配置变化，以及成功/失败请求的实际 TCP 连接关闭；保留原有上传响应丢失、完整读回和关闭总开关零后台请求回归。
- **两个实际进程及 PostgreSQL**：`coord-process.py` 启动使用生产协调器、HTTP 心跳、业务门禁及 GORM/SQL 的两个验收进程。覆盖执行器 frozen 时 SIGKILL 同卷重启、成员 SIGKILL 后执行器不可达、网络分区、释放确认暂缺、新卷冒用旧 NodeID、签名密钥缺失及成员文件缺失；原成员保留，成功写入的 **8 条记录全部保留**。这是实际协调进程故障测试，不等同于完整 main.go 网关的全部恢复链路；结果见 `coord-process-135332/result.json`。

- **实际 main.go 服务启动**：完整本地二进制在新的 PostgreSQL 数据库和私有卷上验证新库启动、重复启动、缺 node-token 仍可服务但不重建、缺 credential.key 仅备份不可用、缺 members.json 在打开主库前拒绝、恢复原文件后重新可服务。结果见 `full-startup-135713/result.json`；未操作现有预览数据库。
- **真实恢复进程中断**：本轮在投影修复完成后，用最终源码重新编译 Engine/Lifecycle 测试进程，实际 SIGKILL（退出码 -9）后同卷重启。SQLite WAL 的 `restoring` 回滚到恢复前数据；`committed` 和 `rollback_committed` 均保留开放之后的新写入。三组重启退出码均为 0，继续写入、唯一约束、自增、成功额度 1 和已消费证明 1 都通过。24 个关键 Go 文件的验收前后 hash 一致。该进程仅运行 Recover，未启动后台 worker；恢复任务已确认，原备份/预检的投影待办仍持久保留，观察记录为同目录 `control-state-observations.json`。使用本地对象存储夹具，不能等同于完整 HTTP/R2 覆盖；最终结果见 `restore-crash-final-projection/volumes-20261208-143645/results.json`，此前轮次结果另保留在 `restore-crash-current/`。

- **终态投影**：`projection-three-database.log` 记录三库实际拒绝 INSERT 后的四类终态（普通完成、恢复完成、配置取消、重启中断）；清理均保留回执，关闭重开后 worker 补写成功才允许删除。重试没有引擎导出、覆盖或 R2 请求。`projection-focused-race.log` 另覆盖同秒回执变化、控制确认写入失败和清理后旧通知不得覆盖新结果。
- **恢复后投影重建**：`projection-rebuild-race.log` 验证真实 SQLite 覆盖后 120 条已确认历史全部失效，主库拒投影时已安全提交的业务库仍开放、控制回执不可清理；解除拒写后全部补齐。旧 `committed` / `rollback_committed` 在完成回执被拒写之前已持久失效，控制库同卷重开仍能重建，不重做覆盖。确定性期限回归覆盖普通通知不能延迟旧待办；覆盖前失效与旧 ACK 的互斥经过锁顺序复核，未另作实际进程级的 ACK 阻塞注入。
- **插件恢复重载**：真实 SQLite/MySQL/PostgreSQL 与插件 registry 验证编译失败、路由冲突均拒绝严格重载；选回旧版本后错误清除、再次加载有效新版本通过。`plugin-reload-{sqlite,mysql,postgres}.log` 为三库结果，`plugin-reload-before.log` 和 `plugin-reload-rollback-before.log` 记录先红回归。另用 Manager 的 lifecycle 夹具验证一次重载失败后安全回滚，以及回滚重载也失败时保留 `rolling_back`、回滚文件且不 Resume；后续补偿只使用本地材料。这是分层验证，不是插件失败场景的完整网关进程验收。
- **浏览器与前端**：Bun **1.4.3**；备份模块 **163 项**测试、类型检查、定向 lint、格式检查、七种语言键/占位符检查和生产构建通过。Chrome **158.0.8127.108** 的隔离 headless 实例在 **1440×900** 与 **390×844** 验证响应丢失后只读关联到完成、未知结果、403，以及真实悬挂响应的 30 秒超时；五个场景每次敏感验证和 execute 请求均为 **1 次**，刷新只发送 GET。测试使用模拟 HTTP 后端，不连接真实数据库/R2；截图和请求统计见 `frontend/browser-results.json`。真实应用 QueryClient 的缓存行为已纳入回归，复用 ConfirmDialog、ErrorState、Alert、Button 和既有任务进度组件，未新增通用交互封装或改版布局。
- **最终工程检查**：最终源码的备份包 `-race -count=1` 共 **104 个顶层测试通过**、零失败；仅旧 PostgreSQL 客户端及不支持的 MySQL/PostgreSQL 服务端三项因专用环境未配置而跳过。协调器、三库缓冲写入、维护门禁、路由权限和受影响 controller 插件/授权测试的 race 回归通过；受影响包 vet、根模块最终构建、全部修改 Go 文件 gofmt 与 `git diff --check` 通过。日志为证据根目录下 `final-*.log`。

执行命令（DSN 由外部私密环境注入，仅指向 `newapi_backup_*` 可丢弃数据库；各套件使用独立库，未并发覆盖同一测试库）：

```sh
export GOTOOLCHAIN=go1.26.10
go test -count=1 ./service/databasebackup
go test -race -count=1 -v ./service/databasebackup
go test -race -count=1 -v ./service/databasebackup -run '^(TestEngine|TestSQLiteRestore|TestInterruptedRestore|TestRestoreTaskReconciliation|TestManualRestore|TestRestoreFailure|TestRestoreOnline|TestResumeRetry)'
go test -count=1 -v ./service -run '^TestRestoreCoordinator'
go test -race -count=1 ./service -run '^TestRestoreCoordinator'
go test -count=1 -v ./model -run '^TestMaintenanceBufferedWritesDatabaseMatrix$'
go test -count=1 ./common ./router -run 'TestWorkGate|TestRedisRestoreNamespace|TestAccessTokenRouteRulesCoverEveryDashboardRoute|TestRestoreProgressKeepsIndependentAuthorizationAndNoStoreDuringStartup'
go test -count=1 ./controller -run '^TestDatabaseRestoreProof'
go test -race -count=1 -v ./controller -run 'TaskPlugin|SyncTaskPlugins|DatabaseRestoreProof|DatabaseRestorePluginReload'
TEST_TASK_DB_DIALECT=mysql TEST_MYSQL_DSN="$TEST_BACKUP_MYSQL_DSN" go test -race -count=1 -v ./controller -run '^TestDatabaseRestorePluginReloadRejectsIncompleteGeneration$'
TEST_TASK_DB_DIALECT=postgres TEST_POSTGRES_DSN="$TEST_BACKUP_POSTGRES_DSN" go test -race -count=1 -v ./controller -run '^TestDatabaseRestorePluginReloadRejectsIncompleteGeneration$'
go vet ./controller ./router ./service/databasebackup ./service ./model ./common
go build -o /Users/ceng/.local/share/new-api-backup-review/20261208/new-api-final .
```

本轮前端在 `web/` 使用 `/Users/ceng/.bun/bin/bun` 执行：

```sh
bun --bun run test src/features/system-settings/database-backup
bun run typecheck
bun --bun x oxlint -c .oxlintrc.json src/features/system-settings/database-backup src/i18n/static-keys.ts
bun run i18n:sync
bun --bun run build
```

格式验证把七个本轮修改的 TS/TSX 文件正文复制到临时目录，通过 `node_modules/oxfmt/bin/oxfmt -c .oxfmtrc.json --write` 格式化后与原正文逐字比较，版权头保持原样；没有执行全仓格式化。额外 Python JSON 检查比较七语言完整键集合、英文翻译值的占位符及新增三键的非空翻译。原有无关未翻译项数量未变化（ja=4、ru=5、zh=3）。

MySQL 客户端在本机通过隔离容器调用，凭据只写私有临时配置文件并在 finally 删除，不放进进程参数。数据库工具/运行镜像配置本轮未修改；未重新构建跨架构镜像。旧 PostgreSQL 客户端和不支持版本测试本轮未配置专用环境，对应三项明确跳过，历史拒绝结果不能算本轮通过。

### 资源与性能取舍

R2 私有 transport 原先在成功和失败请求后均保留空闲 TCP 连接；本轮通过真实 HTTPS server ConnState 确认两条路径都在任务结束关闭。任务内仍复用连接，未引入跨任务凭据缓存或并发上传。协调器关闭等待轮询退出，避免卷锁释放后仍有旧进程写入。

在同一 Apple M6、darwin/arm64、Go **1.26.10**、真实 SQLite FULL 同步环境，用确定性的成功账本规模测量当前实现（标准 Go benchmark，无耗时断言）。下表为增加持久投影确认之前 → 之后的同规模测量，代码没有改变全量 JSON 存储算法；采样与缓存波动不能算优化收益：

| 成功账本条数 | 控制 JSON 大小 | read | 内容不变 update | 内容变化 update |
| --- | --- | --- | --- | --- |
| 100 | 5.85 KB | 15.9 → 15.5 μs | 26.8 → 26.3 μs | 59.4 → 58.7 μs |
| 10,000 | 500.85 KB | 0.807 → 0.811 ms | 1.96 → 1.94 ms | 2.36 → 2.20 ms |
| 100,000 | 5.00 MB | 10.56 → 8.67 ms | 30.18 → 21.69 ms | 42.13 → 25.07 ms |

100,000 条时变化 update 分配约 **59.3 MB / 101,376 次**，证实全量 JSON 成本随历史增长；这不是本轮性能收益。中等规模未显示必须立即迁移存储的证据，因此保留原事务/去重机制；不删除成功账本、未决意图或防重放证据以换取速度。极大历史规模仍是容量规划限制，拆分账本需要单独设计迁移、跨目的地去重和崩溃验证。测量用临时 benchmark 源码已移出仓库，未留下覆盖率或压力测试。

持久终态投影会增加一次必要的控制确认写入，同批成功回执合并确认；没有为此复制整份控制文档。上表只度量控制文档读写，不是整条备份或恢复链路吞吐量。完整原始结果见 `control-measurement.log` 和 `control-measurement-after-projection.log`。

没有删除业务代码或动态接入点，没有做依赖升级、全仓格式化、减少同步、额外缓存或并发上传。故障测试只清理自己创建的探测对象、隔离库与可丢弃测试文件；真实归档、原控制库和账户保持原状。

### 授权与运行限制

认证审查参考 **OWASP ASVS 5.0.0**（稳定版），以及 [Authentication](https://cheatsheetseries.owasp.org/cheatsheets/Authentication_Cheat_Sheet.html)、[Session Management](https://cheatsheetseries.owasp.org/cheatsheets/Session_Management_Cheat_Sheet.html)、[Transaction Authorization](https://cheatsheetseries.owasp.org/cheatsheets/Transaction_Authorization_Cheat_Sheet.html) 和 [Key Management](https://cheatsheetseries.owasp.org/cheatsheets/Key_Management_Cheat_Sheet.html) 指南。适用控制包括 7.2.1/7.2.3 的会话验证、7.4.1 的失效、7.5.3 的敏感操作再验证，以及 8.2.1/8.2.2、8.3.1/8.3.2/8.3.3 的服务端权限与主体范围。保持 session-only 超级管理员路由、具体备份/目标/预检绑定、过期和单次消费、独立进度令牌范围、HMAC 时间窗和跨重启拒绝重放；新增对账读取不创建新证明或执行恢复。这里只记录本功能的适用控制与测试，不宣称整个项目通过 ASVS 认证。

仍未覆盖真实 10 GiB 轮换、自然跨日/DST/保留期到点、所有 R2 管辖区、大规模分片/分页、生产负载、所有引擎×多节点×每个中断阶段组合，以及真实硬件断电造成的磁盘/fsync 故障。测试使用的错误返回/文件异常可验证失败处理，不能等同于硬件耐久性保证。切换配置期间取消的探测对象可能因旧权限被撤销而无法补偿删除，需在旧目的地检查受管 probes 前缀；不得放宽新配置权限去自动删除。

若主库长期拒绝系统任务投影，未确认终态会受到保护并可超过普通日志上限；必须恢复投影写入才能确认并回收，不能靠清理日志丢弃唯一终态。普通升级启动对没有新标记的旧任务仍按原策略尽力补写最近 100 条，不推断更早投影是否缺失；新终态和发生恢复失效后的全部保留终态有持久重试保证。升级前已被清理且没有控制回执的旧历史无法凭空重建。

### 源码、预览与发布状态

源码仍为合并官方 `v1.0.0-rc.52` 的 Cengyj/new-api 定制版，上游来源 `04dfcbb7128982d78b63a2ecb15f6d20c7305f44`，保留邀请返利等定制行为及 new-api/QuantumNous 归属。本轮修复由备份工作树整理为源码提交，按用户要求同步至 Cengyj/new-api 的 `v1.0.0-rc.52` 分支；不涉及 main 分支或上游版本升级。原 Downloads 工作区的 tracked diff 和完整 status 与开始时逐字节比较一致。

已有 `127.0.0.1:3190` 预览经只读核实仍在线，配置主库为 PostgreSQL，`/api/status` 返回 `v1.0.0-rc.52-referral-f20f7d1a`；本轮没有替换该预览二进制或数据。新增构建仅用于隔离验收。没有发布镜像、没有部署生产；本地测试构建、真实 R2 隔离验证均不代表发布或生产部署。
