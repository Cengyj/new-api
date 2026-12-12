# 数据库备份与恢复验证记录

适用版本为合并 QuantumNous/new-api 官方 `v1.0.0-rc.52` 的 Cengyj/new-api 定制版，上游提交 `04dfcbb7128982d78b63a2ecb15f6d20c7305f44`。2026-12-12 的复审和验收单独记录。12 月 3 日至 4 日、12 月 8 日的历史记录保留在后面。

## 数据与验证范围

在线备份包含主库和同库日志表。独立日志库及 ClickHouse 位于此次备份范围之外。执行节点完成数据库导出后释放快照，归档上传并完整读回、核对 SHA-256 后才记入每日成功额度。删除最后一个可恢复云端副本前，会重新核对持久卷上对应归档的 ID、大小和 SHA-256。

配置、任务、上传意图、额度、恢复预检和已消费的授权证明保存在独立的 SQLite 控制库。主库中的系统任务记录供系统任务页展示。恢复前需要验证归档和目标库、取得绑定到本次恢复的单次授权、协调全部写入节点停写和排空，再建立本地回滚点。恢复中断后，执行器按持久化阶段决定回滚或继续开放服务。[部署与多节点配置](README.zh_CN.md)

## 故障边界复审与验收（2026-12-12）

工作树为 `/Users/ceng/.codex/worktrees/database-backup-rc52/new-api`，分支 `codex/database-backup-rc52`。开始时无未提交修改，HEAD、跟踪分支和远端 `origin/v1.0.0-rc.52` 均为 `ffe47d908f9d2ca19139af780a5f7822f0b08a32`，已包含 `e9cdc88e5` 后的一次加固。复核以此为起点。保留邀请返利等定制、已有调度唤醒、提交后策略和任务回执缓存、任务内清单复用、投影重试及日志清理保护。

### 风险和处理顺序

