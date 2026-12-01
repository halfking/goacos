package core

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// fakeOwnershipStore models the one thing the supervisor talks to: an
// ownership generation that can end, and a take-over attempt that can fail
// while a peer holds the lock.
//
// The generation matters: a real store hands out a fresh "done" channel when
// it takes the lock over again, so a fake that kept returning the closed
// channel would make the supervisor spin on a bug the real store cannot have.
type fakeOwnershipStore struct {
	mu       sync.Mutex
	done     chan struct{}
	lost     bool
	attempts int
	failNext int
	failErr  error
}

func newFakeOwnershipStore() *fakeOwnershipStore {
	return &fakeOwnershipStore{done: make(chan struct{})}
}

func (f *fakeOwnershipStore) AcquireConfigOwnership(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts++
	if f.failNext > 0 {
		f.failNext--
		if f.failErr != nil {
			return f.failErr
		}
		return errors.New("configuration lock is held by another instance")
	}
	f.done = make(chan struct{})
	f.lost = false
	return nil
}

func (f *fakeOwnershipStore) ConfigOwnershipDone() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.done
}

// lose simulates the database dropping the lock: the current ownership
// generation ends and the supervisor is woken up.
func (f *fakeOwnershipStore) lose() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lost {
		return
	}
	f.lost = true
	close(f.done)
}

func (f *fakeOwnershipStore) attemptCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.attempts
}

type fakeReloader struct {
	mu  sync.Mutex
	n   int
	err error
}

func (f *fakeReloader) Reload(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	return f.err
}

func (f *fakeReloader) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// 判据 1：锁丢了以后必须能自己拿回来，并把内存索引重建一次。
//
// 这条判据对应 211 上的真实故障：数据库容器被重建 ⇒ advisory 锁随会话
// 一起消失 ⇒ 旧写法定为「不可逆失锁」⇒ 配置面 503，直到人工重启进程。
func TestConfigSupervisorTakesTheLockOverAfterItIsLost(t *testing.T) {
	st := newFakeOwnershipStore()
	r := &fakeReloader{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go superviseConfigOwnership(ctx, st, r, 5*time.Millisecond, 20*time.Millisecond)

	st.lose()
	waitFor(t, "the ownership take-over", func() bool { return st.attemptCount() >= 1 })
	waitFor(t, "the config index rebuild", func() bool { return r.count() == 1 })

	if got := r.count(); got != 1 {
		t.Fatalf("config index rebuilt %d times, want exactly 1 —— 重建多遍说明监督器在打转", got)
	}
}

// 判据 2：拿不回来的时候要继续试，但不能空转，也绝不能重建索引。
//
// 「重建索引」这一条是安全边界：索引是配置面判断变更的依据，在没有拿到锁
// 的情况下重建，等于把一个不属于本实例的视图当成事实发布出去。
func TestConfigSupervisorKeepsRetryingWhileAPeerHoldsTheLock(t *testing.T) {
	st := newFakeOwnershipStore()
	st.failNext = 1 << 20
	r := &fakeReloader{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go superviseConfigOwnership(ctx, st, r, 5*time.Millisecond, 20*time.Millisecond)

	st.lose()
	waitFor(t, "the first take-over attempt", func() bool { return st.attemptCount() >= 1 })
	time.Sleep(300 * time.Millisecond)

	attempts := st.attemptCount()
	if attempts < 2 {
		t.Fatalf("take-over attempts=%d, want at least 2 —— 对手持锁时必须继续试，不能一次就放弃", attempts)
	}
	if attempts > 60 {
		t.Fatalf("take-over attempts=%d in 300ms, want a bounded number —— 没有退避就是空转，会把数据库打满", attempts)
	}
	if got := r.count(); got != 0 {
		t.Fatalf("config index rebuilt %d times while the lock was not owned, want 0", got)
	}
}

// 判据 3：进程要停的时候监督器必须跟着停，不能留一个后台循环。
func TestConfigSupervisorStopsWhenTheContextEnds(t *testing.T) {
	st := newFakeOwnershipStore()
	st.failNext = 1 << 20
	r := &fakeReloader{}
	ctx, cancel := context.WithCancel(context.Background())
	go superviseConfigOwnership(ctx, st, r, 5*time.Millisecond, 20*time.Millisecond)

	st.lose()
	waitFor(t, "the first take-over attempt", func() bool { return st.attemptCount() >= 1 })
	cancel()
	time.Sleep(100 * time.Millisecond)
	before := st.attemptCount()
	time.Sleep(200 * time.Millisecond)
	if after := st.attemptCount(); after != before {
		t.Fatalf("take-over attempts kept growing after shutdown: %d -> %d", before, after)
	}
}

// 判据 4：索引重建失败不能把监督器带走 —— 锁已经拿回来了，只是索引没读到。
func TestConfigSupervisorSurvivesAFailedIndexRebuild(t *testing.T) {
	st := newFakeOwnershipStore()
	r := &fakeReloader{err: errors.New("index read failed")}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go superviseConfigOwnership(ctx, st, r, 5*time.Millisecond, 20*time.Millisecond)

	st.lose()
	waitFor(t, "the index rebuild attempt", func() bool { return r.count() >= 1 })
	// 拿回锁之后，监督器必须回到等待下一次失锁的状态，而不是反复重建。
	time.Sleep(150 * time.Millisecond)
	if got := r.count(); got != 1 {
		t.Fatalf("config index rebuild attempts=%d, want exactly 1", got)
	}
}
