//go:build integration

package storage_test

import (
	"context"
	"errors"
	"testing"

	"github.com/halfking/goacos/internal/config"
	"github.com/halfking/goacos/internal/storage"
	"github.com/halfking/goacos/internal/testdb"
)

// 这一组判据钉的是「配置锁丢了以后能不能自己活过来」。
//
// 2026-12-01 在 211 上实测到的故障链：
//
//	acc-pg17 容器被重建（StartedAt 2026-12-01T08:56:31Z）
//	  ⇒ advisory 锁随会话一起消失（锁属于会话，不属于进程）
//	  ⇒ 持锁的 goacos 进程把自己标记为「失锁」
//	  ⇒ 旧写法定为不可逆：失锁标记永不清除、锁永不重取
//	  ⇒ 配置面 503，宿主实例与 k3s 实例同时 503
//	  ⇒ 唯一恢复手段是重启进程（这就是「方案 A」只能算一次性恢复的原因）
//
// 修复后的语义：失锁是可恢复的。锁空出来的时候本进程能把它拿回来，
// 拿不回来说明别人拿着 —— 那就继续当 standby，绝不把对方挤掉。
//
// 这组判据要独占一个数据库：配置锁是**按库**的，同一个库上再开一个要锁的
// 判据，两个判据会互相把对方挤下线，失败原因与被测行为无关。
func TestConfigOwnershipIsTakenOverAfterTheDatabaseDropsTheLock(t *testing.T) {
	dsn := testdb.SetPostgresEnv(t, "own")
	requireScratchDSN(t, "GOACOS_TEST_PG_DSN", "postgres")
	st := openRecoveryStore(t, dsn)
	ctx := context.Background()

	if e := st.AcquireConfigOwnership(ctx); e != nil {
		t.Fatal(e)
	}
	ns := "w038-recovery-" + storage.NewID()
	if _, _, e := st.UpsertConfig(ctx, storage.ConfigUpsert{DataId: "d", GroupId: "g", TenantId: ns, Content: "v"}); e != nil {
		t.Fatal(e)
	}

	killOwnerSession(t, st)

	// 锁没了 ⇒ 配置面必须失败关闭，而不是拿一个不属于自己的视图继续服务。
	if _, e := st.GetConfig(ctx, "d", "g", ns); !errors.Is(e, storage.ErrConfigInactive) {
		t.Fatalf("config read after the lock was lost = %v, want ErrConfigInactive", e)
	}
	// 锁空着 ⇒ 接管必须成功。
	if e := st.AcquireConfigOwnership(ctx); e != nil {
		t.Fatalf("take-over after the lock was lost failed: %v", e)
	}
	// 接管之后配置面必须重新可用。
	c, e := st.GetConfig(ctx, "d", "g", ns)
	if e != nil {
		t.Fatalf("config read after the take-over = %v", e)
	}
	if c == nil || c.Content != "v" {
		t.Fatalf("config content after the take-over = %v", c)
	}
}

// 判据 2：接管绝不能把活着的对端挤掉。
//
// 这是整组判据里最要紧的一条：能自愈 ≠ 能抢锁。锁是「单写入者」的凭据，
// 两个实例同时写配置，比一个实例 503 严重得多。
func TestConfigOwnershipTakeOverNeverDisplacesALivePeer(t *testing.T) {
	dsn := testdb.SetPostgresEnv(t, "peer")
	requireScratchDSN(t, "GOACOS_TEST_PG_DSN", "postgres")
	a := openRecoveryStore(t, dsn)
	b := openRecoveryStore(t, dsn)
	ctx := context.Background()

	if e := a.AcquireConfigOwnership(ctx); e != nil {
		t.Fatal(e)
	}
	// 第二个实例必须被明确拒绝，而且拒绝理由要能区分「别人持锁」。
	if e := b.AcquireConfigOwnership(ctx); !errors.Is(e, storage.ErrConfigHeldByPeer) {
		t.Fatalf("second owner error = %v, want ErrConfigHeldByPeer", e)
	}
	if !errors.Is(b.AcquireConfigOwnership(ctx), storage.ErrConfigInactive) {
		t.Fatal("a peer-held lock must still read as an inactive config instance")
	}
	ns := "w038-peer-" + storage.NewID()
	if _, _, e := a.UpsertConfig(ctx, storage.ConfigUpsert{DataId: "d", GroupId: "g", TenantId: ns, Content: "v"}); e != nil {
		t.Fatal(e)
	}

	// A 的会话随数据库一起消失，锁空出来。
	killOwnerSession(t, a)
	if _, e := a.GetConfig(ctx, "d", "g", ns); !errors.Is(e, storage.ErrConfigInactive) {
		t.Fatalf("config read after the lock was lost = %v, want ErrConfigInactive", e)
	}
	// B 接管。
	if e := b.AcquireConfigOwnership(ctx); e != nil {
		t.Fatalf("peer take-over failed: %v", e)
	}
	// A 此时来接管：必须失败，绝不能把 B 顶掉。
	if e := a.AcquireConfigOwnership(ctx); !errors.Is(e, storage.ErrConfigHeldByPeer) {
		t.Fatalf("take-over over a live peer = %v, want ErrConfigHeldByPeer", e)
	}
	// B 仍然是唯一写入者。
	if _, _, e := b.UpsertConfig(ctx, storage.ConfigUpsert{DataId: "d", GroupId: "g", TenantId: ns, Content: "b"}); e != nil {
		t.Fatalf("peer write after A tried to take over = %v", e)
	}
	c, e := b.GetConfig(ctx, "d", "g", ns)
	if e != nil {
		t.Fatal(e)
	}
	if c == nil || c.Content != "b" {
		t.Fatalf("peer content = %v, want the peer's own write", c)
	}
}

func openRecoveryStore(t *testing.T, dsn string) *storage.Store {
	t.Helper()
	cfg := &config.Config{
		DBType: "postgres", DBDSN: dsn, MaxOpenConns: 4, MaxIdleConns: 2,
		AuthEnabled: true, AdminUsername: "w038-test-admin", AdminPassword: scratchPassword(t, dsn),
	}
	st, e := storage.Open(context.Background(), cfg)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// killOwnerSession simulates what a database restart does to the lock: the
// session that holds it dies, and the advisory lock goes with it.
//
// It terminates **only** that session — the pool's other sessions stay
// alive — so the criterion cannot disturb a neighbour that shares the
// server. It deliberately does not name the lock coordinates: the point is
// the observable behaviour, and hard-coding the coordinates would make the
// criterion a copy of the implementation.
func killOwnerSession(t *testing.T, st *storage.Store) {
	t.Helper()
	var pid int
	e := st.WithConfigTransaction(context.Background(), func(ctx context.Context) error {
		return st.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid)
	})
	if e != nil {
		t.Fatalf("read the owner session pid: %v", e)
	}
	var killed bool
	if e := st.DB.QueryRowContext(context.Background(), "SELECT pg_terminate_backend($1)", pid).Scan(&killed); e != nil {
		t.Fatalf("terminate the owner session: %v", e)
	}
	if !killed {
		t.Fatal("the owner session was not terminated — the criterion would measure nothing")
	}
}