| 级别与判断 | 代码依据和触发条件 | 行为变化与验证依据 |
| --- | --- | --- |
| P0 已确认，恢复开放 | `main.go` 启动监听前未比对控制记录与集群命令。执行器重启可能沿用旧心跳，网络库回滚可能遇到成员仍在重载 | `InspectRecovery`、`CheckRecovery` 在发命令前拒绝不一致状态。重置进程就绪和心跳时间。每次覆盖、回滚都要求所有成员重新确认 `close`，SQLite 参与节点物理关闭连接。真实双进程重载失败后分别观测到两轮确认 |
| P0 已确认，身份及重试 | `backup_coordination.go` 的成员可报告冲突存储身份，旧命令、错误重试和当前确认不易区分，底层错误可能含敏感值 | 同一存储身份只能登记一次，核对操作、代际、命令修订及缓存代际。节点可选字段 `failed_command` 只授权重试原命令，成功即清除。节点错误只保留允许公开的类别。签名、过期、跨重启重放、重复身份、确认写入失败均有专项测试 |
| P0 已确认，预检与结果 | `restore.go` 可在预检材料落盘、任务还未成功时确认。释放失败会将未覆盖或已提交的任务显示成回滚中 | 预检 ID、备份 ID、成功任务、有效期和配置版本一并复核，消费授权时再检查。关键提交点与进度同事务写入。取消前保存失败原因。释放重试区分 `aborting`、`committed` 和 `rollback_committed`。中断后按下表恢复 |
| P0 已确认，误轮换及对账 | `backup.go`、`inventory.go`、`reconcile.go` 遇到同 ID 不同快照、迟到对象，或自动关闭及退避期间显式重传留下的旧分片 | 上传前比对快照身份和原时间。重试前复查清点，已有对象优先完整校验。同 ID 重传先核对原意图和本地副本，再中止原键分片。拒绝未知同名分片，失败保留意图。复现时旧归档曾被删除，修复后仅中止所属分片，外部对象和原归档仍在。暂时性本地 I/O 错误不再作为归档丢失证据 |
| P0 已确认，清理权限 | 删除已成功但记账可能失败。旧清单、异常 ETag、链接或其他任务的预检标记可能被误用 | 删除前把容量和整桶测量标为未知，持久记录待删清单。重验命名空间、清单、强 ETag 及实际 HEAD 版本，条件删除。探针只清理随机内容与版本相符的对象。拒绝过长或尾随的元数据、链接归档、标记名与目标不一致的隔离库。真实三库配合 HTTPS 故障测试 |
| P0 已确认，控制卷与副本 | 控制库和密钥同时缺失、账本字段不全、归档改名后控制提交失败、启动清理误认文件 | 识别既有执行器锁，不自动重置损坏账本或密钥。控制库新增可选 `retired_local_ids`，仅在替换提交后记录旧副本，复核新副本和引用后再删旧文件。接管上次改名时重做目录同步。缺失、只读、损坏、切换目的地及同卷重开有回归 |
| P1 已确认，残留及状态积累 | SQLite 在改名前被强杀留下整份文件。投影长期不可用后，每次只淘汰一条会使超限任务一直积压 | 复用持久化的随机回滚点 UUID 确定暂存文件，校验复制字节数和 SHA-256。只在对应回滚时回收私有普通文件。工作区按已知生成格式处理，未知文件和链接保留。下次追加任务时一次淘汰足够的合格旧记录，继续保护未投影、活跃、有效预检和进度记录 |
| P1 已确认，前端 | `restore-dialog.tsx` 响应丢失时，先返回旧预检的 GET 会提前停止查询。进度页重挂载时缓存结果可能先于凭证检查显示 | 按账户和会话隔离预检查询，读取超时 30 秒。受理不明时只读轮询，间隔最长 15 秒，不重发执行请求。独立进度页重新取数通过后才显示。保留既有确认框、状态、布局与七语阶段文案 |
| 已有保护 | 快照、磁盘预留、计数及日志 | WAL 快照、InnoDB 及备份锁能力检查、PostgreSQL 版本与工具检查、完整读回、自然日去重、关闭时无后台 R2 请求、按快照时间到期和最后一份本地校验均继续执行。清理仍固定最多 1,000 个 UUID，事务复核和返回实际删除数，保留独立系统任务历史 |
| 覆盖不足和部署假设 | 网关排空只约束已接入的写入者，持久卷副本无法证明旧进程已停机 | 必须隔离外部写入、运维脚本、复制写入和未接入协调的旧程序。固定一个执行器、每节点独占原持久卷、独占受管前缀。失联不代表退役。禁止通过清空 `system_instances` 或跳过 `Ready` 开放恢复 |

### 权威状态和故障处理

| 所有者与提交点 | 取消、重试和重启规则 |
| --- | --- |
| 执行器持有独立 SQLite 控制库和文件锁 | 计划、配置修订、额度、证明摘要、任务与恢复记录均由控制事务提交。主库覆盖不会回退它们。保存配置取消旧任务权限，切换物理目的地仅保留旧目的地对账证据，切回后须核对原命名空间。手动备份不移动固定间隔计划，过期周期合并 |
| 归档和 R2 | 先导出并释放快照，按额度和容量准入，到期优先、轮换够用即停。上传前持久化 ID、文件路径、目的地、尝试和预留。上传、完成响应、完整读回、额度回执、清单及本地替换可分别失败。同 ID 补记成功一次，删除不返额。三次上传尝试后先确认对象和分片，连续三次检查失败暂停自动检查，显式备份可再对账。主动刷新历史只读 |
| 本地工作目录和最新副本 | 活跃预检、未决上传及切走的目的地、未终结恢复继续持有文件。校验和同步后才接管最新副本。单独的系统任务投影只用于展示，投影失败仅补投，终态写失败仅重试回执，禁止再次执行外部操作 |
| 节点 `node.json` 与执行器 `members.json` | `NODE_NAME` 对应业务网关名，`BACKUP_NODE_ID` 是稳定协调身份，`StorageID` 绑定原卷。持久化成员和防重放记录后才答复。重启不继承在线证明。网络分区、陌生网关、过期成员或缺原签名密钥阻止新恢复。签名密钥或备份密钥缺失且可证主库安全时，健康业务可启动 |
| `queued`、`draining`、`frozen` | 确认已消费证明，覆盖尚未开始。排空或生成、验证回滚点失败只取消并恢复原库。SQLite 参与者关闭后落盘失败也会重开。重启不重新覆盖。等候开放可显示 `aborting`，保留失败原因 |
| `restoring`、`rolling_back` | 目标、回滚归档与路径在首个破坏性操作前落盘。冻结后脱离请求取消，使用本地材料。中断或校验、重载失败均保持停写，再次确认全员停写后回滚。目标改变、材料不可验证、协调命令矛盾时保持隔离并保留原卷 |
| `committed`、`rollback_committed` | 验证和全员重载通过后先持久化决定，再发开放命令。已开放节点可写入。部分成员未确认或终态未落盘时仅重试开放和回执，不能再覆盖或回滚 |
| `completed`、`failed` | 终态与任务回执同事务提交。回滚成功的原恢复仍为失败，结果明确标记已恢复旧库。独立进度凭证仍有效时保护对应记录，过期和无权限访问不显示旧缓存 |

