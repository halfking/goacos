//go:build integration

package api

import (
	"context"
	"testing"
	"time"

	"github.com/halfking/goacos/internal/core"
	"github.com/halfking/goacos/internal/storage"
	"github.com/halfking/goacos/internal/testdb"
)

// 判据（端到端）：配置面在「数据库把会话连同 advisory 锁一起带走」之后，
// 先失败关闭（503），然后在没有人工重启进程的情况下自己恢复（200）。
//
// 这是 211 上真实事故的可复现版本：acc-pg17 容器被重建 ⇒ 锁随会话消失 ⇒
// 旧写法定为不可逆失锁 ⇒ 宿主与 k3s 两个实例的配置面同时 503，只能靠重启
// 进程止血。
//
// 判据盯的是外部可观测行为（HTTP 状态码），不是内部标志位：内部标志位
// 由被测代码自己写，自己读自己的标志位没有判据价值。
//
// 这组判据要独占一个数据库：配置锁是**按库**的，同一个库上再开一个要锁的
// 判据，两个判据会互相把对方挤下线。
func TestConfigPlaneRecoversAfterTheDatabaseDropsTheLock(t *testing.T) {
	testdb.SetPostgresEnv(t, "api")
	s, ns, _ := freshnessServer(t)
	activateConfig(t, s)

	if _, _, e := s.ST.UpsertConfig(t.Context(), storage.ConfigUpsert{
		DataId: "d", GroupId: "g", TenantId: ns, Content: "v"}); e != nil {
		t.Fatal(e)
	}
	path := "/nacos/v1/cs/configs?tenant=" + ns + "&group=g&dataId=d"
	if code, body := configHTTP(t, s, "GET", path, ""); code != 200 {
		t.Fatalf("config plane before the fault = %d %s", code, body)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	core.StartConfigOwnershipSupervisor(ctx, s.ST, s.Hub)

	// 数据库重启 ⇒ 持锁的那个会话连同 advisory 锁一起没了。
	pid := configSessionPID(t, s)
	if _, e := s.ST.DB.ExecContext(t.Context(), "SELECT pg_terminate_backend($1)", pid); e != nil {
		t.Fatal(e)
	}

	// 失锁之后必须先失败关闭，而不是继续用一个不属于自己的视图服务。
	if code, body := configHTTP(t, s, "GET", path, ""); code != 503 {
		t.Fatalf("config plane right after the lock was lost = %d %s, want 503", code, body)
	}

	// 然后必须自己回来。
	deadline := time.Now().Add(20 * time.Second)
	code, body := 0, ""
	for time.Now().Before(deadline) {
		code, body = configHTTP(t, s, "GET", path, "")
		if code == 200 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if code != 200 {
		t.Fatalf("config plane after the self-heal = %d %s, want 200", code, body)
	}
}
