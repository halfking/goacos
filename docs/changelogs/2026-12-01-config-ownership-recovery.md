# 配置所有权可自愈（2026-12-01）

## 现场：它是怎么坏的

2026-12-01 在 211（192.168.31.211）实测到的故障链，**每一步都有可复核的读数**：

| 观测 | 读数 | 来源 |
| --- | --- | --- |
| PG 容器启动时刻 | `acc-pg17` `StartedAt=2026-12-01T08:56:31Z`，`RestartCount=0` | `docker inspect acc-pg17` |
| goacos 坐标的 advisory 锁 | `0`（集群级，按 classid/objid/objsubid 过滤） | `pg_locks` |
| 全库 advisory 锁 | `0` | `pg_locks` |
| goacos 库会话 | `4`（宿主 `172.18.0.33` ×2，k3s `192.168.31.240` ×1） | `pg_stat_activity` |
| 宿主实例配置面 | 503 | HTTP 探测 |
| k3s 实例配置面 | 503 | 容器内 `wget 127.0.0.1:8848/nacos/v1/cs/configs` |
| k3s 实例上一轮的退出原因 | `server exited: configuration instance is not database-active`（`main.go:73`） | `kubectl logs --previous` |
| k3s 实例这一轮拿过锁 | `database-active config hub preloaded entries=5`（05:06:53Z） | `kubectl logs` |

把这些读数串起来，机制是唯一的：

1. 配置锁是 **PostgreSQL 会话级 advisory 锁**，挂在一条专用物理连接上。
2. PG 容器在 16:56（+08）被重建 ⇒ **所有会话连同它们持有的锁一起消失**。
3. 失锁的实例下一次做所有权校验时查询失败 ⇒ 把自己标记为「失锁」。
4. ★ 旧写法的失锁是**终态**：`configOwner.lost` 一旦置位就永不清除，
   `AcquireConfigOwnership` 见到它直接返回 `ErrConfigInactive`，锁再也拿不回来。
5. 于是配置面永久 503 ⇒ **唯一恢复手段是重启进程**。

k3s 里的实例 13:06 拿到锁、16:56 之后失锁；宿主实例同样在 PG 重建那一刻
失锁。两侧同时 503。

## 为什么这不是「数据库抖动」

数据库重启是运维常态。把它变成一次人工事故的是「失锁不可逆」这条设计。
修锁不是重点，**让失锁可恢复**才是。

## 改了什么

### 1. 失锁可接管（`internal/storage/config_owner.go`）

`AcquireConfigOwnership` 发现旧所有者已失锁时：

- 先释放那条失效会话（advisory 锁属于会话，会话不关，锁就还在手上）；
- 再用**和第一次完全相同的非阻塞 try-lock** 重新竞争。

关键性质：**try-lock 失败就是失败**，所以活着的对端永远不会被挤掉。
锁的语义没有被削弱 —— 单写入者约束照旧成立。

新增错误分层：

- `ErrConfigHeldByPeer`：别人持锁，**等得出来**；
- 其余 `ErrConfigInactive`（连接不可用、池只剩一条连接、历史表非事务型、
  方言不支持）：**等不出来**，是配置故障。

启动时只有前者转 standby，其余仍然快速失败 —— 否则一个坏部署会被
「standby 一直不激活」伪装成正常。

### 2. 进程内监督器（`internal/core/config_supervisor.go`）

监听所有权信号；锁丢了就重新竞争（退避 1s → 10s 封顶），拿到锁后重建内存
里的配置索引（`ConfigHub.Reload`）。

监督器的判定用接口（`OwnershipStore` / `ConfigIndexReloader`）而不是具体
类型，这样「什么时候重试、什么时候放弃、什么时候重建索引」这些决定可以
脱离 SQL 单独证明。

### 3. standby 不再退出（`internal/app/app.go`）

拿不到锁的实例留在进程里当 standby（配置面 503，进程健康），对端释放锁后
自己接管。此前第二个实例直接退出 ⇒ 容器反复重启（211 上 k3s 的 goacos pod
`RestartCount=5`）。

### 4. 命名清理循环的守卫（`internal/core/sweeper.go`）

`time.NewTicker` 在非正周期上 panic，panic 在后台 goroutine 里 ⇒ 直接杀掉
整个进程。未设清理周期时改为关闭循环并告警。

## 判据

| 判据 | 观测面 | 覆盖的失败 |
| --- | --- | --- |
| `TestConfigSupervisorTakesTheLockOverAfterItIsLost` | 监督器行为 | 失锁后不接管 |
| `TestConfigSupervisorKeepsRetryingWhileAPeerHoldsTheLock` | 监督器行为 | 只试一次 / 空转 / 未持锁就重建索引 |
| `TestConfigSupervisorStopsWhenTheContextEnds` | 监督器行为 | 进程停了监督器还在跑 |
| `TestConfigSupervisorSurvivesAFailedIndexRebuild` | 监督器行为 | 索引读失败把监督器带走 |
| `TestConfigOwnershipIsTakenOverAfterTheDatabaseDropsTheLock` | 存储层（真 PG） | 失锁不可逆（旧行为） |
| `TestConfigOwnershipTakeOverNeverDisplacesALivePeer` | 存储层（真 PG） | 自愈变成抢锁 |
| `TestConfigPlaneRecoversAfterTheDatabaseDropsTheLock` | HTTP（真 PG） | 端到端不恢复 |
| `TestStandbyInstanceStaysUpAndTakesOverWhenThePeerReleasesTheLock` | 进程级（真 PG） | standby 退出 / 不接管 |
| `TestStartNamingSweeperWithoutAnIntervalDoesNotPanic` | 子进程 | 守卫被拆 → 进程被 panic 带走 |

变异台：`scripts/mutation-check-config-ownership-recovery.sh`（5 个变异，
每个必须由具名判据打红，带阳性对照）。

## 怎么验

```bash
# 本地一次性 PG
docker run -d --name goacos-pg-it -e POSTGRES_PASSWORD=goacos_it_pwd_12345 \
  -e POSTGRES_DB=w038_test -p 35432:5432 postgres:17-alpine

export GOACOS_TEST_PG_DSN='postgres://postgres:goacos_it_pwd_12345@127.0.0.1:35432/w038_test?sslmode=disable'
go test -tags integration ./internal/storage/ ./internal/api/ ./internal/app/ -count=1
go test ./internal/core/ -count=1
bash scripts/mutation-check-config-ownership-recovery.sh
```

## 边界（不做的事）

- **没有**引入心跳、没有第二个注册表、没有进程标签 —— 锁仍然是唯一的写入凭据。
- **没有**改变「单活动」承诺：仍然是同一时刻只有一个实例在配置面服务。
- **没有**跨副本 HA、没有请求转发、没有自动故障切换到另一个数据库。
- standby 期间配置面仍然是 503（失败关闭），不会替持锁者服务配置。
