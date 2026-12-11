package ingest

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/quick"
	"time"

	"github.com/maxghenis/openmessage/internal/storage/sqlite"
)

// Property tests for the id-space repair over random damage: re-served
// duplicates, misfiled rows, and remote ids that collide across the two
// device id spaces, with reactions, snapshot fences, attachments, intents and
// read cursors scattered over every row.

var (
	repairPropertyPeers  = []string{"+15550000001", "+15550000002", "+15550000003"}
	repairPropertyBodies = []string{"hi", "lunch?", "see you"}
)

// repairRowSeed is one stored message. Conversation 0-2 is peer i's thread,
// 3 a peerless thread minted in the window. Sender -1 is outgoing.
type repairRowSeed struct {
	Conversation, Sender, Body, Occurred, Remote int
}

type repairDamageScenario struct {
	Older, Window   []repairRowSeed
	Snapshots       map[int]repairSnapshotSeed // row -> the embedded reaction snapshot stored on it
	Attachments     map[int]bool               // row -> downloaded
	ReactionIntents []int
	ReceiptIntents  []int
	Cursors         map[[2]int]int         // (device, conversation) -> row, or -1 for a cursor naming no message
	Sends           map[int]repairSendSeed // row -> the send naming it as its local copy
}

// repairSnapshotSeed is a row's reactions as a Google embedded snapshot at
// Fence leaves them: listed reactors active at Fence, and reactors an earlier
// or this snapshot dropped removed at or below it.
type repairSnapshotSeed struct {
	Fence     int64
	Reactions map[int]repairReactionSeed
}

type repairReactionSeed struct {
	Active      bool
	SourceSeqMS int64
}

type repairSendSeed struct {
	State sqlite.OutboxState
	Kind  string
}

// repairOpenSendStates still need the send's local row; the other states are
// terminal.
var repairOpenSendStates = map[sqlite.OutboxState]bool{
	sqlite.OutboxQueued: true, sqlite.OutboxUncertain: true, sqlite.OutboxStoreFailed: true,
}

func (repairDamageScenario) Generate(r *rand.Rand, _ int) reflect.Value {
	scenario := repairDamageScenario{
		Snapshots:   map[int]repairSnapshotSeed{},
		Attachments: map[int]bool{},
		Cursors:     map[[2]int]int{},
		Sends:       map[int]repairSendSeed{},
	}
	// Google message ids are the phone's row ids. Older rows come from the
	// old phone and window rows from the new one, so an id is unique within
	// each space, and both draw from one small range so that they collide
	// across spaces, as re-keyed ids do. Within one conversation the stored
	// natural key keeps ids unique across spaces too.
	used := map[[2]int]bool{} // (space, remote) and (-1-conversation, remote)
	remote := func(space, conversation int) int {
		free := func(candidate int) bool {
			if used[[2]int{space, candidate}] || used[[2]int{-1 - conversation, candidate}] {
				return false
			}
			used[[2]int{space, candidate}] = true
			used[[2]int{-1 - conversation, candidate}] = true
			return true
		}
		for range 8 {
			if candidate := 1 + r.Intn(6); free(candidate) {
				return candidate
			}
		}
		for candidate := 100; ; candidate++ {
			if free(candidate) {
				return candidate
			}
		}
	}
	for conversation := range repairPropertyPeers {
		for range 1 + r.Intn(2) {
			sender := conversation
			if r.Intn(4) == 0 {
				sender = -1
			}
			scenario.Older = append(scenario.Older, repairRowSeed{
				Conversation: conversation, Sender: sender, Body: r.Intn(len(repairPropertyBodies)),
				Occurred: r.Intn(3), Remote: remote(0, conversation),
			})
		}
	}
	for range 1 + r.Intn(6) {
		conversation := r.Intn(4)
		row := repairRowSeed{Conversation: conversation, Body: r.Intn(len(repairPropertyBodies)), Occurred: r.Intn(3)}
		switch roll := r.Intn(10); {
		case roll < 6 && conversation < 3:
			row.Sender = conversation
		case roll < 9:
			row.Sender = r.Intn(len(repairPropertyPeers))
		default:
			row.Sender = -1
		}
		if r.Intn(2) == 0 {
			// A re-served copy of a stored message.
			all := append(append([]repairRowSeed{}, scenario.Older...), scenario.Window...)
			source := all[r.Intn(len(all))]
			row.Sender, row.Body, row.Occurred = source.Sender, source.Body, source.Occurred
		}
		row.Remote = remote(1, conversation)
		scenario.Window = append(scenario.Window, row)
	}
	rows := len(scenario.Older) + len(scenario.Window)
	for row := range rows {
		if r.Intn(3) == 0 {
			snapshot := repairSnapshotSeed{Fence: 1 + int64(r.Intn(3)), Reactions: map[int]repairReactionSeed{}}
			for reactor := range 2 {
				switch r.Intn(3) {
				case 0:
					snapshot.Reactions[reactor] = repairReactionSeed{Active: true, SourceSeqMS: snapshot.Fence}
				case 1:
					snapshot.Reactions[reactor] = repairReactionSeed{SourceSeqMS: 1 + int64(r.Intn(int(snapshot.Fence)))}
				}
			}
			scenario.Snapshots[row] = snapshot
		}
		if r.Intn(5) == 0 {
			scenario.Attachments[row] = r.Intn(2) == 0
		}
	}
	for range r.Intn(4) {
		scenario.ReactionIntents = append(scenario.ReactionIntents, r.Intn(rows))
	}
	for range r.Intn(3) {
		scenario.ReceiptIntents = append(scenario.ReceiptIntents, r.Intn(rows))
	}
	all := append(append([]repairRowSeed{}, scenario.Older...), scenario.Window...)
	for device := range 2 {
		for conversation := range 4 {
			if r.Intn(3) != 0 {
				continue
			}
			var members []int
			for index, row := range all {
				if row.Conversation == conversation {
					members = append(members, index)
				}
			}
			switch {
			case len(members) > 0 && r.Intn(5) != 0:
				scenario.Cursors[[2]int{device, conversation}] = members[r.Intn(len(members))]
			default:
				scenario.Cursors[[2]int{device, conversation}] = -1
			}
		}
	}
	for row := range rows {
		if r.Intn(8) == 0 {
			states := []sqlite.OutboxState{
				sqlite.OutboxQueued, sqlite.OutboxUncertain, sqlite.OutboxStoreFailed,
				sqlite.OutboxConfirmed, sqlite.OutboxRejected, sqlite.OutboxCanceled,
			}
			scenario.Sends[row] = repairSendSeed{State: states[r.Intn(len(states))], Kind: []string{"text", "media"}[r.Intn(2)]}
		}
	}
	return reflect.ValueOf(scenario)
}