### 本次实测和证据

在 macOS arm64 上使用 Go 1.26.10 和独立 5 GiB APFS 测试卷。系统盘首次运行触发生产磁盘预留保护，换用测试卷，未调低任何阈值。仅换卷时无外库 DSN 的跳过记录保留在 `baseline-volume.log`。补齐四个隔离实例后，基准 `baseline-three.log`、修复后 `matrix-full2.log` 和 `matrix-race-final.log` 均无跳过。以下文件名相对于本机受限证据目录 `~/.local/share/new-api-backup-review/20261212/`。外部验收程序和日志不纳入仓库。

| 实测组合 | 结果和边界 |
| --- | --- |
| SQLite 3.50.4 WAL、MySQL 8.4.13 InnoDB、PostgreSQL 18.6 | 使用 SQLite 应用驱动、mysql 和 mysqldump 8.4.13、pg_dump / pg_restore / psql 18.7。在线并发写入、导出释放连接、归档验证、快照后写入及新表、实际恢复、一致性、序列或自增、再次写入通过。另验证日志同库判定、DDL 退让、隔离库清理和终态投影失败重启。MySQL 5.7.44 缺备份锁、PostgreSQL 17.12 服务端、18.6 配 17.12 客户端均按预期拒绝备份，未改变应用最低版本 |
| 三库单节点与真实 Cloudflare R2 | 每组均用新随机空前缀。实际归档分别为 901,120、46,723、144,018 字节。经过生产管理器、引擎、协调器、完整读回、预检、覆盖、重载。核对快照内容、唯一键、下一 ID 为 2、证明重放拒绝和成功额度 1。对应 `r2-full-sqlite-final.log`、`r2-full-mysql-second.log`、`r2-full-postgres.log`。另见 `r2-integration-final.log` 的 49,152 字节小容量轮换与同 ID 重传，成功额度保持 2。每次清理仅限当次前缀，复查对象和分片均为 0 |
| 本地 HTTPS S3 故障 | 真正断开分片完成请求，检查回读字节数、错误内容和 MD5。覆盖分页失败、未知占用、清单与归档条件删除、探针写成功回执丢失、重定向、TLS、连接释放。另用确定性远端夹具复现删除后控制写失败、迟到对象、自动关闭和退避期间遗留分片、同 ID 不同快照及配置切换。见 `red-manual-parts.log`、`green-manual-parts.log`、`red-manual-conflict.log` 和完整包回归 |
| SQLite 八处真实进程中断 | 外部 Go 测试进程使用真实引擎和持久卷，测试钩子只定位中断点。Python 读取已提交阶段后发 SIGKILL，逐项确认退出 -9、同卷重启退出 0。覆盖 queued、draining、frozen、restoring、rolling_back、committed、rollback_committed，另在改名前强杀。检查实际行、唯一键、下一 ID、额度、证明及工作目录。提交后新写入保留。改名前原有 901,120 字节残留变为 0，其他文件保留。见 `crash-final.log`、`red-stage.log`、`stage-final.log` |
| PostgreSQL 两个独立协调进程 | 真实连接、HMAC 心跳、HTTP 断网、执行器和成员分别 SIGKILL、同卷重启、冲突卷、缺密钥和缺成员文件。所有 8 次允许的写入均保留。见 `coord-process-final.log`。另以完整网关二进制执行新库、重复启动、两种原密钥缺失、成员文件缺失、控制记录与开放冲突及材料恢复，见 `full-startup-final.log`。最后的状态冲突为主动构造，单独区别于进程中断测试 |
| PostgreSQL 18.6、真实 R2、双进程和 Redis 7.4.11 | 独立进程直接运行生产生命周期、存储、引擎、连接池和缓存。代理转发成员重载确认后断开，成员两次写入均返回 503。执行器开放后插入一行再 SIGKILL。恢复组从 `committed` 进入完成，回滚组给成员清除会话的事务注入一次失败，从 `rollback_committed` 收尾为已回滚。两组均保住开放后写入，重连后两侧再写成功，额度 1、预留 0。两端新代际均读到新值，原始 Redis 键保留。见 `redis-cluster-restore.log`、`redis-cluster-rollback-2.log`。这是双进程集成程序，不包含两套完整前端或跨机网络 |
| 控制库与文件故障 | `real-disk-final.log` 在远端夹具完整验证后使 SQLite 连接只读，重开后同 ID 一次上传，预留由 1 变 0、成功由 0 变 1。限制实际 SQLite 页数产生 SQLITE_FULL，原文档完整。工作目录 0500 时安全失败，恢复 0700 可修复副本。另有事务触发器精确拒绝删除、投影、替换及终态回执。未做宿主盘写满或物理断电 |
| 旧状态兼容 | 从 `ffe47d908` 的备份包写出旧格式测试卷，当前包连续重开两次，未决上传文件、有效预检、已消费证明、成功和预留额度各 1。旧 `committed` 首次只补开放，第二次不再开放，两次覆盖数均为 0。见 `legacy-seed.log`、`legacy-first.log`、`legacy-second.log`。无业务表、控制表或索引迁移，新增 JSON 字段均可缺省 |
| Chrome 158.0.8127.109 | 生产构建、完整隔离网关、真实 SQLite 和 R2，1440×900 桌面手动备份、取消清理，390×844 触控视口完成预检、二次验证、一次恢复和进度刷新。另一浏览器上下文无法查询该进度。恢复前管理员会话返回 401，重新登录实删 2 条，仍保留进度日志、额度、归档及本地副本。见 `frontend/live-b.log`、`frontend/live-214618/results.json`。独立 HTTP 夹具另跑 6 个桌面和移动场景，包括响应丢失、延迟受理、真实 30 秒超时、权限失效和回滚等待，均只发送一次验证和执行，见 `frontend/browser-results.json` |

