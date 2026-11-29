package memory

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/sessions"
)

func (m *Memory) cleanupLoop(ctx context.Context) {
	defer close(m.done)
	ticker := time.NewTicker(cleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := m.expire(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("conversation_cleanup_failed", "error", err)
			}
		}
	}
}

// expire deletes idle conversations by the current TTL, not each session's stored one.
// It serializes concurrent sweeps with sweepMu without blocking other keys' open() or
// SetTTL() across SQLite I/O. For each expired candidate it acquires a per-key slot,
// re-verifies freshness via GetMetadata against the live TTL, deletes, and prunes
// idle metadata in O(1), collecting per-session errors without aborting remaining sweeps.
func (m *Memory) expire(ctx context.Context) error {
	m.sweepMu.Lock()
	defer m.sweepMu.Unlock()

	gen := m.ttlGen.Load()
	ttl := m.TTL()
	if ttl <= 0 {
		return nil
	}
	summaries, err := m.store.ListSummaries(ctx)
	if err != nil {
		return err
	}

	now := m.now()
	var errs []error
	for _, summary := range summaries {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		if curGen := m.ttlGen.Load(); curGen != gen {
			gen = curGen
			ttl = m.TTL()
			if ttl <= 0 {
				break
			}
		}
		metadata := summary.Metadata
		if metadata == nil || summary.InUse || strings.HasPrefix(metadata.Name, scratchPrefix) || now.Sub(metadata.LastUsed) <= ttl {
			continue
		}
		if m.beforeExpireDelete != nil {
			m.beforeExpireDelete(metadata.Name)
		}
		if err := m.expireOne(ctx, metadata.Name); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (m *Memory) expireOne(ctx context.Context, storedName string) error {
	unlock, ok := m.tryLockForExpire(storedName)
	if !ok {
		return nil
	}
	defer unlock()

	// Re-check live TTL and session LastUsed under the per-key slot so a turn
	// that ran between ListSummaries and here is never deleted.
	ttl := m.TTL()
	if ttl <= 0 {
		return nil
	}
	fresh, err := m.store.GetMetadata(ctx, storedName)
	if errors.Is(err, sessions.ErrSessionNotFound) {
		m.pruneIdle(storedName)
		return nil
	}
	if err != nil {
		slog.Warn("conversation_expire_metadata_failed", "session", storedName, "error", err)
		return fmt.Errorf("inspect session %s: %w", storedName, err)
	}
	if m.now().Sub(fresh.LastUsed) <= ttl {
		return nil
	}

	// Re-check TTL once more before deleting in case SetTTL ran during GetMetadata.
	ttl = m.TTL()
	if ttl <= 0 || m.now().Sub(fresh.LastUsed) <= ttl {
		return nil
	}

	// Delete also atomically refuses any live cross-process lease with ErrSessionInUse.
	err = m.store.Delete(ctx, storedName)
	if errors.Is(err, sessions.ErrSessionInUse) {
		return nil
	}
	if err != nil && !errors.Is(err, sessions.ErrSessionNotFound) {
		slog.Warn("conversation_expire_session_failed", "session", storedName, "error", err)
		return fmt.Errorf("expire session %s: %w", storedName, err)
	}
	m.pruneIdle(storedName)
	return nil
}