// repairDamageState is every row the repair may rewrite.
type repairDamageState struct {
	Messages    map[string]repairMessageRow
	Reactions   map[[2]string]repairReactionRow // (message, reactor)
	Fences      map[string]int64
	Attachments map[string]string // message -> state (ordinal 0)
	Intents     map[string][2]string
	Cursors     map[[2]string]string // (device, conversation) -> message, "" for none
	Sends       map[string][3]string // outbox_id -> (local message, conversation, state)
	Threads     map[string]bool      // conversation ids
}

type repairReactionRow struct {
	OccurredAtMS, SourceSeqMS int64
	State, ConversationID     string
}

type repairMessageRow struct {
	ConversationID, Content string
}

func readRepairDamageStateDB(t *testing.T, database *sql.DB) repairDamageState {
	t.Helper()
	state := repairDamageState{
		Messages:    map[string]repairMessageRow{},
		Reactions:   map[[2]string]repairReactionRow{},
		Fences:      map[string]int64{},
		Attachments: map[string]string{},
		Intents:     map[string][2]string{},
		Cursors:     map[[2]string]string{},
		Sends:       map[string][3]string{},
		Threads:     map[string]bool{},
	}
	query := func(statement string, each func(*sql.Rows) error) {
		rows, err := database.Query(statement)
		if err != nil {
			t.Fatalf("snapshot %q: %v", statement, err)
		}
		defer rows.Close()
		for rows.Next() {
			if err := each(rows); err != nil {
				t.Fatalf("scan snapshot %q: %v", statement, err)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate snapshot %q: %v", statement, err)
		}
	}
	query(`SELECT message_id, conversation_id, direction || '|' || COALESCE(sender_identity_id, '') || '|' ||
			occurred_at_ms || '|' || body FROM messages`, func(rows *sql.Rows) error {
		var id string
		var row repairMessageRow
		err := rows.Scan(&id, &row.ConversationID, &row.Content)
		state.Messages[id] = row
		return err
	})
	query(`SELECT message_id, reactor_key, occurred_at_ms, source_seq_ms, state, conversation_id FROM reactions`, func(rows *sql.Rows) error {
		var message, reactor string
		var row repairReactionRow
		err := rows.Scan(&message, &reactor, &row.OccurredAtMS, &row.SourceSeqMS, &row.State, &row.ConversationID)
		state.Reactions[[2]string{message, reactor}] = row
		return err
	})
	query(`SELECT message_id, source_seq_ms FROM reaction_snapshot_fences`, func(rows *sql.Rows) error {
		var message string
		var seq int64
		err := rows.Scan(&message, &seq)
		state.Fences[message] = seq
		return err
	})
	query(`SELECT message_id, state FROM message_attachments`, func(rows *sql.Rows) error {
		var message, attachmentState string
		err := rows.Scan(&message, &attachmentState)
		state.Attachments[message] = attachmentState
		return err
	})
	query(`SELECT o.outbox_id, COALESCE(r.target_message_id, p.last_read_message_id), o.conversation_id
		FROM outbox AS o
		LEFT JOIN outbox_reactions AS r ON r.outbox_id = o.outbox_id
		LEFT JOIN outbox_read_receipts AS p ON p.outbox_id = o.outbox_id
		WHERE o.kind IN ('reaction', 'read')`, func(rows *sql.Rows) error {
		var outboxID, target, conversation string
		err := rows.Scan(&outboxID, &target, &conversation)
		state.Intents[outboxID] = [2]string{target, conversation}
		return err
	})
	query(`SELECT device_id, conversation_id, COALESCE(last_read_message_id, '') FROM read_cursors`, func(rows *sql.Rows) error {
		var device, conversation, message string
		err := rows.Scan(&device, &conversation, &message)
		state.Cursors[[2]string{device, conversation}] = message
		return err
	})
	query(`SELECT outbox_id, local_message_id, conversation_id, state FROM outbox WHERE local_message_id IS NOT NULL`, func(rows *sql.Rows) error {
		var outboxID string
		var send [3]string
		err := rows.Scan(&outboxID, &send[0], &send[1], &send[2])
		state.Sends[outboxID] = send
		return err
	})
	query(`SELECT conversation_id FROM conversations`, func(rows *sql.Rows) error {
		var conversation string
		err := rows.Scan(&conversation)
		state.Threads[conversation] = true
		return err
	})
	return state
}

// resetRepairDamage clears what a scenario seeds and a repair writes, keeping
// the account, identities and device. The inspector connection doesn't
// enforce foreign keys, so each table is cleared explicitly.
func resetRepairDamageDB(t *testing.T, database *sql.DB) {
	t.Helper()
	for _, table := range []string{
		"outbox_reactions", "outbox_read_receipts", "outbox", "read_cursors", "reactions",
		"reaction_snapshot_fences", "message_attachments", "messages", "conversation_participants", "conversations",
	} {
		if _, err := database.Exec("DELETE FROM " + table); err != nil {
			t.Fatalf("reset %s: %v", table, err)
		}
	}
}

// openRepairSeeder opens a seeding connection that skips the fsync SQLite's
// default synchronous=FULL makes on every commit; a test store needn't
// survive power loss, and the property seeds thousands of rows.
func openRepairSeeder(t *testing.T, path string) *sql.DB {
	t.Helper()
	database := i01OpenInspector(t, path)
	if _, err := database.Exec(`PRAGMA synchronous = OFF`); err != nil {
		_ = database.Close()
		t.Fatalf("seeder synchronous: %v", err)
	}
	return database
}

func seedRepairDamageDB(t *testing.T, database *sql.DB, fixture repairMergeFixture, scenario repairDamageScenario) {
	t.Helper()
	harness := fixture.harness
	before := repairWindowMS - 10_000_000
	inWindow := repairWindowMS + 5_000
	self := repairSeedIdentity(t, harness, idsSelfNumber, "Max Ghenis", true)
	peers := make([]sqlite.Identity, len(repairPropertyPeers))
	threads := make([]sqlite.Conversation, 0, 4)
	for index, number := range repairPropertyPeers {
		peers[index] = repairSeedIdentity(t, harness, number, "", false)
		threads = append(threads, repairSeedConversation(t, harness, strconv.Itoa(1000+index), "peer "+strconv.Itoa(index),
			sqlite.ConversationKindDirect, before, peers[index], self))
	}
	threads = append(threads, repairSeedConversation(t, harness, "2000", "", sqlite.ConversationKindDirect, inWindow))

	rows := make([]sqlite.Message, 0, len(scenario.Older)+len(scenario.Window))
	seed := func(row repairRowSeed, createdMS int64) {
		var sender *sqlite.Identity
		if row.Sender >= 0 {
			sender = &peers[row.Sender]
		}
		occurredMS := before - 5_000_000 + int64(row.Occurred)*1_000
		rows = append(rows, repairSeedMessage(t, harness, threads[row.Conversation], strconv.Itoa(row.Remote), sender,
			repairPropertyBodies[row.Body], occurredMS, createdMS))
	}
	for index, row := range scenario.Older {
		seed(row, before+int64(index))
	}
	for index, row := range scenario.Window {
		seed(row, inWindow+int64(index))
	}

	exec := func(statement string, arguments ...any) {
		if _, err := database.Exec(statement, arguments...); err != nil {
			t.Fatalf("seed (%s): %v", statement, err)
		}
	}
	nowMS := i01TestTime.UnixMilli()
	for row, snapshot := range scenario.Snapshots {
		message := rows[row]
		exec(`INSERT INTO reaction_snapshot_fences (message_id, source_seq_ms, updated_at_ms) VALUES (?, ?, ?)`,
			message.MessageID, snapshot.Fence, nowMS)
		for reactor, reaction := range snapshot.Reactions {
			state := "removed"
			if reaction.Active {
				state = "active"
			}
			// Each row gets its own write time, as snapshot writes do.
			exec(`INSERT INTO reactions (
					message_id, reactor_key, account_id, conversation_id, reactor_identity_id, reactor_is_self,
					reactor_label, emoji, state, occurred_at_ms, source_seq_ms, created_at_ms, updated_at_ms
				) VALUES (?, ?, ?, ?, NULL, 0, 'peer', '👍', ?, ?, ?, ?, ?)`,
				message.MessageID, "reactor-"+strconv.Itoa(reactor), i01AccountID, message.ConversationID,
				state, nowMS+1+int64(2*row+reactor), reaction.SourceSeqMS, nowMS, nowMS)
		}
	}
	for row, downloaded := range scenario.Attachments {
		state, hash := "pending", any(nil)
		if downloaded {
			state, hash = "downloaded", strings.Repeat("ab", 32)
		}
		exec(`INSERT INTO message_attachments (
				message_id, ordinal, remote_id, remote_ref, filename, mime, size_bytes,
				state, blob_hash, last_error, created_at_ms, updated_at_ms
			) VALUES (?, 0, 'media', x'', 'photo.png', 'image/png', 42, ?, ?, NULL, ?, ?)`,
			rows[row].MessageID, state, hash, nowMS, nowMS)
	}
	for index, row := range scenario.ReactionIntents {
		fixture.enqueueReaction(t, "property-react-"+strconv.Itoa(index), rows[row])
	}
	for index, row := range scenario.ReceiptIntents {
		fixture.enqueueReadReceipt(t, "property-read-"+strconv.Itoa(index), rows[row], nowMS+int64(index))
	}
	for row, send := range scenario.Sends {
		insertRepairSend(t, database, "property-send-"+strconv.Itoa(row), send.Kind, rows[row], send.State)
	}
	// Enqueueing a receipt moved a cursor; the scenario's cursors replace them.
	exec(`DELETE FROM read_cursors`)
	for key, row := range scenario.Cursors {
		device := "device-property-" + strconv.Itoa(key[0])
		if row >= 0 {
			fixture.setDeviceCursor(t, device, rows[row], nowMS)
			continue
		}
		fixture.setEmptyCursor(t, device, threads[key[1]].ConversationID)
	}
}

// Property (repair invariants): for any damage, the plan applies; afterwards
// foreign_key_check is clean, and with root(m) the survivor a delete step
// names for m (m itself when kept):
//   - a delete step's survivor is never deleted, and holds the deleted row's
//     exact content; kept rows keep their content and only deleted rows go;
//   - every intent targets root(its old target), inside its own conversation;
//   - reactions follow the copies' snapshots taken together: per (root,
//     reactor) the row with the largest (source_seq_ms, occurred_at_ms)
//     stays, tombstoned if still active below the group's largest fence, in
//     root's conversation; the largest fence stays;
//   - attachments keep one row per root, downloaded if any in the group was;
//   - every cursor naming a message survives, on root(that message), and a
//     cursor naming none survives unless the repair dropped its thread;
//   - an unfinished send's local message is neither deleted nor moved out of
//     the send's conversation;
//   - no conversation holds two copies of a window row's content, except a
//     copy an unfinished send pins;
//   - planning again finds nothing to do unless the first plan left a row in
//     place;
//   - after a later repair, run once nothing pins a row, every message's
//     content is on its survivor and each reactor's state still follows the
//     original snapshots of every copy either repair merged.
func TestGoogleIDSpaceRepairInvariantsProperty(t *testing.T) {
	cfg := repairPropertyConfig(t, 200, 40)
	scenarios := make([]repairDamageScenario, cfg.MaxCount)
	typ := reflect.TypeOf(repairDamageScenario{})
	for i := range scenarios {
		val, ok := quick.Value(typ, cfg.Rand)
		if !ok {
			t.Fatal("quick.Value(repairDamageScenario) failed")
		}
		scenarios[i] = val.Interface().(repairDamageScenario)
	}
	const shards = 4
	shardCoverages := make([]map[string]int, shards)
	t.Run("shards", func(t *testing.T) {
		for shard := 0; shard < shards; shard++ {
			shard := shard
			t.Run(fmt.Sprintf("shard-%d", shard), func(t *testing.T) {
				t.Parallel()
				cov := map[string]int{}
				shardCoverages[shard] = cov
				ctx := context.Background()
				fixture := newRepairMergeFixture(t)
				harness := fixture.harness
				seeder := openRepairSeeder(t, harness.path)
				seeder.SetMaxOpenConns(1)
				t.Cleanup(func() { _ = seeder.Close() })
				inspector := i01OpenInspector(t, harness.path)
				inspector.SetMaxOpenConns(1)
				t.Cleanup(func() { _ = inspector.Close() })

				runScenario := func(scenario repairDamageScenario) bool {
					coverage := cov
					resetRepairDamageDB(t, seeder)
					seedRepairDamageDB(t, seeder, fixture, scenario)
					before := readRepairDamageStateDB(t, inspector)
					windowRows := map[string]bool{}
					for _, row := range harness.mustListWindowRows(t) {
						windowRows[row] = true
					}
					options := IDSpaceRepairOptions{AccountID: i01AccountID, SinceMS: repairWindowMS, Now: func() time.Time { return i01TestTime }}
					report, err := PlanGoogleIDSpaceRepair(ctx, harness.store, harness.messages, options)
					if err != nil {
						t.Errorf("scenario %+v: plan: %v", scenario, err)
						return false
					}
					// The repair runs after every snapshot was written, as a real one
					// does. A tombstone stamped with the repair's time would then
					// outrank every stored reaction.
					appliedAt := i01TestTime.Add(time.Hour)
					if err := ApplyGoogleIDSpaceRepair(ctx, harness.store, report, appliedAt); err != nil {
						t.Errorf("scenario %+v: apply: %v\nplan %+v", scenario, err, report.Steps)
						return false
					}
					after := readRepairDamageStateDB(t, inspector)
					fixture.assertForeignKeysClean(t)
					fail := func(format string, arguments ...any) bool {
						t.Errorf("scenario %+v: %s\nsteps %+v", scenario, fmt.Sprintf(format, arguments...), report.Steps)
						return false
					}

					survivorOf := map[string]string{}
					for _, step := range report.Steps {
						if step.Op != "delete" {
							continue
						}
						survivorOf[step.MessageID] = step.SurvivorMessageID
						coverage["delete"]++
						// "duplicate of <id>..." names the row the planner matched; the
						// step's survivor differs when that row is itself deleted.
						if fields := strings.Fields(step.Reason); len(fields) > 2 && fields[2] != "content" &&
							strings.TrimSuffix(fields[2], ",") != step.SurvivorMessageID {
							coverage["delete through a survivor chain"]++
						}
						if strings.Contains(step.Reason, "same remote id") {
							coverage["remote id taken: same content"]++
						}
						if before.Messages[step.MessageID].ConversationID != before.Messages[step.SurvivorMessageID].ConversationID {
							coverage["delete across conversations"]++
						}
					}
					for _, group := range report.Groups {
						if strings.Contains(group.Detail, "for other content") {
							coverage["remote id taken: other content"]++
						}
					}
					root := func(messageID string) string {
						if survivor, deleted := survivorOf[messageID]; deleted {
							return survivor
						}
						return messageID
					}

					for messageID, row := range before.Messages {
						survivor, deleted := survivorOf[messageID]
						kept, exists := after.Messages[messageID]
						switch {
						case deleted && exists:
							return fail("deleted message %s still exists", messageID)
						case deleted:
							if _, alsoDeleted := survivorOf[survivor]; alsoDeleted {
								return fail("survivor %s of %s is itself deleted", survivor, messageID)
							}
							if after.Messages[survivor].Content != row.Content {
								return fail("survivor %s holds %q, deleted %s held %q", survivor, after.Messages[survivor].Content, messageID, row.Content)
							}
						case !exists:
							return fail("message %s vanished without a delete step", messageID)
						case kept.Content != row.Content:
							return fail("message %s content changed %q -> %q", messageID, row.Content, kept.Content)
						}
					}
					if len(after.Messages) != len(before.Messages)-len(survivorOf) {
						return fail("messages %d -> %d with %d deletes", len(before.Messages), len(after.Messages), len(survivorOf))
					}

					if len(after.Intents) != len(before.Intents) {
						return fail("intents %d -> %d", len(before.Intents), len(after.Intents))
					}
					for outboxID, intent := range before.Intents {
						got := after.Intents[outboxID]
						if got[0] != root(intent[0]) || got[1] != after.Messages[got[0]].ConversationID {
							return fail("intent %s = %v, want target %s in its conversation", outboxID, got, root(intent[0]))
						}
						if got[1] != intent[1] {
							coverage["intent changed conversation"]++
						}
						if root(intent[0]) != intent[0] {
							coverage["intent on a deleted duplicate"]++
						}
					}

					// Reactions and fences, from the copies' original snapshot rows: a
					// group is a root and the copies merged into it, and F its largest
					// fence. Each reactor keeps the group's row with the largest
					// (source_seq_ms, occurred_at_ms), whatever order the copies merged
					// in. A reactor still active below F is tombstoned at F, since no
					// snapshot at F listed it. One a snapshot at F lists stays active,
					// unless another copy holds a tombstone for it written later at F.
					wantFences := map[string]int64{}
					for message, seq := range before.Fences {
						wantFences[root(message)] = max(wantFences[root(message)], seq)
					}
					merged := map[string]bool{}
					for _, survivor := range survivorOf {
						merged[survivor] = true
					}
					wantReactions := map[[2]string]repairReactionRow{}
					for key, row := range before.Reactions {
						grouped := [2]string{root(key[0]), key[1]}
						best, seen := wantReactions[grouped]
						if seen {
							coverage["reaction groups merged"]++
						}
						if !seen || row.SourceSeqMS > best.SourceSeqMS ||
							(row.SourceSeqMS == best.SourceSeqMS && row.OccurredAtMS > best.OccurredAtMS) {
							wantReactions[grouped] = row
						}
					}
					for grouped, row := range wantReactions {
						if fence := wantFences[grouped[0]]; merged[grouped[0]] && row.State == "active" && row.SourceSeqMS < fence {
							// The merge infers this removal; it stamps the earliest time.
							row.State, row.OccurredAtMS, row.SourceSeqMS = "removed", 1, fence
							coverage["reaction tombstoned below the largest fence"]++
						} else if merged[grouped[0]] && row.State == "active" {
							coverage["reaction active at the largest fence"]++
						}
						row.ConversationID = after.Messages[grouped[0]].ConversationID
						wantReactions[grouped] = row
					}
					if !reflect.DeepEqual(after.Reactions, wantReactions) {
						return fail("reactions\n got %v\nwant %v", after.Reactions, wantReactions)
					}
					if !reflect.DeepEqual(after.Fences, wantFences) {
						return fail("fences\n got %v\nwant %v", after.Fences, wantFences)
					}
					wantAttachments := map[string]string{}
					for message, attachmentState := range before.Attachments {
						if wantAttachments[root(message)] != "downloaded" {
							wantAttachments[root(message)] = attachmentState
						}
					}
					if !reflect.DeepEqual(after.Attachments, wantAttachments) {
						return fail("attachments\n got %v\nwant %v", after.Attachments, wantAttachments)
					}
					wantCursors := map[[2]string]string{}
					for key, message := range before.Cursors {
						if message == "" {
							// A cursor naming no message goes with its thread when a
							// repair drops the emptied thread.
							if after.Threads[key[1]] {
								wantCursors[key] = ""
							} else {
								coverage["empty cursor dropped with its thread"]++
							}
							continue
						}
						wantCursors[key] = root(message)
						if root(message) != message {
							coverage["cursor on a deleted duplicate"]++
						}
					}
					if !reflect.DeepEqual(after.Cursors, wantCursors) {
						return fail("cursors\n got %v\nwant %v", after.Cursors, wantCursors)
					}
					if !reflect.DeepEqual(after.Sends, before.Sends) {
						return fail("sends changed\n got %v\nwant %v", after.Sends, before.Sends)
					}
					for outboxID, send := range after.Sends {
						if !repairOpenSendStates[sqlite.OutboxState(send[2])] {
							continue
						}
						coverage["open send"]++
						if row, kept := after.Messages[send[0]]; !kept || row.ConversationID != send[1] {
							return fail("open send %s lost its local message %s in %s", outboxID, send[0], send[1])
						}
					}

					again, err := PlanGoogleIDSpaceRepair(ctx, harness.store, harness.messages, options)
					if err != nil {
						return fail("second plan: %v", err)
					}
					// Duplicates are merged on the first pass: no conversation still
					// holds two copies of a window row's content, unless an unfinished
					// send pins one of them.
					pinned := map[string]bool{}
					for _, send := range before.Sends {
						if repairOpenSendStates[sqlite.OutboxState(send[2])] {
							pinned[send[0]] = true
						}
					}
					copies := map[[2]string]string{}
					for messageID, row := range after.Messages {
						key := [2]string{row.ConversationID, row.Content}
						if strings.HasSuffix(row.Content, "|") || pinned[messageID] {
							continue // the repair never matches a blank body on content
						}
						if other, seen := copies[key]; seen && (windowRows[messageID] || windowRows[other]) {
							return fail("conversation %s still holds %s and %s with content %q", row.ConversationID, other, messageID, row.Content)
						}
						copies[key] = messageID
					}
					// A row left in place (a cursor names it, or the target holds its
					// remote id) can leave its thread with senders that disagree, so the
					// next plan may route the thread again. Otherwise it finds nothing.
					leftInPlace := false
					for _, group := range report.Groups {
						leftInPlace = leftInPlace || strings.Contains(group.Detail, "left message")
					}
					if !leftInPlace && again.Moves+again.Deletes+again.Rebinds+again.Mints+again.Drops != 0 {
						return fail("second plan is not a no-op: %+v", again.Steps)
					}
					coverage["plan applied"]++

					// A later repair, once nothing pins a row any more: the devices read
					// on and the sends finish. Copies the first repair had to leave are
					// merged now, into survivors that may carry tombstones the first
					// repair inferred. A reactor's state must still follow the original
					// snapshots of every copy merged by either repair.
					for _, statement := range []string{
						`DELETE FROM read_cursors`,
						`UPDATE outbox SET state = 'confirmed' WHERE local_message_id IS NOT NULL`,
					} {
						if _, err := seeder.Exec(statement); err != nil {
							t.Fatalf("unpin rows (%s): %v", statement, err)
						}
					}
					later, err := PlanGoogleIDSpaceRepair(ctx, harness.store, harness.messages, options)
					if err != nil {
						return fail("later plan: %v", err)
					}
					if err := ApplyGoogleIDSpaceRepair(ctx, harness.store, later, appliedAt.Add(time.Hour)); err != nil {
						return fail("later apply: %v\nlater steps %+v", err, later.Steps)
					}
					final := readRepairDamageStateDB(t, inspector)
					fixture.assertForeignKeysClean(t)
					laterSurvivorOf := map[string]string{}
					for _, step := range later.Steps {
						if step.Op == "delete" {
							laterSurvivorOf[step.MessageID] = step.SurvivorMessageID
							coverage["later repair delete"]++
						}
					}
					finalRoot := func(messageID string) string {
						messageID = root(messageID)
						if survivor, deleted := laterSurvivorOf[messageID]; deleted {
							return survivor
						}
						return messageID
					}
					for messageID, row := range before.Messages {
						if kept, exists := final.Messages[finalRoot(messageID)]; !exists || kept.Content != row.Content {
							return fail("after the later repair, %s's content %q is not on its survivor %s", messageID, row.Content, finalRoot(messageID))
						}
					}
					finalFence := map[string]int64{}
					for message, seq := range before.Fences {
						finalFence[finalRoot(message)] = max(finalFence[finalRoot(message)], seq)
					}
					mergedByEither := map[string]bool{}
					for message := range before.Messages {
						if finalRoot(message) != message {
							mergedByEither[finalRoot(message)] = true
						}
					}
					best := map[[2]string]repairReactionRow{}
					for key, row := range before.Reactions {
						grouped := [2]string{finalRoot(key[0]), key[1]}
						if current, seen := best[grouped]; !seen || row.SourceSeqMS > current.SourceSeqMS ||
							(row.SourceSeqMS == current.SourceSeqMS && row.OccurredAtMS > current.OccurredAtMS) {
							best[grouped] = row
						}
					}
					if len(final.Reactions) != len(best) {
						return fail("after the later repair, reactions = %v, want one per group in %v", final.Reactions, best)
					}
					for grouped, row := range best {
						got := final.Reactions[grouped]
						wantActive := row.State == "active" && !(mergedByEither[grouped[0]] && row.SourceSeqMS < finalFence[grouped[0]])
						switch {
						case wantActive && (got.State != "active" || got.SourceSeqMS != row.SourceSeqMS || got.OccurredAtMS != row.OccurredAtMS):
							return fail("after the later repair, reaction %v = %+v, want the active row %+v", grouped, got, row)
						case !wantActive && got.State != "removed":
							return fail("after the later repair, reaction %v = %+v, want it removed", grouped, got)
						case got.ConversationID != final.Messages[grouped[0]].ConversationID:
							return fail("after the later repair, reaction %v is in %s, not its message's conversation", grouped, got.ConversationID)
						}
						if wantActive && mergedByEither[grouped[0]] {
							coverage["reaction active after both repairs"]++
						}
					}
					if !reflect.DeepEqual(final.Fences, finalFence) {
						return fail("after the later repair, fences\n got %v\nwant %v", final.Fences, finalFence)
					}
					return true
				}
				for i := shard; i < len(scenarios); i += shards {
					if !runScenario(scenarios[i]) {
						t.Fatalf("case %d failed", i)
					}
				}
			})
		}
	})
	coverage := map[string]int{}
	for _, cov := range shardCoverages {
		for k, v := range cov {
			coverage[k] += v
		}
	}
	t.Logf("coverage: %v", coverage)
	for _, name := range []string{
		// Survivor chains need three rows to line up; TestGoogleIDSpaceRepairResolvesSurvivorChains
		// covers them deterministically.
		"plan applied", "delete", "delete across conversations",
		"remote id taken: same content", "remote id taken: other content",
		"intent changed conversation", "intent on a deleted duplicate", "reaction groups merged",
		"reaction tombstoned below the largest fence", "reaction active at the largest fence",
		"cursor on a deleted duplicate", "open send", "later repair delete", "reaction active after both repairs",
	} {
		if coverage[name] == 0 {
			t.Errorf("generator never produced %q; coverage = %v", name, coverage)
		}
	}
}

func (h *i01Harness) mustListWindowRows(t *testing.T) []string {
	t.Helper()
	rows, err := h.store.ListMessagesCreatedSince(i01AccountID, repairWindowMS)
	if err != nil {
		t.Fatalf("ListMessagesCreatedSince(): %v", err)
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.MessageID)
	}
	return ids
}