回滚组第一次只按阶段文字断言固定序列，未考虑成员在收到第二个关闭命令前完成第一次重载重试。改为记录每轮修订号、成员错误和确认，实际观测到第 2 轮关闭、第 3 轮重载失败后重试、第 4 轮重新关闭、第 5 轮重载和第 6 轮开放。首次 MySQL 验收夹具的无长度唯一字段、浏览器脚本等待隐藏的历史按钮和两组 Redis 脚本目录重名均已修正重跑。这些失败未计作通过。

### 测量与取舍

固定 1,000 条任务，使用同一 SQLite 控制文档、同一机器和 Go 工具链，三次基准取中位数。原控制器分别查询任务、已受理恢复和预检，改为 `RestorePreflightStatus` 在同一已提交视图判断，活跃预检仍可命中原有轻量回执。该路径查询由每次 3 次变为 1 次。仓库调用点核查后替换了只用于该查询的旧 `RestoreTaskForPreflight` 方法和对应测试，保留旧恢复记录查询。

| 成功额度记录 | 文档字节 | 原耗时 | 新耗时 | 原分配 B/op | 新分配 B/op |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 100 | 195,367 | 1.162 ms | 0.384 ms | 1,958,137 | 651,692 |
| 10,000 | 690,367 | 4.730 ms | 1.501 ms | 7,854,897 | 2,614,026 |
| 100,000 | 5,190,367 | 32.888 ms | 13.175 ms | 58,166,969 | 19,403,825 |

