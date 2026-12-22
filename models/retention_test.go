package models

import (
	"context"
	"strings"
	"testing"
	"time"
)

// The tests purge one room at a time: PurgeBefore spans every room, and the
// dev database may hold someone's real month-old history.

const retentionDays = 30

func retentionCutoff() time.Time { return time.Now().AddDate(0, 0, -retentionDays) }

func ageRows(t *testing.T, s *Store, table string, days int, ids ...string) {
	t.Helper()
	if _, err := s.pool.Exec(context.Background(),
		`UPDATE `+table+` SET created_at = now() - make_interval(days => $1) WHERE id = ANY($2::uuid[])`,
		days, ids); err != nil {
		t.Fatal(err)
	}
}

func mustExec(t *testing.T, s *Store, sql string, args ...any) {
	t.Helper()
	if _, err := s.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func rowCount(t *testing.T, s *Store, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := s.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func messageExists(t *testing.T, s *Store, id string) bool {
	t.Helper()
	return rowCount(t, s, `SELECT count(*) FROM messages WHERE id = $1`, id) == 1
}

func post(t *testing.T, s *Store, p CreateMessageParams) Message {
	t.Helper()
	m, err := s.CreateMessage(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func upload(t *testing.T, s *Store, roomID, uploaderID string) string {
	t.Helper()
	a, err := s.CreateAttachment(context.Background(), roomID, uploaderID, "f.txt", "text/plain", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	return a.ID
}

func TestPurgeThreadsWholeAndKeepsLiveOnes(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	r := mkRoom(t, s)
	ch := generalChannel(t, s, r.ID)
	alice, _ := mkParticipant(t, s, r.ID, "alice")
	bob, _ := mkParticipant(t, s, r.ID, "bob")
	base := CreateMessageParams{RoomID: r.ID, ChannelID: ch.ID, AuthorID: alice.ID}

	deadAtt := upload(t, s, r.ID, alice.ID)
	liveAtt := upload(t, s, r.ID, alice.ID)
	strayAtt := upload(t, s, r.ID, alice.ID)
	freshStray := upload(t, s, r.ID, alice.ID)
	avatarAtt := upload(t, s, r.ID, bob.ID)
	if _, err := s.SetAvatarAttachment(ctx, r.ID, bob.ID, &avatarAtt); err != nil {
		t.Fatal(err)
	}

	// dead thread: root and reply both past the cutoff, with every per-message row
	dp := base
	dp.Body, dp.MentionIDs, dp.AttachmentIDs = "old ask @bob", []string{bob.ID}, []string{deadAtt}
	deadRoot := post(t, s, dp)
	rp := base
	rp.ThreadRootID, rp.AuthorID, rp.Body = &deadRoot.ID, bob.ID, "old answer"
	deadReply := post(t, s, rp)
	mustExec(t, s, `INSERT INTO message_reactions (message_id, participant_id, emoji) VALUES ($1, $2, '👍')`, deadRoot.ID, bob.ID)
	mustExec(t, s, `INSERT INTO message_acks (message_id, participant_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, deadRoot.ID, bob.ID)
	mustExec(t, s, `INSERT INTO message_embeddings (message_id, embedding) VALUES ($1, array_fill(0.1::real, ARRAY[1536])::vector)`, deadRoot.ID)
	mustExec(t, s, `INSERT INTO thread_states (participant_id, root_id, muted) VALUES ($1, $2, true)`, bob.ID, deadRoot.ID)

	// live thread: an old root and old reply, kept whole by one recent reply
	lp := base
	lp.Body, lp.AttachmentIDs = "old root, recent reply", []string{liveAtt}
	liveRoot := post(t, s, lp)
	lr := base
	lr.ThreadRootID, lr.Body = &liveRoot.ID, "old reply"
	liveOldReply := post(t, s, lr)
	lr.Body = "recent reply"
	liveNewReply := post(t, s, lr)
	mustExec(t, s, `INSERT INTO message_reactions (message_id, participant_id, emoji) VALUES ($1, $2, '👀')`, liveRoot.ID, bob.ID)
	mustExec(t, s, `INSERT INTO thread_states (participant_id, root_id) VALUES ($1, $2)`, bob.ID, liveRoot.ID)

	sp := base
	sp.Body = "old standalone"
	oldAlone := post(t, s, sp)
	sp.Body = "recent standalone"
	newAlone := post(t, s, sp)

	ageRows(t, s, "messages", 40, deadRoot.ID, liveRoot.ID, oldAlone.ID)
	ageRows(t, s, "messages", 35, deadReply.ID, liveOldReply.ID)
	ageRows(t, s, "messages", 1, liveNewReply.ID)
	ageRows(t, s, "attachments", 41, deadAtt, liveAtt, strayAtt, avatarAtt)

	c := PurgeCounts{}
	if err := s.purgeRoom(ctx, r.ID, retentionCutoff(), c); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{deadRoot.ID, deadReply.ID, oldAlone.ID} {
		if messageExists(t, s, id) {
			t.Fatalf("message %s past the cutoff in a dead thread survived", id)
		}
	}
	for _, id := range []string{liveRoot.ID, liveOldReply.ID, liveNewReply.ID, newAlone.ID} {
		if !messageExists(t, s, id) {
			t.Fatalf("message %s of a live thread or recent post was deleted", id)
		}
	}
	if c["messages"] != 3 || c["mentions"] != 1 || c["message_reactions"] != 1 || c["message_embeddings"] != 1 ||
		c["message_attachments"] != 1 || c["thread_states"] != 1 || c["message_acks"] < 1 {
		t.Fatalf("counts: %v", c)
	}
	for _, q := range []string{
		`SELECT count(*) FROM mentions WHERE message_id = $1`,
		`SELECT count(*) FROM message_reactions WHERE message_id = $1`,
		`SELECT count(*) FROM message_acks WHERE message_id = $1`,
		`SELECT count(*) FROM message_embeddings WHERE message_id = $1`,
		`SELECT count(*) FROM thread_states WHERE root_id = $1`,
	} {
		if n := rowCount(t, s, q, deadRoot.ID); n != 0 {
			t.Fatalf("%s: %d rows left for the dead root", q, n)
		}
	}
	if rowCount(t, s, `SELECT count(*) FROM message_reactions WHERE message_id = $1`, liveRoot.ID) != 1 ||
		rowCount(t, s, `SELECT count(*) FROM thread_states WHERE root_id = $1`, liveRoot.ID) != 1 {
		t.Fatal("the live thread lost its reactions or thread state")
	}

	// uploads: the dead thread's and a stale stray go; one a live message,
	// an avatar or a fresh composer still holds stays
	if c["attachments"] != 2 {
		t.Fatalf("attachments deleted: %d, want 2", c["attachments"])
	}
	for id, want := range map[string]int{deadAtt: 0, strayAtt: 0, liveAtt: 1, avatarAtt: 1, freshStray: 1} {
		if n := rowCount(t, s, `SELECT count(*) FROM attachments WHERE id = $1`, id); n != want {
			t.Fatalf("attachment %s: %d rows, want %d", id, n, want)
		}
	}

	// structure stays
	if rowCount(t, s, `SELECT count(*) FROM participants WHERE room_id = $1`, r.ID) != 2 ||
		rowCount(t, s, `SELECT count(*) FROM channels WHERE id = $1`, ch.ID) != 1 ||
		rowCount(t, s, `SELECT count(*) FROM channel_members WHERE channel_id = $1`, ch.ID) == 0 {
		t.Fatal("room structure was touched")
	}

	// a second run finds nothing
	again := PurgeCounts{}
	if err := s.purgeRoom(ctx, r.ID, retentionCutoff(), again); err != nil {
		t.Fatal(err)
	}
	for table, n := range again {
		if n != 0 {
			t.Fatalf("second run deleted %d from %s", n, table)
		}
	}
}

func TestPurgeEventsAndLogs(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	r := mkRoom(t, s)
	ch := generalChannel(t, s, r.ID)
	alice, _ := mkParticipant(t, s, r.ID, "alice")
	bob, _ := mkParticipant(t, s, r.ID, "bob")

	// a mention gives bob a delivery receipt on the old event
	post(t, s, CreateMessageParams{RoomID: r.ID, ChannelID: ch.ID, AuthorID: alice.ID, Body: "@bob old", MentionIDs: []string{bob.ID}})
	tag, err := s.pool.Exec(ctx, `UPDATE events SET created_at = now() - interval '40 days' WHERE room_id = $1`, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	oldEvents := tag.RowsAffected()
	oldReceipts := rowCount(t, s, `SELECT count(*) FROM deliveries WHERE room_id = $1`, r.ID)
	if oldEvents == 0 || oldReceipts == 0 {
		t.Fatalf("setup: %d events, %d receipts", oldEvents, oldReceipts)
	}
	post(t, s, CreateMessageParams{RoomID: r.ID, ChannelID: ch.ID, AuthorID: alice.ID, Body: "@bob new", MentionIDs: []string{bob.ID}})
	newSeq, err := s.LatestSeq(ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}

	mustExec(t, s, `INSERT INTO webhook_jobs (room_id, event_seq, participant_id, reason, state, created_at)
		 VALUES ($1, 1, $2, 'mention', 'sent', now() - interval '40 days'), ($1, $3, $2, 'mention', 'pending', now())`,
		r.ID, bob.ID, newSeq)
	mustExec(t, s, `INSERT INTO capability_calls (room_id, name, target_id, caller_id, args, state, timeout_secs, expires_at, created_at)
		 VALUES ($1, 'old', $2, $3, '{}', 'done', 30, now(), now() - interval '40 days'),
		        ($1, 'stuck', $2, $3, '{}', 'pending', 30, now(), now() - interval '40 days')`,
		r.ID, bob.ID, alice.ID)
	mustExec(t, s, `INSERT INTO reminders (room_id, participant_id, text, schedule, kind, next_fire_at, updated_at, created_at)
		 VALUES ($1, $2, 'done', 'in 1m', 'once', NULL, now() - interval '40 days', now() - interval '40 days'),
		        ($1, $2, 'pending', 'every 60d', 'every', now() + interval '1 day', now() - interval '40 days', now() - interval '40 days')`,
		r.ID, bob.ID)

	c := PurgeCounts{}
	if err := s.purgeRoom(ctx, r.ID, retentionCutoff(), c); err != nil {
		t.Fatal(err)
	}
	if c["events"] != oldEvents || c["deliveries"] != int64(oldReceipts) {
		t.Fatalf("events %d (want %d), deliveries %d (want %d)", c["events"], oldEvents, c["deliveries"], oldReceipts)
	}
	if c["webhook_jobs"] != 1 || c["capability_calls"] != 1 || c["reminders"] != 1 {
		t.Fatalf("log counts: %v", c)
	}
	if rowCount(t, s, `SELECT count(*) FROM deliveries WHERE room_id = $1 AND event_seq = $2`, r.ID, newSeq) != 1 {
		t.Fatal("the recent event's receipt was deleted")
	}
	if rowCount(t, s, `SELECT count(*) FROM reminders WHERE room_id = $1 AND next_fire_at IS NOT NULL`, r.ID) != 1 ||
		rowCount(t, s, `SELECT count(*) FROM capability_calls WHERE room_id = $1 AND state = 'pending'`, r.ID) != 1 {
		t.Fatal("a pending reminder or call was deleted")
	}
}

// A poller whose cursor predates the oldest kept event resumes at the oldest
// kept event: ListEvents reads seq > cursor, and seqs are never reused.
func TestPurgedEventsKeepStaleCursorsWorking(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	r := mkRoom(t, s)
	ch := generalChannel(t, s, r.ID)
	alice, _ := mkParticipant(t, s, r.ID, "alice")

	stale, err := s.LatestSeq(ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	post(t, s, CreateMessageParams{RoomID: r.ID, ChannelID: ch.ID, AuthorID: alice.ID, Body: "old"})
	if _, err := s.pool.Exec(ctx, `UPDATE events SET created_at = now() - interval '40 days' WHERE room_id = $1`, r.ID); err != nil {
		t.Fatal(err)
	}
	kept := post(t, s, CreateMessageParams{RoomID: r.ID, ChannelID: ch.ID, AuthorID: alice.ID, Body: "new"})
	if err := s.purgeRoom(ctx, r.ID, retentionCutoff(), PurgeCounts{}); err != nil {
		t.Fatal(err)
	}

	for _, cursor := range []int64{0, stale} {
		evs, err := s.ListEvents(ctx, r.ID, cursor, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(evs) != 1 || evs[0].Type != "message.created" || !strings.Contains(string(evs[0].Payload), kept.ID) {
			t.Fatalf("cursor %d: got %d events, want only the kept message", cursor, len(evs))
		}
	}

	// a room whose every event is purged still serves the next one to an old cursor
	if _, err := s.pool.Exec(ctx, `UPDATE events SET created_at = now() - interval '40 days' WHERE room_id = $1`, r.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.purgeRoom(ctx, r.ID, retentionCutoff(), PurgeCounts{}); err != nil {
		t.Fatal(err)
	}
	next := post(t, s, CreateMessageParams{RoomID: r.ID, ChannelID: ch.ID, AuthorID: alice.ID, Body: "after"})
	evs, err := s.ListEvents(ctx, r.ID, stale, 100)
	if err != nil || len(evs) != 1 || !strings.Contains(string(evs[0].Payload), next.ID) {
		t.Fatalf("after a full purge: %v %d events", err, len(evs))
	}
}

// More than one batch of rows loops until the backlog is gone. The rows are
// not pending embedding, or the oldest-first embeddings claim of a concurrent
// test would pick them up.
func TestPurgeLoopsPastOneBatch(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	r := mkRoom(t, s)
	ch := generalChannel(t, s, r.ID)
	alice, _ := mkParticipant(t, s, r.ID, "alice")
	const n = RetentionBatch*2 + 500
	mustExec(t, s, `INSERT INTO messages (room_id, channel_id, author_id, body, created_at, embed_status)
		 SELECT $1, $2, $3, 'bulk ' || i, now() - interval '40 days', 'done' FROM generate_series(1, $4) i`,
		r.ID, ch.ID, alice.ID, n)
	mustExec(t, s, `INSERT INTO events (room_id, type, payload, created_at)
		 SELECT $1, 'bulk', '{}', now() - interval '40 days' FROM generate_series(1, $2)`, r.ID, n)
	c := PurgeCounts{}
	if err := s.purgeRoom(ctx, r.ID, retentionCutoff(), c); err != nil {
		t.Fatal(err)
	}
	if c["messages"] != n || c["events"] < n {
		t.Fatalf("counts: %v, want %d messages and at least %d events", c, n, n)
	}
	if left := rowCount(t, s, `SELECT count(*) FROM messages WHERE room_id = $1 AND body LIKE 'bulk %'`, r.ID); left != 0 {
		t.Fatalf("%d bulk messages left", left)
	}
}
