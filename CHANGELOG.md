# Changelog

本文件记录 goacos 的**对外可见**变更（格式参考 Keep a Changelog）。

> 详细的变更归档在 `docs/changelogs/`；本文件只放摘要与指针。

---

## [Unreleased] - 2026-12-01 · 配置所有权可自愈（失锁不再需要重启进程）

### 🔧 Changed
- **失锁从终态变成可恢复**：配置锁挂在一条**物理会话**上，数据库容器被重建
  （或会话被重置）时，会话连同 advisory 锁一起消失。此前 `configOwner.lost`
  一旦置位就永不清除、锁永不重取 ⇒ 该实例的配置面永久 503，**唯一恢复手段
  是重启进程**。
  - 现在 `Store.AcquireConfigOwnership` 在发现旧所有者已失锁时，先释放那条
    失效会话，再用**同一条非阻塞 try-lock** 重新竞争。
  - ★ **活着的对端不会被挤掉**：try-lock 失败即 `ErrConfigHeldByPeer`，
    本实例继续当 standby。抢锁成功与「双写」不可能同时发生。
  - 新的错误分层：`ErrConfigHeldByPeer`（别人持锁，可等待）与其余
    `ErrConfigInactive`（连接不可用、池太小、历史表非事务型、方言不支持
    —— 配置故障，等不出来）区分开；启动时只对前者转 standby，其余仍然
    快速失败，避免用 standby 掩盖坏部署。
- **新增进程内所有权监督器**（`internal/core/config_supervisor.go`）：监听
  所有权信号，锁丢了就重新竞争（退避 1s→10s 封顶），拿到锁后重建内存里的
  配置索引。锁空着时接管延迟 ≤10s。
- **standby 实例不再退出**：拿不到锁的实例留在进程里当 standby（配置面 503，
  进程健康），等对端释放锁后接管。此前第二个实例直接退出 ⇒ 容器反复重启
  （211 上 k3s 的 goacos pod RestartCount=5，`server exited: configuration
  instance is not database-active`）。
- **命名清理循环的守卫**：`time.NewTicker` 在非正周期上 panic，而 panic
  发生在后台 goroutine 里 ⇒ 直接杀掉整个进程。未设清理周期时改为关闭该
  循环并告警，不再带走进程。

### 🧪 Tests
- `internal/core/config_supervisor_test.go`：4 项判据（失锁后接管、他人持锁
  时继续重试且不重建索引、进程停止时监督器跟着停、索引重建失败不带走监督器）。
- `internal/storage/config_owner_recovery_integration_test.go`：2 项判据
  （数据库把会话连同锁一起带走后能接管并恢复配置面；接管**绝不**挤掉活着的
  对端）。
- `internal/api/config_recovery_integration_test.go`：1 项端到端判据
  （配置面 200 → 锁被带走 → 503 → 无人工干预 → 200）。
- `internal/app/standby_integration_test.go`：1 项进程级判据（第二个实例留在
  进程里当 standby，对端释放锁后自己接管）。
- `internal/core/sweeper_test.go`：1 项判据（未设清理周期不得带走进程），
  用**子进程**观测——后台 goroutine 里的 panic 同一个进程内的测试看不见。
- `scripts/mutation-check-config-ownership-recovery.sh`：5 个变异台
  （失锁退回终态、監督器只试一次、未持锁就重建索引、启动不再 standby、
  拆掉清理循环守卫），每个都必须由具名判据打红；带阳性对照（判据在未变异
  的树上必须先绿）。
- 归档：`docs/changelogs/2026-12-01-config-ownership-recovery.md`。

---

## [Unreleased] - 2026-11-11 · 接入 rule 71 统一日志标准

### ✨ Added
- **rule 71 统一日志标准接入**：新增 `internal/logging/` 规范层，输出符合
  `vibe-coding/rules/71-log-standard.md` 的结构化 JSONL——
  9 个必填字段（`timestamp`/`severity_text`/`severity_number`/`level`/`msg`/
  `service`/`version`/`env`/`instance_id`）、扁平单层、handler 层统一脱敏。
  - **两条管线合并成一条**：此前主服务全程用标准库 `log.Printf`（**纯文本**、
    41 处、且**完全没有级别概念**），`cmd/goacos-registrar` 另用
    `slog.NewTextHandler`（**纯文本**、且 `level` 大写）。
    现在两条都走规范层 ⇒ 同一个服务两种格式的问题消失。
  - **规范层必须早装**：`main.go` 的 `serve` 分支在 `config.FromEnv()` 之前先
    `InstallEarly` —— 连库、迁移、seed 都会打日志，晚装 ⇒ 那些行是旧格式。
  - `AddSource` 打开：调用位置平铺成 `"source":"app.go:38"`。
  - 新增环境变量 `GOACOS_ENV`（部署环境，默认 `local`）与
    `GOACOS_LOG_LEVEL`（默认 `info`）。
  - 归档：`docs/changelogs/2026-11-11-rule-71-log-standard.md`。

