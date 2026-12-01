package core

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/halfking/goacos/internal/config"
)

// 判据：没有设置清理周期时，命名清理循环必须被关掉，而不是把进程带走。
//
// time.NewTicker 在非正周期上会 panic，而 panic 发生在后台 goroutine 里 ——
// 它不会只让清理循环停下，会直接杀掉整个进程，配置面跟着一起没。这个守卫
// 在「standby 也要保持进程存活」之后更重要：一个不设周期的配置不该让实例
// 起不来。
//
// 观测必须落在进程级：panic 发生在测试函数返回之后的 goroutine 里，
// 同一个进程内的测试看不见它 —— 本测试自己可能就是第一个受害者。因此判据
// 用一个子进程跑真正的启动路径，子进程必须干净退出。
func TestStartNamingSweeperWithoutAnIntervalDoesNotPanic(t *testing.T) {
	if os.Getenv("GOACOS_SWEEPER_HELPER") == "1" {
		StartNamingSweeper(context.Background(), nil, &config.Config{})
		StartNamingSweeper(context.Background(), nil, &config.Config{SweepInterval: -time.Second})
		StartNamingSweeper(context.Background(), nil, nil)
		// 给后台 goroutine 里的 panic 留出落地时间。
		time.Sleep(300 * time.Millisecond)
		os.Stdout.WriteString("helper-survived\n")
		os.Exit(0)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestStartNamingSweeperWithoutAnIntervalDoesNotPanic$")
	cmd.Env = append(os.Environ(), "GOACOS_SWEEPER_HELPER=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the sweeper took the process down without a sweep interval: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "helper-survived") {
		t.Fatalf("the helper did not report survival:\n%s", out)
	}
}