见 `preflight-before.log` 和 `preflight-after.log`。本地 HTTPS 测试对 16,777,220 字节的双分片归档断开完成响应，原逻辑下载两次共 33,554,440 字节，现由统一验证阶段完整下载一次共 16,777,220 字节。仍核对大小及 SHA-256，错误内容不得记账。见 `red-readback.log` 和 `green-readback.log`。

未单独量化锁等待、生产吞吐及跨机延迟。控制文档仍随账本和防重放记录增长，连续删除仍按最新清点逐项复核。没有裁剪回执、拆表、新增长期缓存、并发上传或弱化文件与目录同步。保护中的日志可能暂时超过 1,000 条，每次确认选择仍限 1,000 条。

### 复核命令与限制

以下命令在指定工作树执行。测试环境用独立卷作为 `TMPDIR`。真实外库必须使用可丢弃的测试库，配置 `TEST_BACKUP_MYSQL_DSN`、`TEST_BACKUP_POSTGRES_DSN`、`TEST_BACKUP_REJECT_MYSQL_DSN`、`TEST_BACKUP_REJECT_POSTGRES_DSN`、`TEST_BACKUP_OLD_PG_BIN_DIR` 和客户端路径。各组使用不同库，未记录连接串。常规及 race 测试中备份包均通过，race 有 115 个顶层测试。协调、缓冲写入、授权、工作门禁、Redis 和路由专项全部实际执行，无 SKIP 或数据竞争报告。

```sh
go test -v -count=1 ./service/databasebackup
go test -race -count=1 -v ./service/databasebackup
go test -race -count=1 -v ./service -run '^TestRestoreCoordinator'
go test -race -count=1 -v ./model -run '^TestMaintenanceBufferedWritesDatabaseMatrix$'
go test -race -count=1 -v ./controller -run '^Test(DatabaseRestoreProof|SecurityEnrollmentProofConcurrentConsumption|SecurityEnrollmentProofRequiresLiveRecordAndExactDeadline|SecurityEnrollmentProofIsBurnedAfterBusinessFailure|SecurityEnrollmentProofStorageErrorsFailClosed)'
go test -race -count=1 -v ./common ./router -run 'TestWorkGate|TestRedisRestoreNamespace|TestAccessTokenRouteRulesCoverEveryDashboardRoute|TestRestoreProgressKeepsIndependentAuthorizationAndNoStoreDuringStartup'
go vet . ./service/databasebackup ./service ./model ./common ./router ./controller
go build -o "$E/new-api-review" .
git diff --check
```

`E` 指向上文的受限证据目录。以下列出本次外部测试的入口，依赖本轮临时卷、专用容器和隔离配置。不要直接对现有实例或归档运行。旧代码和强杀定位使用 Go overlay，源码不包含这些钩子。

```sh
go test -count=1 -v -overlay="$E/real-disk.json" ./service/databasebackup -run '^Test(ReadonlyAfterVerifiedCloud|SQLiteFullAndDirectoryFailure)$'
LEGACY_SEED=yes go test -count=1 -v -overlay="$E/legacy-old.json" ./service/databasebackup -run '^TestLegacyReviewVolume$'
go test -count=1 -v -overlay="$E/legacy-current.json" ./service/databasebackup -run '^TestLegacyReviewVolume$'
go test -c -overlay="$E/crash-overlay.json" -o "$E/process.test" ./service/databasebackup
python3 "$E/run-crash.py"
go test -c -overlay="$E/stage-final.json" -o "$E/stage.test" ./service/databasebackup
python3 "$E/run-stage.py"
python3 "$E/coord-process.py"
python3 "$E/full-startup.py"
go test -count=3 -run '^$' -overlay="$E/preflight-$phase.json" -bench '^BenchmarkPreflightLookup$' -benchtime=400ms -benchmem ./service/databasebackup
go run "$E/r2-integration.go"
R2_FIXTURE_ENGINE="$engine" "$E/r2-full"
REVIEW_REDIS=yes "$E/r2-cluster"
REVIEW_REDIS=yes REVIEW_ROLLBACK=yes "$E/r2-cluster"
"$E/ui-gateway"
```