### 🔧 Changed
- **41 处 `log.Printf` 全部改走 `slog` 并按语义定级**（标准库 `log` 没有级别
  ⇒ 此前 40 行全是同一优先级，下游无法按级别过滤）：
  - **INFO**（正常流程，15 处）：迁移进度、admin seed、监听就绪、访问日志、
    证书签发/镜像完成、命名清扫结果等。
  - **WARN**（可恢复/降级，12 处）：证书不可用、证书目录不可读、ACME 账户不可用、
    证书已过期、路由表刷新失败（保留旧快照）、上游实例失败改试下一个、
    证书目录不可写回落临时路径、`ADMIN_USERNAME` 为空跳过 seed 等。
  - **ERROR**（真失败，14 处）：命名/持久化清扫失败、监听器停止、ACME 签发失败、
    证书存储失败、代理无法提供服务等。
  - 访问日志从 `log.Printf("[goacos] %s %s %s", method, path, duration)` 改为
    `slog.Info("request served", "method", …, "path", …, "duration_ms", …)`
    ⇒ 字段可被下游按 method/path/耗时聚合。
  - **被 recover 的 panic 归 ERROR 而非 FATAL**（进程未退出，按 rule 71 §4.1）。
- **保留名唯一**（rule 71 §4.4）：规范层**剥离**与 9 个必填字段 +
  `time`/`msg`/`message` 冲突的属性并记入 `reserved_name_conflicts` 诊断字段。
  业务侧同步改名：
  - **`service` → `registered_service`**（17 处：`cmd/goacos-registrar/main.go` 4 处、
    `sdk/registry/service.go` 7 处、`sdk/registry/client.go` 6 处）——
    这些 `service` 指的是**被注册的那个服务**的名字（另一个实体），
    与规范层的 `service`（goacos 自身服务标识）语义不同。
  - **`env` → `env_var`**（2 处，`sdk/registry/service.go`）——
    `EnvIP` / `EnvEnabled` 是**环境变量名**，不是部署环境。
  - **`version` → `schema_version`**（2 处，`internal/storage/migrate.go`）——
    数据库 schema 版本，不是服务版本。
  - 刻意不改：`cmd/goacos-registrar/flags.go` 的 `-service` **CLI flag 名**；
    `sdk/registry/client.go` 里 `json:"message"` 的**API 序列化字段**。
- **serve 路径的错误输出走规范层**：`main.go` 此前用
  `fmt.Fprintln(os.Stderr, "goacos:", err)` ⇒ 纯文本行绕过规范层；
  改为 `slog.Error("server exited", "error", err)`。
  （`version` / `healthcheck` / `db` 三个子命令的 **stdout 机器契约**保持不变。）

### 🧪 Tests
- `internal/logging` 10 个用例全绿。
- 全量 `go test ./...` **10 个包全绿**（基线 9 个包全绿 ⇒ 零回归）；
  `go build ./...` 与 `go vet ./...` 均无输出。
- **端到端**：起独立的 PostgreSQL 容器（真实建库、迁移、seed、监听），
  采样 7 行（含访问日志），`verify-log-standard.py --service goacos`
  ⇒ **errors=0**，9 个必填字段齐备、`source` 平铺、`version=dev+b0`、
  `env=local`。临时容器已清理。

### 📌 Known Issues
- `sdk/registry` 是**对外 SDK**：日志键名从 `service` 改为 `registered_service`、
  `env` 改为 `env_var` 属于可观测性契约变更（不是 API 契约变更），
  若有下游按旧键名采集需同步。
- `goacos` 已登记进工作区根仓 `deploy/platform/services.json`
  （键名 `goacos`、端口 8848、`repo_path` 指向本仓）⇒ 门禁 `--services-from`
  现在能校验它。
