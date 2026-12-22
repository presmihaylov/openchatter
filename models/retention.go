package models

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// RetentionBatch bounds the rows one purge statement deletes, so a run never
// holds a room's lock or a table's row locks for long.
const RetentionBatch = 1000

// PurgeCounts is the rows one retention run deleted, keyed by table.
type PurgeCounts map[string]int64

// PurgeBefore deletes chat history older than cutoff in every room: whole
// threads whose newest message is older, their per-message rows, uploads no
// message or avatar uses any more, events with their receipts and webhook
// jobs, finished capability calls and completed reminders. Rooms, channels,
// members, agents and settings stay.
func (s *Store) PurgeBefore(ctx context.Context, cutoff time.Time) (PurgeCounts, error) {
	rows, err := s.pool.Query(ctx, `SELECT id FROM rooms ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	roomIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	c := PurgeCounts{}
	for _, id := range roomIDs {
		if err := s.purgeRoom(ctx, id, cutoff, c); err != nil {
			return c, fmt.Errorf("room %s: %w", id, err)
		}
	}
	return c, nil
}

func (s *Store) purgeRoom(ctx context.Context, roomID string, cutoff time.Time, c PurgeCounts) error {
	steps := []func() (int64, error){
		func() (int64, error) { return s.purgeThreads(ctx, roomID, cutoff, c) },
		// after the threads, so the uploads they held are unreferenced now
		func() (int64, error) { return s.purgeAttachments(ctx, roomID, cutoff, c) },
		func() (int64, error) {
			return s.purgeBatch(ctx, c, "webhook_jobs",
				`DELETE FROM webhook_jobs WHERE id IN (
				   SELECT id FROM webhook_jobs WHERE room_id = $1 AND created_at < $2 LIMIT $3)`, roomID, cutoff)
		},
		func() (int64, error) { return s.purgeEvents(ctx, roomID, cutoff, c) },
		func() (int64, error) {
			return s.purgeBatch(ctx, c, "capability_calls",
				`DELETE FROM capability_calls WHERE id IN (
				   SELECT id FROM capability_calls
				   WHERE room_id = $1 AND created_at < $2 AND state <> 'pending' LIMIT $3)`, roomID, cutoff)
		},
		// a NULL next_fire_at is a reminder that will never fire again
		func() (int64, error) {
			return s.purgeBatch(ctx, c, "reminders",
				`DELETE FROM reminders WHERE id IN (
				   SELECT id FROM reminders
				   WHERE room_id = $1 AND next_fire_at IS NULL AND updated_at < $2 LIMIT $3)`, roomID, cutoff)
		},
	}
	for _, step := range steps {
		for {
			n, err := step()
			if err != nil {
				return err
			}
			if n < RetentionBatch {
				break
			}
		}
	}
	return nil
}

// purgeBatch runs one bounded DELETE taking ($1 room, $2 cutoff, $3 limit).
func (s *Store) purgeBatch(ctx context.Context, c PurgeCounts, table, sql, roomID string, cutoff time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, sql, roomID, cutoff, RetentionBatch)
	if err != nil {
		return 0, fmt.Errorf("purge %s: %w", table, err)
	}
	c[table] += tag.RowsAffected()
	return tag.RowsAffected(), nil
}

// purgeThreads deletes about one batch of messages, whole threads only. It
// holds the room's event lock, which every message insert takes first, so no
// reply can land in a thread between the "is it dead" check and the delete.
// Returns the messages deleted.
func (s *Store) purgeThreads(ctx context.Context, roomID string, cutoff time.Time, c PurgeCounts) (int64, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if err := lockRoomEvents(ctx, tx, roomID); err != nil {
		return 0, err
	}
	// a thread is dead when its root and every reply predate the cutoff
	rows, err := tx.Query(ctx,
		`SELECT r.id, 1 + (SELECT count(*) FROM messages x WHERE x.thread_root_id = r.id)
		 FROM messages r
		 WHERE r.room_id = $1 AND r.thread_root_id IS NULL AND r.created_at < $2
		   AND NOT EXISTS (SELECT 1 FROM messages x WHERE x.thread_root_id = r.id AND x.created_at >= $2)
		 ORDER BY r.created_at
		 LIMIT $3`,
		roomID, cutoff, RetentionBatch)
	if err != nil {
		return 0, err
	}
	roots := []string{}
	var size int64
	for rows.Next() {
		var id string
		var n int64
		if err := rows.Scan(&id, &n); err != nil {
			rows.Close()
			return 0, err
		}
		// whole threads only, so a batch may overshoot by one long thread
		if size >= RetentionBatch {
			continue
		}
		roots = append(roots, id)
		size += n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(roots) == 0 {
		return 0, nil
	}

	const doomed = `SELECT id FROM messages WHERE id = ANY($1::uuid[]) OR thread_root_id = ANY($1::uuid[])`
	// children first, then replies, then roots: the cascades exist, but explicit
	// deletes keep each statement bounded and every table counted
	deletes := []struct{ table, sql string }{
		{"message_embeddings", `DELETE FROM message_embeddings WHERE message_id IN (` + doomed + `)`},
		{"message_reactions", `DELETE FROM message_reactions WHERE message_id IN (` + doomed + `)`},
		{"message_acks", `DELETE FROM message_acks WHERE message_id IN (` + doomed + `)`},
		{"mentions", `DELETE FROM mentions WHERE message_id IN (` + doomed + `)`},
		{"message_attachments", `DELETE FROM message_attachments WHERE message_id IN (` + doomed + `)`},
		{"thread_states", `DELETE FROM thread_states WHERE root_id IN (` + doomed + `)`},
		{"messages", `DELETE FROM messages WHERE thread_root_id = ANY($1::uuid[])`},
		{"messages", `DELETE FROM messages WHERE id = ANY($1::uuid[])`},
	}
	var deleted int64
	for _, d := range deletes {
		tag, err := tx.Exec(ctx, d.sql, roots)
		if err != nil {
			return 0, fmt.Errorf("purge %s: %w", d.table, err)
		}
		c[d.table] += tag.RowsAffected()
		if d.table == "messages" {
			deleted += tag.RowsAffected()
		}
	}
	return deleted, tx.Commit(ctx)
}

// purgeAttachments deletes old uploads nothing points at any more. Under the
// room's event lock, since a post attaches uploads by id inside that lock.
func (s *Store) purgeAttachments(ctx context.Context, roomID string, cutoff time.Time, c PurgeCounts) (int64, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if err := lockRoomEvents(ctx, tx, roomID); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx,
		`DELETE FROM attachments WHERE id IN (
		   SELECT a.id FROM attachments a
		   WHERE a.room_id = $1 AND a.created_at < $2
		     AND NOT EXISTS (SELECT 1 FROM message_attachments ma WHERE ma.attachment_id = a.id)
		     AND NOT EXISTS (SELECT 1 FROM participants pt WHERE pt.avatar_attachment_id = a.id)
		     AND NOT EXISTS (SELECT 1 FROM rooms rm WHERE rm.avatar_attachment_id = a.id)
		   LIMIT $3)`,
		roomID, cutoff, RetentionBatch)
	if err != nil {
		return 0, fmt.Errorf("purge attachments: %w", err)
	}
	c["attachments"] += tag.RowsAffected()
	return tag.RowsAffected(), tx.Commit(ctx)
}

// purgeEvents deletes one batch of old events and their delivery receipts.
// Safe for pollers: ListEvents reads seq > cursor, so a cursor older than the
// oldest kept event simply resumes at the oldest kept event.
func (s *Store) purgeEvents(ctx context.Context, roomID string, cutoff time.Time, c PurgeCounts) (int64, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx,
		`SELECT seq FROM events WHERE room_id = $1 AND created_at < $2 ORDER BY seq LIMIT $3`,
		roomID, cutoff, RetentionBatch)
	if err != nil {
		return 0, err
	}
	seqs, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	if len(seqs) == 0 {
		return 0, nil
	}
	tag, err := tx.Exec(ctx, `DELETE FROM deliveries WHERE room_id = $1 AND event_seq = ANY($2::bigint[])`, roomID, seqs)
	if err != nil {
		return 0, fmt.Errorf("purge deliveries: %w", err)
	}
	c["deliveries"] += tag.RowsAffected()
	tag, err = tx.Exec(ctx, `DELETE FROM events WHERE room_id = $1 AND seq = ANY($2::bigint[])`, roomID, seqs)
	if err != nil {
		return 0, fmt.Errorf("purge events: %w", err)
	}
	c["events"] += tag.RowsAffected()
	return tag.RowsAffected(), tx.Commit(ctx)
}
