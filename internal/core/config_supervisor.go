// Package core holds in-process services shared by the API handlers.
package core

import (
	"context"
	"log/slog"
	"time"
)

// OwnershipStore is the part of storage.Store the supervisor drives.
//
// It is an interface so the recovery loop can be exercised without a
// database: the loop's decisions (when to retry, when to give up, when to
// reload the index) must be provable in isolation from the SQL that
// implements them.
type OwnershipStore interface {
	// AcquireConfigOwnership tries to make this process the owner of the
	// database-level config lock. It never blocks on a peer: a peer that
	// owns the lock is reported as an error, never displaced.
	AcquireConfigOwnership(ctx context.Context) error
	// ConfigOwnershipDone returns a channel that is closed when the current
	// owner loses the lock. It is closed immediately when no owner exists.
	ConfigOwnershipDone() <-chan struct{}
}

// ConfigIndexReloader rebuilds the in-process config index after this
// process takes the config lock over again.
type ConfigIndexReloader interface {
	Reload(ctx context.Context) error
}

// configOwnershipRetryBase is the first retry delay after a lost lock.
const configOwnershipRetryBase = time.Second

// configOwnershipRetryMax caps the retry delay. The lock is usually free
// within seconds (the peer died with it), but a live peer may hold it for a
// long time; the standby then keeps waiting instead of hammering the
// database. Ten seconds is the ceiling on how long a standby takes to notice
// that the lock became free.
const configOwnershipRetryMax = 10 * time.Second

// StartConfigOwnershipSupervisor keeps the database-level config ownership
// alive across database restarts and session resets.
//
// The lock is held by one physical session. When the database restarts, or
// the session is reset, that session dies with the lock and the instance
// that owned it can no longer serve the config plane: every read and write
// is fenced by the ownership check and fails closed with 503. Without this
// supervisor the only recovery is restarting the process.
//
// The supervisor watches the ownership signal and, when the lock is lost,
// tries to take it over again. The take-over uses the same non-blocking
// try-lock as the first attempt, so a live peer that owns the lock is never
// displaced: the loser stays a standby and retries with a bounded backoff.
func StartConfigOwnershipSupervisor(ctx context.Context, st OwnershipStore, r ConfigIndexReloader) {
	go superviseConfigOwnership(ctx, st, r, configOwnershipRetryBase, configOwnershipRetryMax)
}

func superviseConfigOwnership(ctx context.Context, st OwnershipStore, r ConfigIndexReloader, retryBase, retryMax time.Duration) {
	if retryBase <= 0 {
		retryBase = configOwnershipRetryBase
	}
	if retryMax < retryBase {
		retryMax = retryBase
	}
	backoff := retryBase
	for ctx.Err() == nil {
		// ConfigOwnershipDone is closed when the current owner loses the
		// lock. It is closed immediately when no owner exists yet, which is
		// the standby case: the loop below then tries to take the lock over.
		select {
		case <-ctx.Done():
			return
		case <-st.ConfigOwnershipDone():
		}
		if ctx.Err() != nil {
			return
		}
		slog.Warn("config ownership lost; attempting to take the database lock over again")
		for {
			acqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := st.AcquireConfigOwnership(acqCtx)
			cancel()
			if err == nil {
				slog.Info("config ownership re-acquired")
				if r != nil {
					relCtx, relCancel := context.WithTimeout(ctx, 10*time.Second)
					if e := r.Reload(relCtx); e != nil {
						slog.Error("config hub reload after re-acquire failed", "error", e)
					}
					relCancel()
				}
				break
			}
			slog.Warn("config ownership re-acquire failed", "error", err, "retry_in", backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < retryMax {
				backoff *= 2
				if backoff > retryMax {
					backoff = retryMax
				}
			}
		}
		backoff = retryBase
	}
}