`phase` 分别为 `before` 和 `after`，`engine` 分别为 `sqlite`、`mysql`、`postgres`。前端使用 Bun 1.4.3 和 Vitest 5.0.4。在 `web/` 执行，7 个测试文件的 182 项通过，1,547 个文件、2 个项目类型检查通过，定向 lint、格式及生产构建通过。七语同步缺键和多余键均为 0。全站未翻译报告仍有日语 4、俄语 5、简中 3 条，当前改动复用已有翻译。项目格式脚本曾额外处理无关文件，已核对并撤销它产生的无关差异，最终前端仅 5 个文件。

```sh
bun --bun run test src/features/system-settings/database-backup src/features/system-info
bun --bun run typecheck
bun --bun run oxlint -c .oxlintrc.json src/features/system-info/constants.ts src/features/system-settings/database-backup/__tests__/restore.test.tsx src/features/system-settings/database-backup/api.ts src/features/system-settings/database-backup/restore-dialog.tsx src/features/system-settings/database-backup/restore-status.tsx
bun --bun run oxfmt --check src/features/system-info/constants.ts src/features/system-settings/database-backup/__tests__/restore.test.tsx src/features/system-settings/database-backup/api.ts src/features/system-settings/database-backup/restore-dialog.tsx src/features/system-settings/database-backup/restore-status.tsx
bun --bun run i18n:sync
bun --bun run build
```

**授权和凭据。** 参照 [OWASP ASVS 5.0.0](https://owasp.org/www-project-application-security-verification-standard/) 的 V7.2.1、V7.2.3、V7.4.1、V7.5.3、V8.2.1、V8.2.2、V8.3.1 至 V8.3.3，以及 [Authentication](https://cheatsheetseries.owasp.org/cheatsheets/Authentication_Cheat_Sheet.html)、[Session Management](https://cheatsheetseries.owasp.org/cheatsheets/Session_Management_Cheat_Sheet.html)、[Transaction Authorization](https://cheatsheetseries.owasp.org/cheatsheets/Transaction_Authorization_Cheat_Sheet.html)、[MFA](https://cheatsheetseries.owasp.org/cheatsheets/Multifactor_Authentication_Cheat_Sheet.html)、[CSRF](https://cheatsheetseries.owasp.org/cheatsheets/Cross-Site_Request_Forgery_Prevention_Cheat_Sheet.html) 和 [Key Management](https://cheatsheetseries.owasp.org/cheatsheets/Key_Management_Cheat_Sheet.html)。保留服务端超级管理员和 session-only 检查、绑定备份及目标的单次授权、独立的限任务进度凭证和节点签名。验证降权、失效、过期、重放、并发消费与恢复后会话撤销。没有重新审计全部认证机制、第三方凭据权限或全部 CSRF 场景，不作全量合规声明。

**未覆盖。** 本轮没有重跑 PostgreSQL 18.0 或 19、独立 ClickHouse、每种引擎的全部多节点中断组合、真实大规模分片和 10 GiB 轮换、所有 R2 管辖区、自然跨日与长期生产压测。时区和 DST 使用指定时刻。不能从一次验收推断长期零泄漏。跨主机应使用受验证 HTTPS，禁止复制同一协调卷给并行写入者。节点离线时需先确认停机和隔离，本轮未退役任何现有节点。

**交付状态。** 本轮源码和验证记录通过 [Cengyj/new-api 的 v1.0.0-rc.52 分支](https://github.com/Cengyj/new-api/tree/v1.0.0-rc.52) 交付。原 Downloads 工作区状态、二进制差异和未跟踪文件内容的摘要均与开始时一致。原有 3190 预览仍是 PostgreSQL 配置，状态接口返回 `v1.0.0-rc.52-referral-f20f7d1a`，未替换、重启或改写该环境。浏览器使用另外启动的隔离网关。本轮未升级上游，未发布镜像，未部署生产。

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

## 稳定性复审与修复（2026-12-08，历史）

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
