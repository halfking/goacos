//go:build integration

package app

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/halfking/goacos/internal/config"
	"github.com/halfking/goacos/internal/storage"
	"github.com/halfking/goacos/internal/testdb"
)

// 判据（进程级）：第二个实例在别人持有配置锁时，必须**留在进程里当 standby**，
// 而不是退出；等对方释放锁之后，它自己接管，配置面从 503 变成 200。
//
// 这条判据对应 211 上的另一个真实症状：k3s 里的 goacos 因为拿不到锁而
// 「server exited: configuration instance is not database-active」，反复重启
// （RestartCount=5），既当不成写入者，也把 pod 打成 CrashLoop。
//
// 这组判据要独占一个数据库：配置锁是**按库**的，同一个库上再开一个要锁的
// 判据，两个判据会互相把对方挤下线。
func TestStandbyInstanceStaysUpAndTakesOverWhenThePeerReleasesTheLock(t *testing.T) {
	dsn := testdb.SetPostgresEnv(t, "app")
	if !strings.Contains(dsn, "@127.0.0.1:") && !strings.Contains(dsn, "@localhost:") {
		t.Fatalf("the derived DSN must point at a loopback scratch database, got %q", dsn)
	}
	if !strings.Contains(dsn, "/w038_") && !strings.Contains(dsn, "/goacos_it_") {
		t.Fatalf("the derived DSN must select a scratch database, got %q", dsn)
	}

	peerCfg := &config.Config{DBType: "postgres", DBDSN: dsn, MaxOpenConns: 4, MaxIdleConns: 2}
	peer, e := storage.Open(context.Background(), peerCfg)
	if e != nil {
		t.Fatal(e)
	}
	defer peer.Close()
	if e := peer.AcquireConfigOwnership(context.Background()); e != nil {
		t.Fatal(e)
	}
	ns := "w038-standby-" + storage.NewID()
	if _, _, e := peer.UpsertConfig(context.Background(), storage.ConfigUpsert{
		DataId: "d", GroupId: "g", TenantId: ns, Content: "v"}); e != nil {
		t.Fatal(e)
	}

	port := freeLocalPort(t)
	cfg := &config.Config{
		Host: "127.0.0.1", Port: port,
		DBType: "postgres", DBDSN: dsn, MaxOpenConns: 4, MaxIdleConns: 2,
		AuthEnabled: false,
	}
	go func() { _ = RunServer(cfg) }()

	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	// 进程必须活着：health 会探数据库，standby 状态也是 200。
	waitForStatus(t, base+"/nacos/actuator/health", 200, 30*time.Second)
	// 但配置面必须失败关闭：它没有锁，不能替别人服务配置。
	if code := statusOf(t, base+"/nacos/v1/cs/configs?tenant="+ns+"&group=g&dataId=d"); code != 503 {
		t.Fatalf("standby config plane = %d, want 503 —— standby 不得替持锁者服务配置", code)
	}

	// 对端释放锁。
	if e := peer.ReleaseConfigOwnership(); e != nil {
		t.Fatal(e)
	}
	// standby 必须自己接管，配置面随之恢复。
	deadline := time.Now().Add(40 * time.Second)
	var code int
	for time.Now().Before(deadline) {
		code = statusOf(t, base+"/nacos/v1/cs/configs?tenant="+ns+"&group=g&dataId=d")
		if code == 200 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if code != 200 {
		t.Fatalf("config plane after the standby took over = %d, want 200", code)
	}
}

func freeLocalPort(t *testing.T) int {
	t.Helper()
	l, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func statusOf(t *testing.T, url string) int {
	t.Helper()
	resp, e := http.Get(url)
	if e != nil {
		return 0
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func waitForStatus(t *testing.T, url string, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last int
	for time.Now().Before(deadline) {
		last = statusOf(t, url)
		if last == want {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("%s = %d, want %d", url, last, want)
}
