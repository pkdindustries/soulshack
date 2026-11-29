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
// It serializes concurrent sweeps with sweepMu without blocking Conversation.open or
// SetTTL across SQLite I/O, collects per-session errors without aborting remaining
// expirations, and prunes idle metadata in O(1) per deleted session.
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
		active, seq := m.snapshotForExpire(metadata.Name)
		if active {
			continue
		}
		// Delete atomically refuses a live lease with ErrSessionInUse.
		err := m.store.Delete(ctx, metadata.Name)
		if errors.Is(err, sessions.ErrSessionInUse) {
			continue
		}
		if err != nil && !errors.Is(err, sessions.ErrSessionNotFound) {
			slog.Warn("conversation_expire_session_failed", "session", metadata.Name, "error", err)
			errs = append(errs, fmt.Errorf("expire session %s: %w", metadata.Name, err))
			continue
		}
		m.pruneIdle(metadata.Name, seq)
	}
	return errors.Join(errs...)
}