// repairPropertyConfig returns the cases and seed for a repair property test:
// fewer cases under -race, where the pure-Go SQLite engine runs about tenfold
// slower. OPENMESSAGE_PROPERTY_CASES and OPENMESSAGE_PROPERTY_SEED override
// both, so a sweep over seeds needs no rebuild. The test's log names both, so
// a failure says how to replay it.
func repairPropertyConfig(t *testing.T, cases, raceCases int) *quick.Config {
	t.Helper()
	if raceDetectorEnabled {
		cases = raceCases
	}
	seed := int64(20261010)
	for name, target := range map[string]func(int64){
		"OPENMESSAGE_PROPERTY_CASES": func(value int64) { cases = int(value) },
		"OPENMESSAGE_PROPERTY_SEED":  func(value int64) { seed = value },
	} {
		raw := os.Getenv(name)
		if raw == "" {
			continue
		}
		value, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || value <= 0 {
			t.Fatalf("%s = %q, want a positive integer", name, raw)
		}
		target(value)
	}
	raceFlag := ""
	if raceDetectorEnabled {
		raceFlag = " -race"
	}
	t.Logf("replay: OPENMESSAGE_PROPERTY_SEED=%d OPENMESSAGE_PROPERTY_CASES=%d go test%s ./internal/ingest -run '^%s$'", seed, cases, raceFlag, t.Name())
	return &quick.Config{MaxCount: cases, Rand: rand.New(rand.NewSource(seed))}
}
