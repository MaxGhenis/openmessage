# Agent & operator runbook

Hard-won operational knowledge for working on a **live** OpenMessage install
(supporting a real user, debugging sends, re-pairing). If you are an automated
agent doing a support task, read this first — most of it cost hours to learn
the hard way.

## Data layout — the #1 gotcha

There are **two separate data directories**, and they are **not the same store**:

| Used by | Path | Notes |
|---|---|---|
| **macOS app** (live) | `~/Library/Application Support/OpenMessage/` | The real `messages.db` + `session.json`. `BackendManager` launches the backend with `OPENMESSAGES_DATA_DIR` set to this. |
| **CLI default** | `~/.local/share/openmessage/` | What `openmessage read/status/pair/serve` use when run with **no** env var. Frequently **stale** relative to the app. |

Consequences:

- To read or modify the **app's live data** from the CLI, set
  `OPENMESSAGES_DATA_DIR="$HOME/Library/Application Support/OpenMessage"`.
  Querying `~/.local/share/openmessage/messages.db` shows a different
  (usually older) message history — do not trust it for "what did the user
  just receive/send."
- The app never copies files from `~/.local/share/openmessage`. v0.2.9 had code
  for it that never ran. Running it could put the CLI store's `-wal` next to
  the app's own `messages.db`, which would damage that store.

## Reading the user's live messages

The running app holds `messages.db` open in WAL mode, so a second SQLite reader
often fails with `unable to open database file (14)`, and `?immutable=1` opens
but misses WAL-only (recent) writes. **Prefer the running app's HTTP API.**
Every `/api/` and `/mcp` request needs the daemon's control token, or it
answers `401` (since #261). The token is `control.token` in the data dir the
daemon serves (the app's: `~/Library/Application Support/OpenMessage`). Send
it from stdin so it never sits on a command line, where any local user's
`ps` can read it; the examples in this runbook use this helper:

```bash
om_curl() { printf 'Authorization: Bearer %s\n' "$(cat "$HOME/Library/Application Support/OpenMessage/control.token")" | curl -s -H @- "$@"; }
```

`GET /healthz` answers `200` without the token and says only that a daemon
is listening. The CLI and the stdio MCP client find the token themselves:
they try `OPENMESSAGES_DATA_DIR`, then the app's data dir, then the CLI
default, and keep the first one the daemon accepts.

```
GET /api/status
GET /api/conversations?limit=500
GET /api/conversations/<conversation_id>/messages?limit=N
GET /api/search?q=<term>            # conversation summaries (one row per thread)
GET /api/search/messages?q=<term>   # raw message rows (MessageID/Body/TimestampMS…)
```

**`/api/search` returns conversation-level results** (`ConversationID`, `Name`,
`Participants`, `preview`) for the web UI's search box — parsing message fields
out of it silently yields nothing. For message hits use `/api/search/messages`,
which returns the same DTO as `/api/conversations/<id>/messages` and accepts
`phone`, `conversation_id`, `since`/`until` (YYYY-MM-DD, local; `until`
inclusive to end of day), and `limit` (default 50, max 500).

Outgoing message rows carry a `Status`: `OUTGOING_SENDING` → `OUTGOING_SENT`/
`OUTGOING_DELIVERED`, or `OUTGOING_FAILED:<STATUS>` when a send is rejected.

**A send that failed (v2-primary).** A `rejected` or `canceled` send's message
has `Status: failed` and `send_error`: why, in words written for the person,
picked from the account's platform and the row's `error_class` and
`error_code` (`bridge.DescribeSendFailure`). The stored `error_detail` can hold
raw transport errors and is never shown. The message also has `retry_outbox_id`,
and the page a Retry button, only when all of these hold:

- the refusal is one of: signed out before the send (`reauth_required`,
  `unpaired` or `upgrade_required`, on `send_text` or `send_media`), a Google
  chat the phone kept leaving unanswered (`unsupported`), or a WhatsApp file
  that needs ffmpeg (`misconfigured`);
- its message is still there and wasn't sent again as a new one, and its
  conversation isn't displaced;
- on Google, the conversation holds exactly the people the send was stored
  with (`OutboxRepository.RetryBlocked`).

Retry is `POST /api/v1/outbox/<id>/retry`. It puts the same row back in the
queue, with the same message, file, reply and request ID, and moves the message
to now. A second press, from any window, finds the row no longer `rejected`
(409, unless it is waiting as `not_dispatched`, which it makes due), so one
refusal never gives two messages. An `uncertain` send is
never called failed and gets no Retry. Neither does a failed message migrated
from the older store, which has no outbox row and so no `send_error`.

A Google sign-in error (401) from the send call itself leaves the row
`uncertain`, because the message may have gone out. Before, it was `rejected`;
such old rows say the message may have been sent, and get no Retry.

### Message JSON field names — the epoch-0 trap

The legacy message DTO marshals **Go field names**, not snake_case, for its core
fields, and snake_case only where a tag says so:

```
MessageID  ConversationID  SenderName  SenderNumber  Body  TimestampMS
Status  IsFromMe  MediaID  MimeType  Reactions  ReplyToID
source_platform  source_id  mentions_me  transcript
```

**`TimestampMS` — capital M, capital S, no underscore.** A reader that looks for
`timestamp_ms` or `TimestampMs` silently gets `0`, and formatting epoch 0
renders every message as **1969-12-31 19:00 ET ("Wed 19:00")**. That is not a
data bug and not a Signal bug: an entire thread showing one identical
placeholder timestamp means the reader used the wrong key. Check the raw JSON
before chasing the bridge:

```bash
om_curl "http://127.0.0.1:7007/api/conversations/<id>/messages?limit=1" | jq '.[0]|keys'
```

The web UI reads `TimestampMS` throughout, so these names are a stable contract
— don't "fix" them by renaming.

### Sent messages showing twice (Google echo without a TmpID)

**Symptom:** every SMS/RCS message sent from OpenMessage shows twice in its
thread. One copy has `Status: "sent"` and a 32-hex `source_id` (the local
row). The other has an empty `Status` and Google's numeric message id (the
echo). `v2_ingest.per_account.google-primary.echo_*` counters stay at 0.

**Cause (decoded from raw inbox frames, 2026-10-16):** the phone echoes
each sent message with an empty `TmpID`. Correlation used only the `TmpID`
(`bridge.MessageEvent.ClientRequestID`), so the echo never reached the
outbox reconcile and projected as its own row. The v2 store holds the same
doubling for sends on 9/22 and 9/29, under the old QR pairing.

**Fix (#245):** outgoing Google text echoes without a `TmpID` are paired
with their sends by content and timing, within one thread and one body
(`sqlite.pairEchoes`). Both times come from this machine's clock: when the
send went out (the intent's `updated_at_ms`, its confirm) and when the echo
was first seen (the frame's receipt, or the echo row's `created_at_ms`). On
the 10/16 live store all 44 doubled sends had their echo first seen
0.28-0.79 s after the confirm. The phone's own stamp ran 0.6 s behind to 3.7 s
ahead, so it is not used. Pairs keep time order, and a pair's cost grows with
the square of its lag's distance from 0.5 s. A pair therefore only beats
leaving both unpaired for lags of about -5 s to +6 s, so the same words typed
on the phone near a send stay their own message. Each pair then takes the
normal reconcile, which repoints the local row and merges the echo row.
A candidate's phone stamp must also be within 5 minutes of when it was first
seen. That rules out an old message arriving now, from a history catch-up or
from a live re-delivery after a reaction changes, however well its arrival
fits.
`echo_content_matched` counts these. On v2-primary installs a daemon-startup
sweep pairs the duplicates already stored: on the 10/16 live-store copy it
merged 43, left 0 twins, and took 86 ms. Not covered:
- media sends;
- uncertain sends: lease recovery stamps `updated_at_ms` about 30 s after the
  call, and an abandoned call is stamped when it is given up (at its bound, or
  about 2 s after a shutdown cancel), so their echo looks early and is left;
- echoes first stored by a history import;
- an echo that outran its confirm with no later frame of the same text in
  that thread (it stays until the next startup sweep).

To inspect a frame's `TmpID`, decode `inbox.payload`'s `proto_b64` as
`gmproto.Message`.

### Every send stuck behind one that never returned

**Symptom (2026-10-20):** a message sent from OpenMessage stays pending, and
every later send, reaction and read receipt, on every platform, waits behind
it. `/api/status` still shows Google connected and the phone responding. In
the v2 store one outbox row sits in `dispatching` with `transport_called_at_ms`
set and `lease_expires_at_ms` long past; later rows stay `queued`.

**Cause:** the dispatch loop (`MessageService.Run` → `DispatchDue`) makes one
transport call at a time and waits for it. libgm used to wait for the phone's
answer to a request with no timeout (`waitForResponse` in the fork's
`pkg/libgm/session_handler.go`: "TODO hard timeout?"). On 10/20 a Google text
send at 15:55 got no answer, so the loop waited three and a half hours and a
19:17 text sat queued until the app restarted. Lease recovery could not help:
it runs at startup and between the calls of a batch, never while the loop is
blocked.

**Fix, in two layers.**

1. **Bounded Google requests.** `newGMClient` sets libgm's per-request phone
   wait timeout (`SetResponseHardTimeout`) to `client.RequestTimeout` (35 s)
   over upstream's 60 s default, and the Google send/read adapter enforces an
   outer `client.WholeCallTimeout` (45 s) context deadline over the complete
   adapter operation (relay HTTP POST plus phone wait) — both strictly inside
   the dispatcher's 60 s bound on a transport call. The Google adapter, which
   knows whether anything was sent, then classifies the failure:
   - The conversation lookup that every Google send, reaction and media send
     makes first (media looks up before it uploads): nothing was sent, so an
     unanswered lookup wraps `libgm.ErrPhoneNotResponding` and stays retryable
     (`not_dispatched`).
   - The send, reaction, media send or caption itself, and a read receipt:
     the phone may still act on it, so it becomes `uncertain` and is never
     sent again. If the phone does send it, its echo confirms the row. A send
     cut off by a disconnect is `uncertain` too. A read receipt cut off by a
     disconnect stays retryable, since repeating it costs nothing.
   - If the dispatcher gave up on the call while the lookup or upload ran, the
     adapter cancels the forwarded context, stops there and sends nothing. The
     row is still `uncertain` (`transport_timeout`), because the dispatcher
     can't know that, but such a message has not gone out: if no echo appears
     in its thread, send it again.
2. **Each transport call (text, media, reaction, read receipt; any platform)
   has a hard bound in the dispatcher:** 60 s, or 5 minutes for media, whose
   call includes the upload. It is the backstop for what the lookup bound can't
   cover: a Google send whose lookup and send together run past 60 s, an
   unanswered send that hits upstream's 60 s phone timeout, and every other
   platform. A call past its bound is abandoned: its context is canceled, its
   intent becomes `uncertain` with error code `transport_timeout`, and the loop
   moves on. Nothing retries an uncertain intent, because the request may have
   reached the phone; the user can send it again. At shutdown a canceled call
   gets 2 s to return its own result before it is abandoned the same way.

**A silent phone holds the loop once per window, not once per retry.** One
loop serves every account, so each unanswered Google request holds every other
intent, on any platform, for the whole timeout. The outbox retries a
`not_dispatched` intent every 5 s with no cap, so without more, a retried
lookup would keep the loop waiting on the phone almost all the time, and every
queued Google intent would add its own timeout to each round. The Google
adapter therefore holds its intents while the phone is silent
(`internal/bridgeadapters/google/phone_silence.go`):

- After any send-path request goes unanswered, every Google intent on that
  account (text, media, reaction, read receipt) fails at once without reaching
  the phone. It stays `not_dispatched` and is retried within 30 s, or when the
  window ends if sooner. Media is neither read nor uploaded.
- The first intent due after the window probes the phone. The window is 30 s
  after the first unanswered request and doubles with each one after it, to
  at most 5 minutes. A test with libgm's timing and seven queued Google
  intents measures an hour of silence at 13 phone requests, with the loop
  waiting on the phone 13% of the hour; without the hold it waits almost the
  whole hour. A read receipt that happens to be the probe becomes `uncertain`
  (see above), so a long silence can drop about one queued receipt per window.
- A lookup that goes unanswered is retried a little after the window ends, so
  the intents held meanwhile probe first. If the phone answered something
  else since that intent's previous unanswered lookup, its own delay doubles
  too, so one lookup the phone never answers can't hold the loop at every
  window while everything else goes through. Its sixth such lookup refuses
  the intent (`rejected`, class `unsupported`; nothing was sent), rather than
  retrying it for ever.
- A lookup that comes back without a conversation (see "Pulls that return
  nothing" below) holds only its own intent. It is retried after 30 s, then
  1, 2, 4 and 5 minutes, and the sixth refuses it the same way. The stored
  error text then begins `google_conversation_get_no_data:`. Both kinds of
  failed lookup add to one count per intent. With more than 256 intents
  counted at once, the oldest starts again.
- An answer to a send-path request (a lookup, send, reaction or read receipt)
  ends the hold. So do libgm's pinger reporting the phone responding again
  (`Phone responding again` in the log) and a new Google generation (a
  reconnect or re-pair). After that, held intents go out within 30 s. An
  intent whose own lookup went unanswered goes at the retry it was given
  then, after the window. Catch-up and backfill answers don't end the hold.

What you see while the phone is silent:

- The backend logs `Google Messages phone did not answer; holding Google
  sends until the next probe` (a zerolog warning, with `held_until`) once
  per window, and `... releasing held Google sends` when the hold ends. The
  app forwards every backend line to os_log at Info, which macOS keeps only
  in memory, so capture them live with `/usr/bin/log stream --level info`
  (see "Reading the backend's os_log"), or use `log show --info` while they
  are still in memory.
- `GET /api/v1/outbox` lists the held intents as `not_dispatched`, with
  `error_class` `transient` and `error_code` the operation (`send_text`,
  `send_media`, `send_reaction`, `mark_read`). `next_attempt_at_ms` is at most
  30 s out, and `attempt_count` climbs by about 100 an hour, since each held
  recheck counts as an attempt. The stored error text (`error_detail`, which
  the API doesn't return) begins `google_phone_not_answering:` for a held
  intent and `google_conversation_get_unanswered:` for an unanswered lookup.

`/api/status` `v2_dispatch` shows the loop's calls: `in_flight` (`outbox_id`,
`account_id`, `operation`, `started_at_ms`, `elapsed_ms`, `timeout_ms`) while
one is out, plus `abandoned_calls`, `abandoned_still_running` and
`last_abandoned` (`reason` `timeout` or `shutdown`). An
`abandoned_still_running` that keeps growing means a platform is not
returning at all. For Google, libgm now ends an abandoned call within its
35 s timeout, so that count falls back on its own.

`v2_dispatch` also counts dispatch passes that failed on the local store:
`failed_passes` since the app started, `consecutive_failed_passes` since the
last pass that worked (above zero, sends are failing now), and
`last_failed_pass` (`at_ms`, `error`, `consecutive`, `retry_at_ms`). Each
failure also logs `V2 message dispatch pass failed; retrying`. The loop retries
after 1 s, doubling to 30 s while failures continue, and a lease that a failed
pass left behind becomes dispatchable again when it expires (30 s), or
`uncertain` if its transport call was made. Builds before PR #274 instead
logged `V2 message dispatcher stopped` and sent nothing more until the app
restarted; on 2026-11-03 a lease that failed the outbox's
`updated_at_ms >= created_at_ms` CHECK stopped them that way.

**On a build without the fix:** quit and reopen the app. Startup lease recovery
marks the stuck row `uncertain` (its call was made, so it is not resent) and
the queued rows dispatch. To tell whether the stuck message went out, look in
its thread for an outgoing row with the same body after the send: that is the
phone's echo, so it did.

**One row whose lease always fails no longer holds the rows behind it.** The
dispatcher leases its due rows in one transaction, in due order. Before
PR #278, the first lease that failed rolled back the whole batch, and every
pass met the same row first again. So with #274's retrying `Run`, every pass
failed on that one row, and no text, media, reaction or read receipt due
after it went out. Now `LeaseDueBatch` leases each row under its own
savepoint. When the failure belongs to the row, it undoes that row's lease,
sets the row aside and leases the rows behind it. A failure belongs to the
row when SQLite refuses the write as a constraint (a CHECK, NOT NULL, STRICT
type or trigger) or a value of the wrong type or size, when a trigger skips
the write, or when the leased row's values don't read back. What you see:

- `GET /api/v1/outbox` lists the row as `not_dispatched`, with `error_class`
  `transient` and `error_code` `lease`. The store sets its
  `next_attempt_at_ms` 5 s after the failure, and each further failed lease
  doubles the delay, up to 5 minutes. After the clock steps back, the
  doubling can restart lower, so the row retries sooner, never later.
  `attempt_count` stays the same, because the row's transport call never
  started. The stored `error_detail`, which the API doesn't return, holds
  the lease's error (`lease outbox item "<id>": update: constraint failed:
  …`). The UI's outbox tray shows a text, media or reaction row as
  `Retrying…`, with Cancel; it doesn't list read receipts.
- `v2_dispatch` counts each failed lease in `failed_leases` and shows the
  latest in `last_failed_lease` (`outbox_id`, `at_ms`, `error`,
  `retry_at_ms`). The pass itself succeeds, so `failed_passes` stays where
  it was.
- The backend logs `Failed to lease V2 outbox item; set it aside to retry`
  (a zerolog warning, with `outbox_id`, `error` and `retry_at_ms`).
- When the set-aside write fails too, the row stays as it was, still due.
  `last_failed_lease` then carries `set_aside_error` and no `retry_at_ms`,
  and the backend logs `Failed to lease V2 outbox item or set it aside;
  sending the rest` (an error). A pass meets each such row once, however
  many come first, and leases the rows after them. It sends every other due
  row and then fails, so `failed_passes` climbs and `Run` backs off, 1 s
  doubling to 30 s, before it meets the row again.
- When a row's stored values don't read back (a NULL where the schema says
  NOT NULL, say), the store sets it aside the same way, and the rows behind
  it still send. But every read of that row fails while it exists:
  `GET /api/v1/outbox` answers 500, so the tray can't load, and retry and
  cancel fail on the row too. `last_failed_lease` and the log line still
  name it. To clear it, repair the row in the store.
- A failure that belongs to the store, not the row (busy, locked, I/O,
  corruption, any other SQLite error), still fails the whole pass and leases
  nothing, as before.

Setting a row aside never resends a message. A due row has state `queued` or
`not_dispatched`: its transport call never started, or the transport proved
it sent nothing (`MarkCalledNotDispatched`). The set-aside keeps it that
way, and a row whose call started (`dispatching` with
`transport_called_at_ms`, or `uncertain`) never enters the due set.

To clear a set-aside row, find out why its writes fail (`error` names the
constraint or trigger) and fix that. Then `POST /api/v1/outbox/<id>/retry`
makes the row due at once instead of at its retry time, and
`POST /api/v1/outbox/<id>/cancel` drops it. If the cause remains, the next
lease fails again and the delay starts over at 5 s.

**An expired lease whose recovery fails no longer holds back every send.**
Each dispatch pass starts by ending the leases that have expired. A lease
whose transport call never started makes its row `not_dispatched`, due at
once; a lease whose call started makes its row `uncertain`. Before
PR #280, one UPDATE rewrote every expired lease whose call never started,
and another every expired lease whose call had started. So when SQLite
refused the write for one row, the whole recovery failed, and the pass
failed before it sent anything. Every later pass met that row again, so
nothing due went out while the cause remained: `consecutive_failed_passes`
climbed, and the `error` of `last_failed_pass` read `run message service:
recover expired leases: recover expired pre-call outbox leases: …` (or
`post-call`). Now the store recovers each expired lease under its own savepoint (and
falls back to one transaction per lease if a row trigger runs
`RAISE(ROLLBACK)` or a deferred foreign-key violation fails at commit).
When the failure belongs to the row (SQLite refuses the write as a
constraint or a value of the wrong type or size, or a trigger skips or
rolls back it), the store undoes everything that row's write did, leaves
the row as it was and recovers the rest. The pass then sends as usual.
What you see:

- The row stays `dispatching`, its lease expired and every column
  unchanged. `GET /api/v1/outbox` lists it as `dispatching` (the API returns
  no lease fields), and the UI's outbox tray shows a text, media or reaction
  row as `Sending…`, with no action.
- `v2_dispatch` counts each failed recovery attempt in `failed_recoveries`
  and shows the latest in `last_failed_recovery` (`outbox_id`, `at_ms`,
  `error`, `transport_called`). Every pass tries the row again and counts it
  again — once at pass start, and again if a later lease expires during a
  slow send in the same pass — across each pass a new send wakes, and while
  nothing is due, one every 30 s, since `Run` polls that often. The pass
  itself succeeds, so `failed_passes` stays where it was.
- The backend logs `Failed to recover expired lease of V2 outbox item;
  retrying it next pass` (a zerolog error, with `outbox_id`, `error` and
  `transport_called`) on each of those attempts.
- A failure that belongs to the store, not the row (busy, locked, I/O,
  corruption, or cancellation), still fails the whole recovery and the pass,
  as before.

The stuck row never goes out, and it holds back no other row.
`LeaseDueBatch` leases only `queued` and `not_dispatched` rows, so it passes
over this one and leases the rows behind it, in its conversation and any
other, as usual. No call can start under the expired lease either:
`MarkTransportCalled`, which commits before every transport call, refuses
it. A row whose call started can only become `uncertain`, so recovering it
never resends it.

To clear the row, find out why its write fails and fix that. `error` carries
the reason: the constraint SQLite names, a trigger's message, or
`the update changed no row` when a trigger skipped the write. The next pass
then recovers the row: within 30 s while nothing is due, sooner when a send
wakes the loop. A row with `transport_called` false becomes
`not_dispatched`, due at once, and goes out like any due row. A row with
`transport_called` true becomes `uncertain`; for a text or media row, the
tray then shows `Sent — unconfirmed`, with `Send again (may duplicate)`.
Cancel, retry and send-again answer 409 for a `dispatching` row, so none of
them clears it. On a build without the fix, restarting the app doesn't help
either: the first pass after the restart runs the same recovery and fails
the same way, so fix the cause there too.

## v2 cutover: conversation IDs re-key (issue #155)

On a **v2-primary** install the API serves the v2 store, where a conversation's
primary key is a derived 32-hex hash (`v2keys.DeriveID("conversation", account,
remoteID)`) — **not** the legacy id. The legacy form is preserved as
`conversations.remote_conversation_id` (`signal:+1555…`, `signal-group:<b64>=`,
a WhatsApp JID, a Google thread id).

Consequence, and the shape of the 7/26 incident: an agent stores
`signal:+1555…` on Friday while the app reads legacy-primary, the app restarts
into v2-primary over the weekend, and every read of that stored id returns `[]`
— the thread looks deleted while its rows sit safely under the hash key. The
fix (this PR) makes v2 reads accept **either** key: unknown ids fall back to a
`remote_conversation_id` lookup across accounts, and the returned DTO always
carries the canonical v2 id. Prefer storing the **v2 id** for anything durable;
the alias exists so old references keep working.

`resolve_contact_routes` takes no Google thread number, alias or not. A phone
change re-numbers Google threads (issue #177), so a stored thread number can
name another person's thread. The tool refuses such a query and asks for a
name or phone number. It also calls a Google route unsendable when its thread
has no stored peer that the send check could compare with the phone, or when
another conversation took its thread number (a `displaced:` remote ID, which
the outbox refuses). The route then carries `not_sendable_because`.
`send_to_conversation` and `send_media_to_conversation` refuse those
conversations too. The dispatcher also rejects queued Google sends if the peer
roster is cleared or replaced before transport is called, or if a private chat
that had nobody on record when the message was written now has somebody
(`google_roster_changed`). A Google conversation with no stored peer follows the
adapter's roster check, whatever its ID (issue #464). Rows from older versions
can still carry `google_missing_peer_roster`.

Three more cutover artifacts worth knowing:

- **Only the Google decoder emits `ConversationEvent` frames.** Signal and
  WhatsApp conversations are minted from message frames, which carry no kind and
  no roster. Before this PR that meant post-cutover Signal/WhatsApp **groups
  were stored as `direct`**, and 1:1 threads had **no participants and no
  title** — they listed as blank rows with `Participants: "[]"`. The projector
  now infers kind from the remote ID (authoritative for Signal/WhatsApp,
  never guessed for opaque Google thread ids) and links the direct peer; a
  daemon-startup sweep repairs rows that predate the fix.
- **`/api/status` freshness only measures the ACTIVE read source.** Running
  v2-primary, a stalled v2 ingest projection is invisible there — the legacy
  path can keep ingesting for days while readers see nothing new, and every
  per-platform row still reports `behind_days: 0`. This is not hypothetical: the
  Signal projection stalled from Thu 7/23 to Sat 7/25 while legacy kept writing.
  Each platform entry now also carries `legacy_latest_ms`, `projection_lag_ms`,
  and `projection_stalled` (plus a top-level `projection_stalled`), so read
  those before trusting freshness on a migrated install. A transport that stops
  delivering altogether shows in `silence` instead (see "Google Messages silent
  while connected" below):

```bash
om_curl http://127.0.0.1:7007/api/status | jq '.freshness'
```

- **The legacy→v2 mirror adopts unambiguous migrated rows without rewriting them.** A legacy-primary
  daemon with `OPENMESSAGES_V2_SEND=1` (for example after rolling back from
  v2-primary) mirrors each `/api/v1/outbox` send and each `/api/mark-read`
  into the v2 store (`internal/v2wire/mirror.go`). On a migrated store it
  reuses the account's migrated local device, whose id is a derived hash
  (`9bcc1343…` for Google), not `local-primary:<account>`, and leaves the
  account row alone. When a migrated or ingested v2 conversation already owns
  the legacy thread under the routed account with an exact byte-for-byte
  matching remote ID and no displaced, rebound, or shadowing row, the mirror
  adopts that v2 conversation ID without altering its metadata, and the
  visibility projector maps confirmed sends back into the legacy thread. When
  no v2 conversation owns a Google thread, the mirror creates one under the
  legacy ID and, while it has nobody, copies the people in the legacy
  `participants` who have a usable address, all or none, so the send check below
  can compare them with the phone. It also stores the numbers marked as yours
  there as the account's own. Unsafe
  or ambiguous cases still fail with `ErrConversationIdentityConflict` (HTTP
  409 on `/api/v1/outbox`; logged on `/api/mark-read`) and leave existing rows
  untouched: another account or post-migration platform change, a displaced or
  rebound Google binding (`displaced:…`), a legacy ID whose normalized key
  collides with a differently keyed owner (such as a Signal ID with stray
  whitespace alongside a migrated normalized thread), a shadowing legacy-ID
  row, or multiple candidate owners. Before
  2026-10-09 every mirror call on a migrated store failed with
  `UNIQUE constraint failed: devices.account_id`. Each call first rewrote the
  account's `bridge_key` (`google_messages` → `google`), and v2 reads derive a
  thread's platform from that key, so Google threads would then read as
  `google` instead of `sms`. A v2-primary daemon no longer runs the mirror on
  `/api/mark-read`. The keys should read `google_messages`, `whatsmeow` and
  `signal_cli` (the live store was clean on 2026-10-09):

```bash
sqlite3 -readonly "$HOME/Library/Application Support/OpenMessage/v2/store.sqlite3" \
  "SELECT account_id, bridge_key, display_name FROM accounts"
```

### The legacy store keeps taking writes on v2-primary

Cutover moved the message-read tools to v2. It did not stop writes to
`messages.db`, and some readers still use it: the web UI's People view
(`/api/people`) loads its messages there with no v2-primary gate,
`list_contacts` looks contacts up there, and `resolve_contact_routes` turns
names into numbers there before it finds their v2 conversations. On a
v2-primary daemon:

- **Live transports write both stores.** The Google adapter hands each event
  to v2 ingest (`teeIngress`) and then to the legacy `client.EventHandler`,
  which stores it (`internal/bridgeadapters/google/google.go`). The Signal and
  WhatsApp bridges capture each received message for v2 and then run their
  legacy receive handlers (`signallive`: `observeIngress`, then
  `handleDataMessage`; `whatsapplive.handleMessage`). A WhatsApp history sync
  takes the same two steps (`captureHistorySyncIngress`, then
  `handleHistorySync`).
- **A failed v2 write leaves the legacy write in place.** Google logs `Google
  ingest tee failed; continuing legacy event handling` and goes on. Signal
  skips v2 when it has no sink and logs `Signal durable ingress tee failed;
  legacy receive continued` when the append fails. WhatsApp stores a message
  in legacy on its first delivery whether or not v2 committed it.
- **Google catch-ups write both stores.** Every catch-up (startup, deep,
  window and phone backfills, reconciles, pending-media refreshes) offers each
  fetched message to v2's history ingress and then writes the legacy row
  (`googleCatchUp.storeMessage` in `internal/app/google_history.go`).
- **Local imports write only legacy.**
  - `cmd/serve.go` runs a 30-second WhatsApp Desktop, Signal Desktop and
    iMessage poll, off when `app.Sandboxed()`. The macOS launcher always sets
    that flag (`OPENMESSAGES_APP_SANDBOX=1` in `BackendLauncherCore.swift`),
    so the app never runs the poll.
  - `cmd/serve.go` also runs a 30-minute Signal Desktop full rescan. It checks
    only `SignalStatus().Paired`, which means signal-cli has an account, so
    the app runs it even while signal-cli has no connection.
  - MCP `import_messages` (every MCP server registers it, the stdio client
    included) and `openmessage import` import into the legacy store. On
    v2-primary `import_messages` refuses, because v2 reads would never show the
    import; the command still runs there.
- **Other legacy-only writes.**
  - Drafts and the `contacts` table live only in legacy. The cutover
    migration turned `contacts` rows into v2 identities and
    `unified_contacts` rows into v2 people.
  - Transcripts live only in legacy, since v2 has no transcript columns. On
    v2-primary, `set_message_transcript` and `/api/transcript` refuse (409 on
    the HTTP route), because v2 reads would never show a transcript saved to
    legacy. A legacy-primary install saves them there.
  - The web UI keeps some of its state there: the tab list (`/api/tabs`) and
    the People view's tags, reach-out reminders and summaries.
    `/api/new-conversation` writes a legacy conversation row for a new
    WhatsApp or Signal thread.
  - An MCP server inside a process that runs the transports (`serve
    --mcp-sse`, or `--mcp-stdio --transports`) upserts a legacy conversation
    row before `send_message` or `send_group_message` queues a send on v2.
    The stdio client in "MCP config" below writes no such row: it submits
    through the app's outbox API, and the app itself (`serve --web`) serves no
    MCP.
- **Favorites, notification modes, Archive and a chat's custom tab are v2-only
  on v2-primary.** The favorite, notification-mode, tab and move handlers
  (`v2ConversationState` in `internal/web/conversation_state.go`) write v2 and
  leave the legacy row alone. They take a v2 or an older remote ID, answer 404
  for an unknown one, and a bulk move changes every chat or none.
  - Archiving stores the time of the chat's last message in `archived_at_ms`,
    and an incoming message later than that brings the chat back. Nothing clears
    the column then: the v2 reads work it out (`archived` in
    `internal/v2read/map.go`). A muted or mentions-only chat stays in Archive.
    Changing the mode leaves a chat where it is, so that setter also updates
    `archived_at_ms`.
  - `tab_id` holds the chat's custom tab. Archiving clears it, and filing a chat
    under a tab clears `archived_at_ms`. The names and order of the tabs stay in
    legacy. Deleting a tab first puts its chats back in Recent in v2 and then
    removes it from legacy. The page shows a chat whose tab is gone in Recent
    (`conversationTabOf`).
  - Nothing copies chats filed on legacy-primary into v2 at start-up, since after
    a phone swap the legacy row can belong to another chat. Only `openmessage
    migrate` carries their tabs over.

  The server's own macOS notifications follow v2's mode. Only the setters in
  `internal/storage/sqlite/repositories.go` change these four columns on an
  existing row: `UpsertConversation` sets them when it inserts and keeps them
  when it updates, since ingest writes back a row it read earlier.
- **v2 stores whether a message mentions you, in `messages.mentions_me`.** Live
  WhatsApp and Signal messages set it, and `openmessage migrate` copies it. A
  Signal mention counts only when it carries your phone number. A later copy of
  a message can set the flag but never clears it, and an edit leaves it alone.
  Messages v2 stored before migration 0017, and WhatsApp history, have it at 0.
  In a mentions-only chat the page and the Mac app notify for a message with the
  flag or with your name in its text. Each has its own copy of that rule:
  `messageMentionsIdentity` in `internal/web/static/index.html` and `mentions` in
  `macos/OpenMessage/Sources/NotificationManager.swift`.
- **Unread counts come from v2 on v2-primary, and none is stored.** A chat's
  count is its incoming, undeleted messages newer than both the local device's
  `read_cursors` row and the newest message you sent, up to 100 (`UnreadCounts` in
  `internal/storage/sqlite/read_cursors.go`). A scheduled message doesn't count as
  sent until it goes out. With no `read_cursors` row, the count is the messages
  newer than the device and the store. The page posts `/api/mark-read` when you open a chat.
  That moves the cursor to the chat's newest message and leaves the legacy count
  alone. While the chat is open in a visible, focused window, the page also posts
  `up_to_ms`, the time of the lowest incoming message on screen, and the cursor
  moves that far. A message below the view, or one that arrives while the window is
  hidden, stays counted until you see it or reply. Neither post sends a read receipt,
  whatever that setting is. The cursor is a time, so a message that arrives later
  with the same time counts as read too; WhatsApp's times are whole seconds. The
  legacy store can't clear part of a count, so it answers `up_to_ms` with 409.
  Google and WhatsApp also move the cursor when you read a chat on the
  phone: Google to the newest message its snapshot shows, WhatsApp to the newest
  stored message its receipt names. A receipt that names no stored message moves
  nothing, and neither does the unread count in WhatsApp's history. Signal sends no
  such signal. All of these go through `AdvanceReadCursor`, which never moves a
  cursor back. Migration 0015 started every chat as read.
- **Nothing copies v2 into legacy.** The v2 → legacy projector runs only on
  legacy-primary (`cmd/v2stack.go`). A send through the v2 outbox reaches
  `messages.db` only if another writer brings it back, such as Google's echo
  and catch-ups, a WhatsApp history sync that carries it, or a desktop import
  that finds it in the desktop app's database.

So the two stores differ in both directions, and a reader of `messages.db` on
a v2-primary install sees a different history from the read tools. That is
one reason the stats/story/viz MCP tools refuse to run there
(`unavailableWhileV2Serving`). `projection_stalled` (`addProjectionLag` in
`internal/web/api.go`) compares the newest message in each store and flags a
platform whose legacy side runs more than 5 minutes ahead, or that has legacy
rows and none in v2. So it relies on these writes, and a local import alone
can set it with no v2 stall.

The difference can be large. On Max's install the v2 Signal inbox took no
frame for 63.6 days, from 2026-08-18 to 2026-10-21, and v2 holds no Signal
message from that span. Legacy holds 2,464 from it, in 36 conversations, and
since 2026-07-19 legacy holds 3,092 Signal messages that v2 lacks (read-only
counts, 2026-11-03). Legacy stored 2,372 of those 2,464 in five blocks of
consecutive rows, each covering hours to weeks of messages. A Signal Desktop
import wrote at least the last block's 1,063 gap messages, sent from
2026-09-27. They went in on 2026-10-21 before 13:05. The app reported Signal
unpaired from at least 2026-10-08 until about 11:40 that day (the watchdog's
log), so signal-cli received nothing in that span. After that it fed v2,
which took no burst and holds none of them. A Desktop import writes legacy
only, so v2 reads never show a message that only Signal Desktop received
after cutover (the cutover migration copied the earlier ones). Draft #234
proposes a v2 feed for Signal Desktop history, but as written it appends
only while signal-cli has no account, has stayed offline for five minutes or
has gone silent, so while signal-cli keeps receiving it won't back-fill this
span. Draft #231 proposes keeping the local imports off on v2-primary.

## How open web UIs learn about changes (v2-primary)

Every open tab, the macOS app's embedded UI included, listens on `/api/events`.
A `conversations` event refetches the conversation list and outbox; the paired
`messages` event refetches the conversation list, outbox, and open thread with
its drafts (failed refreshes retry with exponential backoff even while the SSE
stream stays healthy). On a v2-primary install `PrimaryNotifier`
(`internal/v2wire/notifier.go`) sends those events:

- at once, when a send changes state or an ingest batch lands;
- otherwise on a 5 s tick, but only if `PRAGMA data_version` moved on
  `v2/store.sqlite3` or `messages.db`. `internal/storage/dataversion` reads it
  over a read-only connection of its own. It moves on any commit from any
  process, so a draft the `draft_message` MCP tool writes from an MCP client
  appears within about 5 s, and an idle install sends nothing.

Until 2026-10-09 the notifier published on every 5 s tick whether or not
anything had changed, so each open tab refetched everything every 5 s while
idle. The stream does not depend on those events to stay alive: the handler
sends its own `heartbeat` every 25 s, and the UI reconnects after 45 s on a
silent stream (or sooner on an explicit SSE error).

If a tab stays stale well past 5 s after a write, look in the daemon log for
`cannot read a store revision`. A probe that cannot read fails open: it
publishes on every tick, which is the old behaviour, until it can read again
(`reads the store revision again`).

## Google thread ids are device-local: phone swaps re-key everything

Google Messages conversation and message ids are the phone's own row ids, not
account-level identifiers. A new phone, factory reset, or backup restore starts
a fresh id space: the same person's thread arrives under a new numeric id, and
that id can equal the id an unrelated thread had on the old phone. The
signature of a restore is message ids that *increase as the message gets
older* (history was inserted newest-first) with live messages continuing the
counter from wherever the restore stopped.

What that did on 2026-09-03 (phone replaced ~Aug 19; re-pair connected the new
device at 16:03): every new-space frame whose id collided with an old-space
row was appended into that unrelated thread (a campaign text from a new number
landed in a named contact's thread; shortcode promos landed in "Alex Barnett"),
re-served history duplicated because the remote message id changed too, and
once ConversationEvents arrived they overwrote the colliding row's title and
roster ("United Airlines" became "Miro"). The legacy `messages.db` took the
same writes through its own path.

The projector now treats participant identity as the authority for Google
frames: an inbound message whose sender is not the bound direct thread's peer
moves the id to the sender's thread (minting one if needed); a
ConversationEvent whose roster contradicts the bound row re-binds by roster;
re-delivered content (same direction, sender, millisecond, body) is skipped.
Displaced rows keep their history under `displaced:<id>:<conversation_id>` and
are re-linked by peer when their thread shows up under its new id. Watch
`v2_ingest.per_account.<account>.remote_rebinds` and `content_dupes_skipped`
in `/api/status` — a burst right after a re-pair is the fix working, not a
fault.

**The Google adapter refuses a send to a thread number the phone has moved.**
The running app rebinds a thread only on live traffic, so long after a swap v2
can still bind a thread to a number the phone now uses for someone else's
thread. On 2026-11-03 a read-only check of Max's install found 19 such
threads: each number's post-swap messages came only from people outside the
bound thread's roster.
The Google adapter sends to the bound number, so a text in one of those
threads would go to the other person. The adapter already looks the thread up
before every text, media and reaction send, and now compares the phone's
participants with the stored thread's roster using the rule history applies to
stale bindings (`ingest.CheckSendTarget`). The kinds must agree, a direct
thread's peers must match exactly, and an ordinary group must keep at least one
member; legacy-adopted Google sends carry `ExactPeers: true`, which requires an
exact, nonempty, fully keyable peer-set match on the phone even for groups
(empty, self-only, or partially unkeyable phone rosters are refused, and adopted
media sends revalidate the phone roster again after `UploadMedia` before
dispatching the payload). For ordinary (non-`ExactPeers`) sends to a thread with
stored peers, a phone answer naming only this account proves nothing and sends.
With no stored peer, a direct thread is refused when the phone names someone
else with a usable address, and a group when it names anyone else, so a chat with
yourself or with someone who has no address still sends. After such a refusal,
start a new message to the person's number (`send_message` to the number does
the same): if the phone says the thread is private and names that one person,
the app adds them to the stored chat. It doesn't if the phone lists somebody
without an address, or if the chat has another title, a message from somebody
else, somebody who left, or a send that was stored without a target
(`expected_target_json`) and could still go out or be sent again. Or send from
the phone: the app learns who the chat is with from their next message or from a
live update of the thread, and can then send to them. Clearing or
replacing a Google thread's peer roster while a send is queued rejects the queued
intent (`google_roster_changed`). On a contradiction:

- for pre-send contradictions (before text, reaction, or media payload dispatch),
  the outbox row ends `rejected`, with `error_class: recipient_mismatch` and
  `error_code` `send_text`, `send_media` or `send_reaction`. The dispatcher
  never retries it; pre-upload contradictions refuse media before uploading, and
  for adopted (`ExactPeers`) media sends a post-upload contradiction refuses
  before `SendMessage`;
- for adopted (`ExactPeers`) captioned media sends whose phone roster changes
  after the image `SendMessage` has already succeeded, the adapter withholds the
  separate caption and surfaces `DispatchUncertain` (`error_class:
  recipient_mismatch`), leaving the outbox row `uncertain` with a diagnostic
  noting the image went out and the caption was withheld so the image is never
  automatically resent;
- the log says `Refused a Google send: the phone's thread for this conversation
  now names other people` (or the caption-specific refusal message), with counts
  of each side's people;
- the refusal leaves the receive lifecycle alone, since the phone answered.

While the app runs, only live traffic moves a thread to its new number. A
catch-up or backfill never does, because history never moves a binding. A
direct thread usually moves when its peer's next message arrives live
(`googleIncomingConversation`) or when the phone pushes a live update for a
thread with that peer alone (`googleConversationEventTarget`), and sends work
again. A live message leaves the binding alone when v2 binds its number to a
group, or to a direct thread with no stored peers or with the sender already
in it. When the peer has more than one direct thread, the most recently active
one takes the number. A group moves when the phone pushes a live update for a
thread whose members match the group's exactly. Until then, send from the
phone. With the app stopped, `openmessage repair google-idspace` (below) can
also move a binding when its plan includes a `rebind` step.

The check leaves three gaps:

- **Groups that share a member.** A group bound to a number that now names
  another group with at least one of its members still sends there. The send
  check keeps ingest's rule on purpose, and a differential test holds the two
  together: group membership changes legitimately, and a stricter rule for
  sends alone would refuse threads that ingest treats as the same group.
- **Reactions to old messages.** A reaction names its target by message ID
  alone (Google's `SendReactionRequest` carries no thread). Every message
  stored before the swap keeps the old phone's ID: ingest skips a re-served
  text copy as a duplicate of the stored row, stores a media-only copy as a
  new row, and never rewrites a stored message's ID. A reaction to one of
  those messages lands on whatever message the ID names on the new phone, even
  in a thread whose binding the check accepts.
- **Read receipts** don't look the thread up, so the check doesn't cover them.

**Repairing history after a reset** (daemon must be down — the command takes
the instance lock and refuses while `/api/status` answers; park the watchdog
first):

```bash
OPENMESSAGES_DATA_DIR="$HOME/Library/Application Support/OpenMessage" \
  openmessage repair google-idspace --since <RFC3339 or unix-ms of the re-pair> \
  --reference /path/to/pre-incident/store.sqlite3 --report repair.json          # dry run
# review, then add --apply (copies v2/store.sqlite3* to v2/repair-backups/<stamp>/ first)
```

`--since` is the row *creation* time from which rows are suspect. `--reference`
is any copy of `v2/store.sqlite3` taken before the reset (the app-support dir
snapshots agents take before support work are exactly this); without it the
repair still re-files messages but cannot restore overwritten titles/rosters.
Outgoing-only windows are reported as `ambiguous` and left in place: a
message frame carries no recipient, so nothing proves where an outbound text
belongs until the thread's ConversationEvent re-binds the id.

A duplicate is deleted only after what was recorded on it moves to the copy
that stays, which each delete step in the report names as
`survivor_message_id`: inbound reactions (per person, the newer one wins;
where they came from Google's embedded snapshots, a person the newest
snapshot no longer lists is marked removed), the reaction snapshot fence,
attachments (a downloaded copy wins), queued reaction and read-receipt
intents, and read cursors in the same thread.
Intents take the surviving copy's thread, as they do when a row moves,
because the dispatcher only sends an intent whose target is in its own
thread. A row stays in its thread, and the group's `detail` says why, when an
unfinished send names it as its local copy (dispatch reads that row in the
send's own thread), when a read cursor names it (a cursor can't follow a row
into another thread), or when the target thread already uses its remote id
for other content (the two phones' ids collide by chance). A row kept for a
cursor or a taken id is still deleted if it duplicates a row that stays in
its thread; a row an unfinished send names is never deleted.

## Google Messages silent while "connected": the phone stopped relaying

**Symptom:** no new SMS/RCS for hours while `/api/status` shows
`google.connected: true`, `phone_responding: true`, no `needs_repair`, and
`freshness.google.behind_days: 0`. `phone_responding` only turns false when
libgm's ditto pings time out; it says nothing about whether the phone relays
messages. And Google is usually the newest platform, so the relative
`behind_days` rule can never flag it.

**What 2026-10-06 showed.** The last Google frame reached the v2 inbox at
01:11 EDT; nothing more arrived for 38 hours. Apart from brief reconnects and
three app relaunches on 10/6, the long-poll stayed up: pings were answered
(`Phone responding again` after brief timeouts), extra `GET_UPDATES` calls
were answered, and `Listen recovered` followed each network change. The phone
was the part that stopped: after a full restart at 15:29 on 10/7 it pushed
messages sent from the phone on 10/6 at 07:12 and 08:55. Google message ids
are the phone's row ids (previous section). The phone created ids 87881–88004
(124 ids) between the last relayed message (22:40 on 10/5) and 15:18 on 10/7,
about what a day and a half of ordinary traffic produces, and OpenMessage
received 4 of them. Pulling didn't help either: three app relaunches on 10/6
(each starts a shallow backfill) and six `Reconciling recent conversations`
runs on 10/7 put none of the missing rows into `messages.db`. On this install
the request/response calls themselves came back empty: after a relaunch at
15:56 on 10/7, with push working again, the startup backfill logged
`Fetched conversations count=0` and a deep backfill scanned 3 folders and
found 0 conversations, with no errors. That was a separate defect, since
diagnosed (see "Pulls that return nothing"): the phone had switched to
Google-account pairing and answered every pull with an account-switch notice
and no data, which libgm accepted as an empty response. Until the pairing is
fixed, no pull can confirm or repair delivery. A phone restart
ended the push stall; a re-pair was not tried and is not the first thing to
try. (Google Messages auto-updated on the phone at 02:07 on 10/6, an hour
after the last frame; nothing on hand says whether that caused it. The same
restart also cleared a separate IMS-stack SMS fault on that phone, which on
its own had not stopped RCS relaying from 10/3 to 10/5.)

**Detection.** Each platform in `freshness` now carries a `silence` block that
judges how long the transport has delivered nothing against that platform's own
baseline (`internal/freshness`): the hour-of-day profile of the 14 whole local
days before the silence began. On a v2-primary daemon it reads v2 inbox
receipts (each distinct message or conversation event a bridge hands to
ingest, before decoding); when readers use the legacy store, it reads that
store's incoming-message timestamps (outgoing rows don't count, so a failed
send can't reset it). A silence is a stall when:

- the profile expected activity in at least 6 of the silent hours, judged
  only when the baseline has at least 7 active days and a median of at least
  20 events per active day;
- or 16 hours have passed on a platform with that median over at least 3
  active days (so it also covers the days after an outage, while one burst on
  a pairing day doesn't count);
- or 72 hours have passed, whatever the baseline, so no platform stays fresh
  forever.

A stall sets `stale: true` with `stale_reason: "silent"` ("behind", the
relative rule, takes precedence). The top-level `silence_stalled` is true when
some platform's `stale_reason` is `"silent"`, so a platform dead and "behind"
for weeks doesn't hold it. The macOS app says to check or restart the phone
instead of "needs re-pairing", and posts one notification per silence episode;
a reconnect or an app relaunch during the same silence does not repeat it. If
an activity query fails during a silence, its last verdict is kept, marked
`carried_over`, with its silence length brought up to now and the length rules
applied again. A silence whose baseline can't be read is judged without one on
every refresh (`baseline_unavailable`), so only the 72-hour floor can fire.

```bash
om_curl http://127.0.0.1:7007/api/status | jq '.freshness.google | {stale, stale_reason, silence}'
```

From a terminal, `openmessage status` flags the same stall in its AGE column
(`⚠ silent 13h`: whole hours since the last event; `⚠ Nd behind` still takes
precedence). It shows the running app's verdict when the app serves the same
data dir and measured it on the source this command reads. Otherwise it
judges the store it opened with the same rule (`freshness.EvaluateSilence`,
default config): for instance with the app down or slower than 3s to answer,
on another data dir, on a build that predates the check, or with the app on
v2 while the CLI reads the legacy store. It reads the source the daemon would:
the v2 inbox when reads come from the v2 store, stored incoming messages
otherwise. The text under the table says who judged and why. It also names a
verdict judged without its baseline (only the 72h floor can fire, so a long
silence on a busy platform shows no warning) and a platform with no recorded
activity. `--json` carries each row's `silence` object under the daemon's
field names, with `silence_judged_by` (`daemon` | `local`) and a top-level
`silence_note`. A local verdict has no carry-over: if the activity query
itself fails, the note says so and the rows carry no verdict. Point it at the
app's store, or it judges the CLI default store, which is usually stale. On a
migrated (v2-primary) install also set `OPENMESSAGES_V2_PRIMARY=1`; drop it
otherwise, since without a v2 store the command exits with "no migrated
store":

```bash
OPENMESSAGES_DATA_DIR="$HOME/Library/Application Support/OpenMessage" OPENMESSAGES_V2_PRIMARY=1 openmessage status
```

On the 80-day Google history of the install that hit this, the rule flags
every silence longer than 16 hours once a baseline exists (the July and
August outages among them) and no ordinary night or weekend since 9/4, when
that history became continuous (the worst ordinary quiet stretch scored 5.0
of the 6 needed). It would have flagged this stall at about 13:45 on 10/6.
Silences that start in the day are flagged after about 7–8 hours; ones that
start in the evening after about 13–15 hours, with the 16-hour cap as the
bound. A day that an outage covers only in part still counts in a later
baseline and can delay a repeat detection by an hour or two.

**What a stall leaves behind.** Resuming does not bring back what the phone
skipped: after the 10/7 restart OpenMessage held 4 of the 124 row ids the phone
had created during the stall. Find the hole by the phone's row ids, which
advance with every message on the phone:

```bash
sqlite3 -readonly "$HOME/Library/Application Support/OpenMessage/v2/store.sqlite3" \
  "select cast(remote_message_id as integer) id, datetime(occurred_at_ms/1000,'unixepoch','localtime')
   from messages where account_id='google-primary' and remote_message_id glob '[0-9]*'
   order by occurred_at_ms desc limit 40"
```

Then recover it with a window backfill from just before the gap (next
section). Catch-ups now hand what they fetch to v2; before that, every fetch
wrote only the legacy `messages.db`, which v2-primary readers never see.

## Catch-up history reaches v2 as history frames

Google catch-ups (startup shallow backfill, the recent reconcile on
`listen_recovered` / `phone_responding_again`, deep and window backfill, phone
backfill, pending-media refresh) fetch with request/response calls, whose
replies never pass through the live long-poll tee. They used to write only the
legacy `messages.db`, so on a v2-primary install nothing they fetched was
visible to readers. Each catch-up now captures the current connection
generation's history ingress together with its client and hands every fetched
conversation and message to v2 as well:

- **Codec `google.protobuf.history`, own dedupe keys.** Same envelope as live
  frames, but a distinct inbox codec. On a v2-primary daemon, the silence
  detector (#190) and the SMS-path monitor (#191) select inbox rows by exact
  codec `google.protobuf`, so a reconcile right after a reconnect cannot reset
  a silence clock there. (On a legacy-primary daemon silence is read from the
  legacy store's incoming messages, which catch-ups have always written to.)
  History keys (`hmsg:`/`hconv:`) never collide with live keys, so a live push
  always gets its own inbox row and is applied and counted even when a
  catch-up fetched the same message first.
- **Fills gaps, never moves a binding.** A history frame inserts a message only
  when v2 lacks it, applies reactions only to messages it inserted, and never
  updates an existing row; the live channel owns updates (a general upsert
  from fetched data would resurrect deleted rows, revert edits and clobber
  reactions). It places a message only in the thread its wire id is bound to,
  or in a thread its own conversation snapshot created. A snapshot creates a
  thread only for an unbound id whose roster no existing thread answers to.
  Anything else is skipped and counted in `history_skipped`: an unbound id
  matching an existing thread's roster (the phone can hold two threads with
  the same people), a sender who isn't the bound 1:1 thread's peer, an unbound
  thread with no snapshot, or a snapshot that names a different thread than
  the one its id is bound to. That last case is a stale binding: after a phone
  swap or restore an id can still be bound to the old phone's thread, and a
  snapshot of another kind, another 1:1 peer or a fully disjoint group means
  nothing in that frame is filed there. A group v2 first saw through a live
  message frame is stored as direct, so its group snapshots count as
  contradicting it until a live conversation event corrects the kind; if that
  event never lands (quarantined, or dropped by libgm as old on reconnect),
  history stays skipped for that thread and only legacy has those messages.
  #176's id-space rebinding stays a live-channel repair. A frame fetched without a snapshot (the pending-media
  refresh) can't be checked that way; only an incoming 1:1 sender is. A skipped
  frame is re-evaluated when a later catch-up fetches it again, best effort:
  the worker drops the re-check when its queue is full, as it can be during a
  large re-fetch. Once a live frame has bound or corrected the thread,
  re-running a narrow window backfill gives it another chance.
- **No liveness.** History commits under the generation fence but records no
  supervisor activity, so a working pull path never masks a dead push path.
  When the generation ends mid-catch-up, the catch-up stops and stores nothing
  more, legacy included. The recent reconcile and the startup backfill store
  what they fetched for a conversation oldest first, so what they didn't store
  sits above what they did, and the next recent reconcile (which pages down to
  the newest stored message, at most 4 pages of 30) fetches it, unless a live
  message lands in legacy first and that reconcile stops above the remainder. A reconcile interrupted between pages
  stores nothing for that conversation. A deep or window backfill that stops
  has to be run again; a window run says so in `error_details`.
- **Counters.** `/api/status` → `v2_ingest.per_account.<account>`:
  `history_appended`, `history_deduped`, `history_imported`,
  `history_existing`, `history_conversations`, `history_skipped`. `appended`,
  `deduped` and `projected` count only live frames; shared counters such as
  `decoded_events`, `quarantined`, `empty_stubs_skipped` and the reaction and
  echo counters include history too. Backfill runs also report `history_teed`
  / `history_tee_failed` in `/api/backfill/status` (both stay zero on a
  legacy-only install).

**Recovering a window the live channel skipped** (for example after the phone
stopped relaying): run a window backfill from just before the gap. It lists
every folder, keeps conversations whose last message is at or after `since`,
and pages each one's messages until a page reaches older than `since`. When
the phone sends no cursor, it continues below the oldest message on the page
(by that message's id and time) and stops when a page brings nothing new; it
gives up on a conversation after 400 pages and reports that. Unlike
the recent reconcile it does not stop at the newest stored message, which sits
above the hole once push resumes; unlike a deep backfill it does not re-fetch
(and store a frame for) every message the phone has ever held.

```bash
om_curl -X POST http://127.0.0.1:7007/api/backfill -d '{"since":"2026-10-05T22:00:00-04:00"}'
om_curl http://127.0.0.1:7007/api/backfill/status | jq
om_curl http://127.0.0.1:7007/api/status | jq '.v2_ingest.per_account["google-primary"] | with_entries(select(.key|startswith("history")))'
```

`since` also accepts a `YYYY-MM-DD` local date or Unix milliseconds. A body
with `since` either starts a window or is rejected (400): unknown fields,
trailing data, bodies over 4 KB and Unix seconds are refused, so a typo can't
fall through to a full deep backfill. (An empty body, `{}` or `{"since":null}`
still means a deep backfill.) A run that couldn't start or stopped early says
so in `/api/backfill/status` `error_details`. Then confirm
the phone's row ids are present (they advance with every message on the phone):

```bash
sqlite3 -readonly "$HOME/Library/Application Support/OpenMessage/v2/store.sqlite3" \
  "select cast(remote_message_id as integer) id, datetime(occurred_at_ms/1000,'unixepoch','localtime')
   from messages where account_id='google-primary' and remote_message_id glob '[0-9]*'
     and cast(remote_message_id as integer) between <first> and <last> order by id"
```

All of this needs the request/response path to work. If the fetch replies are
empty (`Fetched conversations count=0` while the store holds history), nothing
can be recovered until that is fixed.

### Requests the phone never answers

Upstream libgm (`v0.2611.0`) gives up on a request the phone hasn't answered
within its 60 s default hard timeout (`responseHardTimeout`) once the relay
POST completes, honors caller `context.Context` deadlines, and fails every
waiting request on disconnect (unpair, reconnect replacing the client, or
shutdown). OpenMessage's fork adds `SetResponseHardTimeout`, which `newGMClient`
sets to `client.RequestTimeout` (35 s) so normal silent-phone calls (lookups,
sends, reactions, read receipts, and liveness probes) return
`libgm.ErrPhoneNotResponding` well inside the outbox's 60 s transport bound and
the Google supervisor's 75 s probe timeout. The Google send/read adapter also
enforces `client.WholeCallTimeout` (45 s) over the complete adapter operation
via `context.WithTimeout` so even a slow relay POST or slow lookup followed by
a silent phone stays inside 60 s and keeps unanswered lookups retryable
(`not_dispatched`) while marking unanswered sends and read receipts `uncertain`
and closing `phoneSilence`. Disconnected requests fail with
`libgm.ErrConnectionClosed`. Before hard timeouts were added, an unanswered
request waited forever and held the backfill guard until the process restarted.

- **A catch-up stops after its first unanswered request.** Every later
  request in the same run fails at once without reaching the phone, with
  `skipped: an earlier request in this Google catch-up got no answer`
  wrapping the first error. A run against a silent phone therefore ends about
  35 s after relay completion for its first unanswered request and releases the
  guard.
  - Startup, deep and window backfills count each skipped fetch in
    `/api/backfill/status` `errors` / `error_details`.
  - The recent reconcile and the pending-media refresh log it.
  - Run a backfill again once the phone answers. When the ditto pinger sees
    the phone respond again, it starts a recent reconcile on its own
    (`phone_responding_again`).
- **Sends.** A pre-dispatch conversation lookup the phone never answers times
  out after 35 s (`client.RequestTimeout`) once the relay POST completes (or at
  45 s `client.WholeCallTimeout` overall), stays `not_dispatched`, and remains
  safely retryable (with phone-silence backoff). A `SendMessage` or
  `SendReaction` call the phone never answers is bounded by the same 35 s
  per-request phone timeout and 45 s whole-operation deadline inside the
  dispatcher's 60 s transport call timeout. Because the server may already have
  accepted the send, the outbox records it as `uncertain`, closes
  `phoneSilence`, and never sends it again. The legacy HTTP send keeps its
  idempotency claim, so a retry with the same key gets 409. The legacy
  scheduler (legacy-primary daemons) treats a scheduled SMS the same way: any
  SendMessage error other than an auth rejection or no client (an unanswered
  request, a disconnect, a network or server error) marks it `failed`, noting
  it may have gone out, instead of re-sending it with a new TmpID. It does the
  same for a scheduled WhatsApp send, unless the bridge marks the error
  `ErrSendNotDispatched`. While the phone stays silent, outbox intents are
  held, so the dispatch loop waits on the phone at most once per window (see
  "Every send stuck behind one that never returned").
- **What you see.**
  - A timed-out INBOX listing shows in `google.pull_health` as
    `last_outcome: error` with `last_error` containing
    `phone did not respond to request in 35s`.
  - A request the phone answered only with the Google-account notice still
    fails as `no_payload` (see "Pulls that return nothing"), even when the
    hard timeout cuts it off.

## SMS stopped while RCS works: the phone's SMS path

**Symptom:** from 2026-10-03 16:16 to 2026-10-07 15:29 EDT the user's Pixel
received and sent no ordinary SMS, while RCS chats over data kept arriving. It
surfaced days later, when verification codes never came. The cause was on the
phone: its IMS stack lost its SMS layer
(`ImsStack: [GII-ImsSmsImpl]sendSms failed: mReady=true, mSmsTL is null: true`).
**A full phone restart fixed it; "Reset mobile network settings" does not**,
because that restarts `com.android.phone` and `rild` but not
`com.android.imsstack`.

Per-platform freshness could not see it: SMS and RCS both land as Google
Messages traffic, RCS kept Google the newest platform, and `behind_days` stayed
0. `/api/status` now judges the SMS path on its own:

```bash
curl -s http://127.0.0.1:7007/api/status | jq '.freshness.google.sms_path, .freshness.sms_path_stalled'
```

`stalled: true` (reason `sms_silent_rcs_flowing`) means three things hold:

- **SMS silent past its usual pace:** no incoming SMS or MMS for at least 24
  hours, and long enough that at this phone's usual pace about six separate
  arrivals would have come (`expected_arrivals` of 6 or more).
  - The pace (`arrivals_per_day`) counts texts within 30 minutes of each other
    as one arrival, so a burst of codes counts once.
  - It is measured over the 28 days before the last SMS.
  - For the install it was calibrated on, the pace is about 5.8 a day, so the
    bar is about 25 hours.
- **The phone's texting is regular enough to judge:**
  - In those 28 days the phone went a whole 24 hours without any incoming SMS
    at most once (`long_gaps` of 0 or 1).
  - The shorter gaps, the time it kept its usual rhythm, add up to at least 21
    days (`regular_span_ms`), with at least 10 arrivals. A long gap never
    counts toward the 21 days.
  - The one allowance keeps an earlier outage of up to about a week from
    blocking the next. A longer earlier outage, or a second one within the 28
    days, withholds judgment (`thin_baseline`) until it leaves the baseline.
  - No calendar or time zone enters, so travel and daylight-saving changes
    cannot move the verdict.
  - A phone that gets texts only on weekdays goes two days without one every
    weekend, and is never judged (`thin_baseline`). Nor is a phone whose
    clusters of texts give it less than 21 regular days in the 28.
  - A phone that gets one text a day at a random time of day goes a whole day
    without one at about half its gaps, and is then not judged. If at most one
    gap reaches 24 hours it is judged, and at one arrival a day a stall takes
    about six days to flag.
- **RCS is flowing now:** at least 3 incoming RCS messages in the last 24 hours,
  the newest within 3 hours.

`last_sms_ms` stays fixed for the whole outage, so it identifies the episode.
The verdict can switch between `sms_silent_rcs_flowing` and `rcs_quiet` during
an outage when RCS pauses for a few hours (overnight, say). Alert once per
`last_sms_ms`, not on each switch.

The other reasons:

- `sms_recent`
- `within_usual_pace`: silent past 24 hours, but not yet unusual for this phone.
- `rcs_quiet`: RCS stopped too, so it cannot be pinned on SMS. The relay-silence
  check in `freshness.google.silence` (section "Google Messages silent while
  'connected'") covers that case.
- `google_unreachable`: the daemon itself is disconnected from the phone, or
  the phone is not responding.
- `history_stale`: the inbox could not be reloaded for 15 minutes.
- `thin_baseline`
- `no_sms_history`: the block is then left out.

It never sets `stale`: the macOS app reads a stale Google entry as "needs
re-pairing", and this called for a phone restart.

How it classifies, and why. The v2 `inbox` keeps every Google frame's raw
protobuf, and only there does the transport survive (the projected tables and
the legacy store label all Google traffic `sms`). Each incoming message
(`MessageStatus` `INCOMING_*`, not from the account owner) is labelled by its
own type, `Message.Type` (field 11: 1 SMS, 2 and 3 MMS, 4 RCS), and only when
that is missing by its conversation's type, `Conversation.Type` (field 22: 1
SMS, 2 RCS). The conversation type is the weaker signal: on 2026-10-05 a new
one-to-one chat reported SMS for its first 36 seconds before switching to RCS,
and its first message (type 4) would otherwise have read as SMS recovering in
the middle of the outage. RCS chats also fall back to SMS for single messages.
Each message counts once, at its own timestamp capped at receipt, because
Google re-sends months-old messages when a thread refreshes; frames with no
timestamp and contentless stubs are skipped, and frames sharing IDs but timed
more than an hour apart are separate messages (Google IDs are device-local,
and a phone swap reuses them). Calibration on that install, replayed as live checks saw it (a frame counts
only once received):

- **9/4 to 10/4:** quiet. The longest normal gap between incoming SMS over that
  stretch was 19.2 hours.
- **10/4 17:10 EDT:** flags the outage, 24.9 hours after the last SMS.

Simulated with texts in waking hours and RCS hourly (seeded tests in
`internal/freshness/smspath_test.go`):

- **Weekday-only texters:** it never fired over 26 weeks, holidays included.
- **Clustered texters** (nine busy days in every 27): it never fired over 135
  days (five cycles).
- **Daily texters whose texts come at random:** at most two false alerts in
  330 days at one to ten arrivals a day. That is the statistical floor: a long
  random lull looks like an outage.

Only daemons running v2 ingest (`OPENMESSAGES_V2_INGEST=1`, implied by
v2-primary) publish the block.

Known limits:

- **Pooled carriers:** SMS and MMS are pooled, and so are the SIMs of a
  dual-SIM phone, so one SIM losing SMS while the other still gets texts goes
  unseen.
- **Quiet RCS:** nothing can be judged while RCS is quiet too.
- **Regular quiet spells:** a quiet spell that follows 21 days of regular
  texting (time covered by gaps under a day) looks the same as an outage, so
  it is judged and can alarm: a monthly lull of a few days, or 22 busy days
  followed by quiet ones (intended; tested).
- **Relay stalls:** the monitor reads only live frames (codec
  `google.protobuf`), not catch-up history (`google.protobuf.history`, see
  "Catch-up history reaches v2"). Messages the server replays after a
  reconnect (`is_old`) arrive as live frames and count at their own times, so
  they fill the gap. When the live channel never re-delivers what a relay
  stall of a day or more held back (see "What a stall leaves behind"), the
  stall leaves a long gap in the baseline, which uses up the one allowance
  for the next 28 days.
- **Lookback:** the daemon reads 42 days of frames, so an outage longer than
  about two weeks loses part of its baseline and can stop being judged.
- **Deliberately offline phones:** a phone kept off the cellular network on
  purpose (abroad without roaming, for example) looks the same as a broken SMS
  path.
- **Exact replays:** event times alone cannot replay history exactly. A
  faithful replay must also drop frames not yet received at each instant.

`openmessage status`, run with `OPENMESSAGES_V2_PRIMARY=1` and
`OPENMESSAGES_DATA_DIR` pointing at the app's data dir, prints the verdict as a
"Google SMS:" line and as `google_sms_path` in `--json`. It reads the inbox
directly, so it cannot tell whether the daemon reaches the phone right now and
never reports `google_unreachable`; `/api/status` is the authority.

**What to do when it fires:** unless the phone is off the cellular network on
purpose, restart it. If texts still fail, read the phone's own logs over adb (`dumpsys isms`, and
`logcat -b all | grep -E 'mSmsTL|onSendSmsResult|SEND_SMS|InboundSmsHandler'`)
before blaming the carrier or the signal.

## MCP serving — exactly one process may own live transports

**The failure mode (empirically confirmed 2026-07-20):** `openmessage serve
--mcp-stdio` used to start the **full transport stack** — the Google,
WhatsApp, and Signal supervisors auto-started in every serve mode. MCP hosts
(Claude Code via `~/.mcp.json`, Claude Desktop) spawn one such process **per
session**, each connecting with the **same WhatsApp device credentials and
signal-cli account as the running app**. WhatsApp treats that as a second
device login and kills the session — a fresh pairing at 20:40:41 was dead with
`401: logged out from another device` by 20:41:07, seconds after two Claude
MCP processes spawned. Concurrent signal-cli pollers likewise corrupt/deauth
Signal (the 2026-07-13 WhatsApp logout and Signal's `needs_reauth` death were
this same fratricide). `instance.lock` never protected against this — only
`backup` and `migrate` honor it.

**The fix: MCP client mode.** `serve --mcp-stdio` with no other transport
(the exact shape MCP hosts spawn) is now a **transportless client** of the
running app:

- **Zero transport supervisors, zero dispatchers, zero sync loops, zero
  schedulers, zero telemetry.** The app daemon owns all of those. Regression
  tests: `TestRunServeMCPStdioStartsZeroTransportSupervisors` (cmd) and
  `TestBuiltBinaryMCPStdioClientShapeStartsNoTransports` (binary-level).
- **Reads stay local** (store attach, WAL-safe). At startup the client probes
  the daemon (`/api/status`); if the daemon serves the same data dir and
  reports v2-primary, the client reads the v2 store. With the daemon down it
  falls back to `OPENMESSAGES_V2_*` env exactly like `openmessage read`.
  If `OPENMESSAGES_DATA_DIR` is unset, the client adopts the data dir the
  daemon reports — set it explicitly in the MCP config anyway (see below).
- **The store opens repair-free** (`app.NewClient`): the startup repair
  sweeps (legacy artifacts, contentless recency, tapbacks, empty stubs,
  WhatsApp media placeholders) run only in store-owning entrypoints
  (`app.New` — the daemon and write-capable CLI commands). One client spawns
  per Claude session, so dozens of concurrent sessions must not each burst
  repair writes into the live `messages.db`. The read-only CLI
  (`read`/`status`) opens the legacy store the same way. Regression tests:
  `TestNewClientPerformsNoStoreWrites` (internal/app),
  `TestRunServeMCPClientDoesNotRepairStore` and
  `TestOpenCommandReadSourceLegacyDoesNotRepairStore` (cmd).
- **The v2 store opens without migrating** (`sqlite.OpenWithoutMigrating`):
  only the store's owner applies schema migrations, i.e. the daemon as the
  first step of building its v2 stack, plus `repair` and cutover. A migration
  holds SQLite's write lock for its whole run (index builds take seconds on a
  large store) and the daemon's writers give up after the 5 s busy timeout,
  so a client migrating under the running app would drop inbox appends. A
  client binary newer than the store refuses it with "quit and reopen the
  OpenMessage app"; one older than the store refuses it as "newer than
  supported". Regression tests: `TestOpenWithoutMigrating*`
  (internal/storage/sqlite), `TestOpenCommandReadSourceNeverMigratesTheV2Store`
  and `TestRunServeMCPClientNeverMigratesTheV2Store` (cmd).
- **Sends/reactions route through the daemon** (sends: `/api/v1/outbox` on
  v2, `/api/send` on legacy; reactions: `/api/v1/outbox/reactions` on a
  v2-primary app, `/api/react` otherwise), like the CLI has done since PR
  #140, with the same do-not-resend idempotency contract. With the app closed,
  send tools return an actionable "start the OpenMessage app" error — they
  never fall back to opening their own connections.
- **A conversation send refuses an app that serves another store.** A
  client pinned by `OPENMESSAGES_DATA_DIR` reads its own store while the app
  serves another. Migrated stores derive a Google conversation's ID from its
  thread number, so an ID read here can name another person's thread in the
  app's store. The client also picks its read store when it starts, so an app
  that starts or switches stores later reads the other one.
  `send_to_conversation` and `send_media_to_conversation` compare the app's
  `auth.data_dir` and `v2_primary` with the client's and refuse a mismatch.
  `resolve_contact_routes` then calls no route sendable and gives the reason
  in `send_blocked_reason`. Fix the data directory or restart the MCP server.
- **Transcripts save through the daemon too** (`/api/transcript`), so
  `set_message_transcript` never writes the live `messages.db` from the
  client. `draft_message` still writes it from the client, and so does
  `import_messages` on a legacy-primary install. On a v2-primary install `set_message_transcript` refuses, in the
  client and in the app: transcripts live only in the legacy store (the v2
  store has no place for them, and `migrate` counts and drops them), and the
  message reads that show transcripts, the read tools and the web UI's
  conversation view, serve v2 there, so none would show one saved to legacy.
- Escape hatches: `--transports` forces the old standalone full-stack stdio
  behavior (only for machines where the MCP process is the *only* OpenMessage
  process, ever); `--no-transports` strips transports from a **legacy-mode**
  web/SSE shape (degraded debug instance: local reads work, sends fail with
  "not connected"). On a **v2-primary** install a `--web --no-transports`
  process refuses to start — the v2 read path there needs the dispatcher
  stack — so use the MCP client shape or `openmessage read` for store access
  instead.

**MCP config (`~/.mcp.json`) for a macOS app install:**

```json
"openmessage": {
  "command": "/Applications/OpenMessage.app/Contents/Resources/openmessage",
  "args": ["serve", "--mcp-stdio"],
  "env": {
    "OPENMESSAGES_DATA_DIR": "/Users/<user>/Library/Application Support/OpenMessage",
    "OPENMESSAGES_V2_PRIMARY": "1"
  }
}
```

Pin `OPENMESSAGES_DATA_DIR` to the app's dir so reads, the control token, and
daemon-truth detection all line up (two-data-dirs trap above). On a migrated
(v2-primary) install, also set `OPENMESSAGES_V2_PRIMARY=1`. The message-read
tools serve the v2 store there, and the legacy `messages.db` keeps taking
writes but differs from v2 (see "The legacy store keeps taking writes on
v2-primary" above), so this keeps MCP reads on the v2 store even when the app
isn't running or predates the `auth.data_dir` status field (drop the line on
a non-migrated install).

**Run the app's own binary, not a copy.** The MCP client opens the same SQLite
stores as the app, and a binary at a different schema version than the store
refuses it when it starts. The backend inside the app bundle matches the store
once the deployed app has started, so a client started after that can't drift.
On 2026-10-21 a deploy added
migration 0011, and the July copy at `/usr/local/bin/openmessage` failed with
`database schema version 11 is newer than supported version 10`, so every new
MCP session's openmessage server exited at startup. Point the PATH binary at the
bundle too (it is root-owned, so this needs `sudo` once):

```bash
sudo ln -sf /Applications/OpenMessage.app/Contents/Resources/openmessage /usr/local/bin/openmessage
```

An MCP server checks the schema only when it starts. One started before a
deploy keeps running the old build against the new store, so after a deploy
that adds a migration, restart the MCP servers of open sessions. One started
during a deploy fails: during a full deploy (`rm -rf` then `cp -R`) the bundle
is briefly absent, and if the deploy adds a migration, the new binary is ahead
of the store until the new app's first start (`ErrMigrationPending`, "quit and reopen the OpenMessage app").

**Because sessions now run the bundle's binary, never overwrite it in place.**
On macOS, `cp` over an executable that a process is running makes every later
run of that path die (exit 137, kernel log `CODE SIGNING: ... rejecting invalid
page`), even after the old process exits. Quitting the app does not stop MCP
servers, so swap the file by rename (below). A path already broken this way is
repaired by renaming a fresh copy over it.

**Never** configure MCP to run plain `serve`, `serve --web`, `serve --mcp-sse`, or
`serve ... --transports` alongside the app: those are daemon shapes and will
fight the app for the WhatsApp/Signal sessions exactly as described above.

## The watchdog + staleness sentinel (Max's install)

The app can die silently and take every platform's sync with it. On
2026-07-29 it died at about 19:56 (probably jetsam during a day of
memory-pressure kills; no crash report survives). Nothing relaunched it, and
the v2 inbox received no frame from any platform from 19:50 that evening until
23:46 on 7/31. Since then a launchd agent,
`com.maxghenis.openmessage-watchdog`, has run
`~/dotfiles/bin/openmessage-watchdog` every 5 minutes. It relaunches a dead or
hung daemon, and it alerts when the daemon is up but a platform has gone
quiet.

This section follows the script's code on Max's local dotfiles `master` at
`2538865` (2026-10-09). The script's header comment summarizes the checks but
is incomplete: it leaves out the inbox-read alert and the parse-error path,
and it lists a top-level `projection_stalled` check that never fires (the
daemon publishes that flag inside `freshness`).
launchd runs the working-tree file, so editing it, or checking out another
branch in `~/dotfiles`, changes live behavior within 5 minutes. Try changes on
a copy ([testing a change](#testing-a-change)).

- Health: `~/.local/state/openmessage-watchdog/health.txt`, rewritten by every
  run, says what the last run did and every alert it raised or held back
  ([reading it](#healthtxt-what-the-last-run-saw)). Read it first: a clean run
  writes nothing to the log.
- Log: `~/Library/Logs/openmessage-watchdog.log`.
- Script stderr, including Python failures:
  `~/Library/Logs/openmessage-watchdog-launchd.log`. From 2026-09-15 to 09-20,
  `/usr/bin/python3` refused to run (an unaccepted Xcode license), every
  staleness check was off, and the main log said nothing about it. Since
  dotfiles `9a20c28` such a run logs `staleness checks did not run: python3
  exited N (<last stderr line>)` and lists the same text as an `alert:` line
  in `health.txt`. It posts no notification. The parenthesis holds the last
  line of the Python block's stderr, cut to 160 printable characters, and is
  left out when that line is empty. The whole stderr also lands in
  `python.stderr` in the state dir, rewritten by every run where the daemon
  answered. A run with no status data (python3 failed, or the status wasn't
  valid JSON) leaves the disconnect and repair counters as they were. Before
  `9a20c28` such a run zeroed them and logged `reconnected: <platform>` and
  `google repair cleared`, so an episode that had already notified and
  outlasted the gap notified again once data came back, and one that hadn't
  yet started its count over.
- State: `~/.local/state/openmessage-watchdog/` holds `consecutive_fails`,
  `last_action_epoch` (the relaunch throttle), `down_since` (the current
  outage's first failed probe), the episode counters `disc_<platform>` and
  `repair_google` with their start times `disc_since_<platform>` and
  `repair_since_google`, one `alert_<key>` cooldown stamp per alert
  (deleting one re-arms that alert), `append_errors` (see the
  `append_errors` alert below), `paired_<platform>`, the pairing state the
  watchdog last recorded (`1` or `0`; a loss deferred by the cooldown stays
  `1` until it is announced), `python.stderr` and `health.txt`. Times are
  epoch seconds. Deleting a `paired_` file makes the platform's next unpaired
  run a first sighting, which is only logged.

  Since dotfiles `2538865` a platform name from the status is encoded before
  it names a file or appears in an alert key, the log, health.txt or a
  notification. Lowercase ASCII letters, digits and `._-` stay, and every
  other byte becomes `%XX`, so `Signal` would be `%53ignal`. A name whose
  encoding runs past 64 characters is cut to its first 40, plus `~` and 16
  hex digits of its SHA-256. The daemon's platform keys (`google`,
  `whatsapp`, `signal`) encode to themselves, so the state files kept their
  names. Before `2538865` a name went in raw. A `/` in it, or a name past the
  file-name length limit, made its stamp writes fail, so its alert notified
  on every run. Names differing only in case shared a file, since the volume
  ignores case: a status with `signal` paired and `Signal` unpaired
  announced a lost pairing every 6 hours.

  Since dotfiles `ea25916` every counter and time is read through
  `read_state`. A file that isn't a canonical decimal (digits only, no
  leading zero, at most 18 digits; an empty file fails too), or a time later
  than the run's clock, is logged as `state file <name> was damaged
  ('<content>') - removed, read as 0` (or `was in the future (…)`), deleted,
  and read as 0, which is how a missing file reads. `<content>` keeps only
  the letters, digits, spaces and `._:-` of the file's first 64 bytes, cut
  to 40 characters, so a rejected `+5` logs as `'5'`; look at the file before
  the next run deletes it. A counter restarts, a cooldown stamp lets its
  alert through, the relaunch throttle lifts, and a start time restarts at
  that run. A file is checked only when a run reads it, so a damaged stamp
  stays until its alert next comes up. `paired_<platform>` is compared as a
  string. `append_errors` has its own check on runs whose status has ingest
  accounts: it logs `state file append_errors was damaged (…) - bad fields
  read as 0` and rewrites the file at the end of that run instead of
  deleting it. An answered run without accounts (or without status data)
  reads its bad fields as 0 without a log line; down and skipped runs don't
  read it.
  Before `ea25916` most of these values went straight into bash arithmetic:
  a word ended any run that did arithmetic on it (a down run for
  `consecutive_fails`, a due relaunch, an alert or episode whose condition
  held), `08` in a stamp stopped the alert loop at that key on every run
  (losing that alert and every line after it), and a future
  `last_action_epoch` throttled every relaunch until 30 minutes after the
  clock passed it.
- Loaded? `launchctl list | grep openmessage-watchdog`.

### Relaunching a dead or hung daemon

A run first skips, logging why, if the `watchdog-disabled` flag exists
([parking it](#parking-the-launchd-watchdog)), if a process is running
`openmessage pair` by path or name (`pgrep -f
'(^|/)openmessage[ ]pair( |$)'`), or if `/Applications/OpenMessage.app` is
missing. Until 2026-10-08 that check matched any command line containing the
phrase, including a grep for it and a test's `pgrep` stub; a stub made it skip
live runs that day.
A skipped run doesn't probe the daemon and leaves the fail count and the
episode counters where they were, but it deletes `down_since`, the outage
clock: nothing watches the daemon while runs skip, so the next failed probe
starts a new outage. Otherwise it fetches
`http://127.0.0.1:7007/api/status` with a 5 s timeout, sending the app's
`control.token` as a Bearer header that curl reads from stdin
(`OPENMESSAGE_WATCHDOG_TOKEN_FILE` overrides the path). A `401` means the
daemon answers but refused the token: the run resets the fail count and the
outage clock, never relaunches, names the problem in health.txt (`answered
/api/status with 401: …`), posts "Watchdog can't read OpenMessage status"
at most once per 6 h, and skips the staleness checks. Otherwise the probe
fails when the reply doesn't contain the string `"connected"`: connection
refused, no answer within 5 s, or an error body. Any real status payload
passes, even with every platform down. The probe tests that the daemon
answers, not that platforms are up.

- **No app process** (`pgrep -x OpenMessage`, the Swift wrapper): on the 2nd
  consecutive failure it runs `open -ga OpenMessage`. That launches by name,
  so if the wrong build comes up, run the audit in [bundle-id
  shadowing](#bundle-id-shadowing--only-one-app-may-claim-comopenmessageapp).
- **App process running** (a hung backend, or a backend that died and that the
  app did not restart: it restarts a backend it launched at most 3 times in a
  row, and never one it reused): on the 3rd consecutive failure it asks the app
  to quit, sends `pkill -x OpenMessage` (SIGTERM) if the app is still running
  10 s later, waits 3 s, and relaunches. It never signals the
  `openmessage serve` backend itself, and the relaunched app adopts its own
  bundle's `openmessage serve` if one is still listening on 7007 instead of
  starting another. If a relaunch didn't help, check
  `lsof -nP -iTCP:7007 -sTCP:LISTEN`. This path first ran on 2026-10-08 at
  12:22, after a reused backend died under a running app.

It relaunches at most once per 30 minutes, counted from its own last relaunch
(manual restarts don't count), to stay clear of Google's reconnect throttling
([don't over-reconnect](#dont-over-reconnect)). Every relaunch posts "Daemon
was down - relaunched the app", in both cases; `quitting hung app` in the log
tells them apart. Before the token change (dotfiles `012c4d7`), the probe
sent no token, so against an enforcing daemon every probe would have read as
an outage and relaunched a healthy app every 30 minutes.

The outage clock, `down_since` (`daemon_down_since` in health.txt), starts at
an outage's first failed probe and survives relaunches and throttled runs. An
answered probe deletes it, and so does a skipped run. Every failed probe lists
`daemon not answering since <time> (N failed probe(s) in a row) - messages are
not syncing` in health.txt. N is the fail count, which a relaunch resets, so
it starts over while the time stays. A skip does the opposite: it restarts
the time but keeps the count. After a skip, N can include probes that failed
before `<time>`, and with no app process a count left at 1 means the first
failed probe after the skip relaunches.

### Staleness alerts

While the daemon answers, the script reads `/api/status` for the "app up,
platform silently dead" class. It only alerts; platform recovery stays with the
in-app supervisors. It alerts on:

- a paired platform (`paired` true, `connected` false) on 3 consecutive runs
  that read the status. That is 10–15 minutes while the Mac is awake, and
  longer across sleep, because launchd skips the runs that fall while it is
  asleep. Runs where the daemon is down, the watchdog skips, or the status
  couldn't be read neither count nor break the streak;
- `google.needs_repair` on 3 consecutive runs that read the status;
- `google.repairs_paced >= 3` (key `repairs_paced`): at least three cookie
  repairs since the daemon started had to wait out the daemon's own minimum
  repair interval (90 s by default), so something is revoking the cookies
  within minutes. The counter never resets while the daemon runs, so the alert
  repeats until the daemon restarts, even after the churn stops;
- `google.pull_health.empty_with_local_history` (key `pull_empty`; daemons
  with PR #193): the latest INBOX listing or targeted lookup returned no data
  while the store held at least `threshold` (10) Google conversations, so
  catch-up is broken even if push still flows
  ([pulls that return nothing](#pulls-that-return-nothing-phone-switched-to-google-account-pairing)).
  The text gives the store's count and the time since the daemon last
  recorded a pull (a listing of any folder or page, or a targeted lookup,
  whatever its outcome; message fetches and the lookups sends make don't
  count), as in "Google pulls return no data while the store holds 1048
  conversations (last pull 1m ago)". It adds "phone switched to
  Google-account pairing; re-link or switch back to QR (d1088)" when
  `account_switch` is true. The flag changes only when another first-page
  INBOX listing or targeted lookup gets an answer (a transport or auth error
  doesn't count), so after a fix the alert can repeat every 6 hours until one
  does. A large age means nothing has re-tested the flag; a small one doesn't
  mean it was re-confirmed. A daemon restart resets it: `pull_health` lives in
  the backend's memory, so the alert stops until the new process's first
  INBOX listing or targeted lookup (normally the startup backfill's or a
  reconcile's) re-tests it. The check is skipped when `google.paired` is
  `false`, and a missing `pull_health` (a daemon before #193, or one that
  hasn't recorded a pull since it started) raises nothing. It first fired on
  2026-10-09 at 03:40;
- `freshness.<platform>.projection_stalled` (key `proj_<platform>`; v2-primary
  daemons only): the platform's newest message in the v2 read store is more
  than 5 minutes older than its newest in the legacy store, or the read store
  has no rows for a platform the legacy store has. It compares newest
  timestamps, not ingest delay, so a gap left in the past keeps it true
  indefinitely. Skipped for a platform whose status block says `paired` is
  `false`;
- a platform's newest received message
  (`freshness.<platform>.latest_received_ms`, or `latest_ms` if it has
  received nothing) more than 48 h older than
  `freshness.newest_ms` (key `behind_<platform>`). `newest_ms` is the newest
  message of any kind on any stored platform, including the platform's own
  sends. The premise is that traffic elsewhere proves the pipe works, but the
  alert always says "while other platforms flow", even when the newer message
  is the platform's own send. A platform with no rows in the read store never
  trips this check; only `proj_<platform>` catches it. Skipped for a platform
  whose status block says `paired` is `false`;
- no message, sent or received, on any platform for more than 24 h (key
  `all_quiet`). With WhatsApp and Signal unlinked this works as a Google
  silence alarm: it fired at 24, 30 and 36 h during the 2026-10-06 stall;
- v2 ingest `quarantined` above 0, summed over accounts (key `quarantine`);
- v2 ingest `append_errors`, summed over accounts, above the count the
  watchdog has already reported (key `append_errors`). PR #195 makes the
  daemon count failed attempts to append a captured Google, WhatsApp or
  Signal frame to the v2 inbox (a replayed Signal line that fails again
  counts again). Daemons built before #195 always report 0 here, so only
  attempts a #195 daemon counted can reach this alert (or a damaged state
  file).
  The alert names each failing account, as in "3 failed attempt(s) to
  append to v2 ingest (google-primary 3)";
- Signal `receive_recovery.pending_count >= 5` (key `signal_recovery`). This
  check doesn't look at pairing;
- a platform whose `paired` was `true` on an earlier run and is now `false`
  (stamp `alert_unlinked_<platform>`). The notification reads "No longer
  paired: <platforms> - check the app; relink unless that was intended",
  because `paired: false` is not always a deliberate unlink. Google's
  server-side logout (`GaiaLoggedOut`) deletes the session file `paired` is
  read from, whatsmeow's `device_removed` deletes the WhatsApp device store,
  and a WhatsApp or Signal bridge that fails to start reports `paired: false`
  with a `last_error`. A platform first seen unpaired (no `paired_<platform>`
  file) is only logged, as `unpaired: <platform> - staleness alerts paused
  until it is relinked`; a relink logs `paired again: <platform> - staleness
  alerts resume`;
- a paired, connected platform whose silence outlasts its own baseline, by
  the rule in
  [Google Messages silent while "connected"](#google-messages-silent-while-connected-the-phone-stopped-relaying).
  How it is reported depends on the daemon:
  - A daemon with PR #190 publishes `freshness.<platform>.silence`. The app
    posts one `<platform> has gone quiet` notification per silence episode (if
    its desktop notifications are on), and the chief-of-staff watcher
    (`com.maxghenis.cos.openmessage-health-watch`) relays Google's verdict to
    Max on Telegram. The watchdog only logs it, as a `note:` line on every run.
  - On an older daemon with v2 ingest enabled, the watchdog computes Google's
    verdict itself from `v2/store.sqlite3` (constants mirrored from
    `internal/freshness`), marks the alert "(watchdog estimate)" (key
    `silent_google`), and lists it first so that it leads the notification,
    unless a lost pairing is announced in the same run, which goes ahead of
    it. If it can't read the inbox, it raises `silence_check` instead, at
    normal priority. It skips this whenever any platform publishes a
    `silence` block.

  To see which applies, run
  `om_curl http://127.0.0.1:7007/api/status | jq '.freshness.google.silence'`.
  With the daemon answering, `null` almost always means it predates #190 (a
  #190 daemon also omits the block when Google has no recorded activity or its
  first activity query fails), and then the watchdog's estimate and
  `all_quiet` are the only silence alarms.

### How alerts repeat

Each run posts at most one macOS notification: its first fresh alert, plus
"(+N more - see log)" when there are others. A lost pairing always goes first,
as one alert naming every platform announced in that run. The log has each
alert as `ALERT: …` and the notification as `NOTIFY: …`. A `NOTIFY:` line
records the attempt, not that macOS showed it. The notification goes inside an
AppleScript string literal, and parts of its text come from the daemon or from
Python errors (Signal's `last_issue_reason`, the `silence_check` error), so
since dotfiles `aaeefc3` it drops every `"` and `\` from the text. The
`NOTIFY:` line and health.txt keep them. Before `aaeefc3`, a quote or a
backslash in that text could keep the notification from compiling, and a
quote could end the literal early and turn the rest into AppleScript.

- The disconnect and `needs_repair` alerts count consecutive runs that read
  the status and notify once, when the count reaches 3, so one notification
  covers the whole episode. The count resets on any run that reads the status
  without finding the condition, including one where the platform became
  unpaired, so
  `reconnected: <platform>` and `google repair cleared` in the log don't
  prove a recovery. Runs where the daemon is down, where the watchdog skips,
  or where it got no status data (python3 failed, or the status didn't parse)
  leave the count where it was. Each episode's first check is kept in
  `disc_since_<platform>` or `repair_since_google`, deleted when the count
  resets. From the 3rd check on, every run that sees the condition lists the
  episode in health.txt with that start, while the notification still fires
  only at the 3rd. A count found without its start file (one from before
  `9a20c28`, or a damaged file) starts the clock at that run.
- Every other alert has a 6-hour cooldown per key. While the condition holds,
  the first answered run at least 6 hours after the key's last stamp alerts
  again; runs in between log `suppressed (cooldown): <key>`. Every alert in a
  run is stamped, not only the one the notification shows. Alerts that start
  together therefore stay in lockstep, and one that is never first only ever
  shows up as "+N more". Stamps aren't cleared when a condition clears, so a
  recurrence within 6 hours stays silent.
- `append_errors` alerts on growth, not while a condition holds, because the
  daemon keeps the count for the life of its process. The state file
  `append_errors` holds the `append_errors` and `appended` sums from the last
  run that saw accounts, the count already reported, attempts carried over a
  restart, and the listening backend's identity (PID and start time). A run
  alerts when the sum is above the reported count (or attempts are carried)
  and the `alert_append_errors` stamp is at least 6 hours old. A count that
  stays flat never posts another banner, so deleting the stamp alone doesn't
  repeat it; delete the `append_errors` file too. Growth inside the 6 hours
  logs `suppressed (cooldown): append_errors (<sum>, last alert reported <n>)`
  (plus `, <k> from before a restart` when attempts are carried) and is
  reported by the first run after it, as "N failed attempt(s) to append to v2
  ingest, M since the last alert (…)". When another alert leads the run's
  notification, it logs `deferred: append_errors …` and waits for a run it
  leads, so it never appears only as "+N more".
- The baseline goes back to 0 when the backend restarts: exactly one process
  listens on the port and its PID or start time (read with `lsof` and `ps` in
  UTC, so a time-zone change is not a restart) differs from the last one seen,
  or either sum is lower than on the last run that saw accounts. No listener,
  several, or a failed `lsof` leaves the identity unknown for that run, and
  only the sums can show a restart. Attempts the watchdog saw but had not
  reported yet are carried into the next alert ("…, and N more seen before the
  backend restarted", or "N failed attempt(s) to append to v2 ingest before
  the backend restarted" when the new backend has none). When the old count
  was above 0, the reset is logged as
  `append_errors baseline reset: backend restarted (…)` with the number
  carried. A run whose status has no accounts under `v2_ingest.per_account`
  leaves the state alone.
- A lost pairing is announced once per change. If the platform's previous
  lost-pairing notification was less than 6 hours ago, the run logs
  `suppressed (cooldown): unlinked_<platform>` and leaves `paired_<platform>`
  at `1`, so later runs retry and it goes out on the first run 6 hours after
  the previous one, if the platform is still unpaired then. A relink in the
  meantime logs nothing, since the stored state never left paired.
- If `/api/status` contains `"connected"` but isn't valid JSON, the run logs
  `status parse error: …`, lists it in health.txt, checks nothing else in the
  response, and posts no notification. health.txt can still list a saved
  `append_errors` remainder on such a run.

Consequences worth knowing:

- The trailing and projection checks skip a platform whose status says
  `paired: false`; the Signal-recovery check doesn't. Before dotfiles
  `7de27cc` (2026-10-08) neither skipped it: with WhatsApp and Signal
  unlinked, the watchdog re-notified every 6 hours from 2026-09-03, and from
  2026-09-20 the notification read "signal projection stalled (+2 more - see
  log)" (the other two are `behind_signal` and `behind_whatsapp`), which could
  hide a new alert raised in the same run.
- `paired: false` doesn't say why. A bridge that failed to start looks like
  an unlink, so after its one lost-pairing notification its staleness alerts
  stay paused; check `last_error` in `/api/status`. A platform relinked while
  still more than 48 h behind alerts `behind_<platform>` on the first run
  that sees it paired (if its `behind_` stamp is at least 6 hours old), and
  every 6 hours after until it receives a message.
- `quarantined` is an in-memory counter that starts at zero whenever the
  backend starts. Any backend restart (an app or watchdog relaunch, or the app
  restarting `openmessage serve`) therefore stops the alert. The quarantined
  frames stay in the v2 `inbox` table, marked processed like frames that
  projected fine, and the cause is not stored (issue #161). Their inbox ids
  are only in the backend's `Quarantined ingest frame` log lines.
- `append_errors` is the same kind of in-memory counter, but its banner
  doesn't repeat for an unchanged count. In
  [health.txt](#healthtxt-what-the-last-run-saw) the count is an `alert:`
  line on every run that reads the status while it is above 0, reported or
  not, until the backend restarts; attempts carried over a restart are listed
  until they are reported, and on answered runs without accounts or without
  status data the unreported remainder is listed instead (down and skipped
  runs list nothing for it). Failures after the
  watchdog's last run that saw accounts and before a restart die with the old
  process uncounted. When the identity is unknown on a run after a restart and
  neither sum falls, that run takes the new backend for the old one: a count
  at exactly the reported one stays silent, and "M since the last alert"
  understates. The next run with a known identity sees the restart, and
  attempts counted in between can then be reported a second time, so the
  watchdog errs toward over-reporting. While `lsof` stays blind, only the sums
  can show a restart.
- Quarantine alerts recur: they appeared on 33 days between 2026-08-01 and
  10-08, many of them 6-hourly repeats of one unchanged count. The first
  surfaced three Google conversation snapshots quarantined over
  duplicated self-participants (fixed by deduping in `refreshConversation`,
  PR #160). One cause that remains: a live conversation snapshot that lists
  anyone without a usable number, even an extra copy of the account itself, is
  quarantined whole, so the thread misses that update of its title, kind and
  members. A later snapshot with every number corrects it.

### health.txt: what the last run saw

Since dotfiles `9a20c28`, every run rewrites
`~/.local/state/openmessage-watchdog/health.txt` from an EXIT trap, skipped
runs included. Only a malformed `OPENMESSAGE_WATCHDOG_NOW` exits before then.
A clean run writes nothing to the main log, so this file is the proof of life
and the quickest view of what the watchdog sees. On the live install at 06:11
on 2026-10-09 it read:

```text
# openmessage-watchdog health, rewritten by each run (launchd, every 5 min while the Mac is awake)
updated=2026-10-09 06:11:04
updated_epoch=1791540664
watchdog=active
watchdog_detail=no banner this run
daemon=up
daemon_detail=answered /api/status
alerts=2
alert: Google pulls return no data while the store holds 1048 conversations (last pull 2h ago) - phone switched to Google-account pairing; re-link or switch back to QR (d1088)
alert: 1 ingested frame(s) quarantined
note: signal unpaired - its staleness checks are paused
note: whatsapp unpaired - its staleness checks are paused
# end
```

Both alerts were inside their cooldowns, so that run posted nothing and logged
only `suppressed (cooldown)` lines. Runs stop while the Mac sleeps, so a stale
`updated_epoch` alone doesn't mean the watchdog died. Check whether the Mac
was awake in the meantime before suspecting launchd. Nothing reads the file
automatically: a watchdog that stopped running, ended in `watchdog=error`, or
lists `staleness checks did not run` posts no notification, so you have to
look.

The file is replaced whole. A run writes a temp file next to it and moves it
into place only once the last line, `# end`, is written, so a reader sees one
run's complete file. Lines end in `\n`, and every ASCII control character
inside a value (tab, CR, DEL, …) becomes a space, so each value stays on its
line. C1 controls, U+2028 and U+2029 pass through, so split on `\n` only. A
newline in daemon text never gets that far. The script reads the Python
block's output line by line, and since dotfiles `2538865` the block turns
every ASCII control character and lone surrogate in a line into a space
before printing it. A newline in, say, Signal's `last_issue_reason` now stays
inside its alert as a space. Before `2538865` it cut that alert off there,
and the rest was read as a line of its own. A rest shaped like
`ALERT|key|text` became an alert with its own cooldown stamp, counted in the
notification like any other (the 2026-10-09 reproduction showed "(+1 more -
see log)"). One shaped like another line kind (`DISC|google`, `PAIRED|x`, …)
was acted on as that kind, and anything else was ignored. A lone surrogate (a
`\ud800`-style escape in the JSON) usually made the block exit with an
error, so that run's staleness checks did not run. After the comment line
come:

- `updated` and `updated_epoch`: the run's clock, in local time and epoch
  seconds.
- `watchdog`: `active` (the run reached the end of the relaunch path or of the
  staleness checks), `disabled` (the flag), `pairing` (an `openmessage pair`
  process), `app-missing`, or `error`. A run where python3 failed or the
  status didn't parse is still `active`, with the failure as an `alert:` line,
  so read the alerts before taking `active` to mean the checks ran. `error`
  means the run stopped before its last lines (say, an unbound variable under
  `set -u`); its stderr is in the launchd log.
- `watchdog_detail`: `banner: <text>` (the notification as logged, before
  quotes and backslashes are dropped), `no banner this run`, why checks are
  paused, or, on an `error` run, `the run stopped before it finished; its
  stderr is in the launchd log`. A dry run shows `would banner: <text>`, or
  `DRYRUN: no relaunch, no banner` on the relaunch path. For the flag the
  detail is when it was set, its age and its reason, as in `disable flag set
  2026-10-09 08:32 (3h ago); reason: re-pairing Google; no probe, relaunch or
  alert until it is removed`.
- `daemon`: `up`, `down`, or `unknown` (not probed: a skipped run, or one that
  stopped before the probe). `daemon_detail` says what happened:
  `answered /api/status`, or the relaunch path's step, as in
  `dead (no app process); 1/2 failed probes, no action yet`,
  `… relaunch throttled (12m since the last; one per 30m)`,
  `… relaunched the app` or `… DRYRUN: would relaunch`.
- Only when they apply, in epoch seconds: `paused_since` (the flag file's
  modification time, so touching or rewriting the flag restarts it),
  `daemon_down_since` (on down runs, the outage's first failed probe), and
  `disconnected_since_<platform>` and `repair_since_google` (the episode's
  first check, on runs that list the episode).
- `alerts=N`, then N `alert: <text>` lines, then any `note: <text>` lines.

The `alert:` lines are every alert the run raised, whether or not a cooldown
kept it out of the notification. The log's `ALERT:` lines are only the alerts
that weren't suppressed, so health.txt can list an alert the log hasn't
mentioned for hours. They are:

- on a down run, `daemon not answering since <time> (N failed probe(s) in a
  row) - messages are not syncing`, and nothing else: the staleness checks
  need an answering daemon;
- every staleness alert's text, including those logged as
  `suppressed (cooldown)`;
- a disconnect or `needs_repair` episode from its 3rd check, on every run that
  sees the condition, as `<platform> disconnected since <time> (N checks in a
  row)` or `Google needs repair since <time> (N checks in a row)`. Checks 1
  and 2 show up only in the log, as `disconnected: <platform> (N/3)` and
  `google needs_repair (N/3)`;
- a lost pairing, as `<platform> no longer paired - check the app; relink
  unless that was intended` (one line per platform), while its announcement
  waits out the cooldown and on the run that announces it;
- the `append_errors` counts described under
  [how alerts repeat](#how-alerts-repeat);
- `staleness checks did not run: python3 exited N (…)` and
  `status parse error: …`, which post no notification. Such a run also lists
  any unreported `append_errors` remainder from the state file, labeled "(no
  ingest accounts this run)" although it read no status.

The `note:` lines are `<platform> unpaired - its staleness checks are paused`,
one per unpaired platform on every run that reads the status (next to the
lost-pairing alert while that lasts), and each silence the daemon reports (the
`note:` lines in the log).

Episodes, unpaired notes and silence notes come only from a run that read the
status. A down, skipped or data-less run lists none of them, though the
counters and start times carry on, so a missing episode line on such a run
doesn't mean the episode is over. A dry run writes health.txt into its own
state dir ([testing a change](#testing-a-change)).

### Testing a change

`OPENMESSAGE_WATCHDOG_DRYRUN=1` logs decisions without relaunching or
notifying, but it still writes state: `consecutive_fails`, `down_since`, the
episode counters and their start files, the `paired_<platform>` files, the
`alert_<key>` stamps (it never writes the relaunch stamp), the
`append_errors` file, `python.stderr` and `health.txt`. It also deletes any
counter or time file it reads as damaged or later than its clock, the relaunch
stamp included. With `OPENMESSAGE_WATCHDOG_NOW` pinned earlier than the
stamps already in the state dir, it deletes each one it reads. Alert stamps
and start times may come back on that earlier clock, but a deleted relaunch
stamp stays deleted, which lifts the throttle. Run against the real state dir, it can swallow the next real alert:
a stamped key stays quiet for 6 hours, an episode counter pushed past 3 never
alerts, an `append_errors` count marked reported never alerts, and a lost
pairing it records is never announced. It also overwrites the live
health.txt. Point `OPENMESSAGE_WATCHDOG_STATE` and `OPENMESSAGE_WATCHDOG_LOG`
at a scratch directory and run a copy of the script:

```bash
d=$(mktemp -d)
cp ~/dotfiles/bin/openmessage-watchdog "$d/wd"   # edit "$d/wd" to try a change
OPENMESSAGE_WATCHDOG_DRYRUN=1 OPENMESSAGE_WATCHDOG_STATE="$d" \
  OPENMESSAGE_WATCHDOG_LOG="$d/log" bash "$d/wd"
cat "$d/log" "$d/health.txt"
```

In a dry run, health.txt's `watchdog_detail` reads `would banner: …` where a
real run would notify, and `DRYRUN: no relaunch, no banner` where it would
relaunch.

A dry run still obeys the real `watchdog-disabled` flag (its path is fixed)
and probes the live daemon. To exercise the staleness checks against a crafted
payload, set `OPENMESSAGE_WATCHDOG_PORT` to a stub server that serves it at
`/api/status`; the body must contain `"connected"`, or the run takes the
relaunch path (a `401` from the stub takes the refused-token path instead). Repeated dry runs of the relaunch path count past the threshold
(`4/3`, `5/3`, …), because only a real relaunch or an answered probe resets
the counter.

Two more overrides exist for tests. `OPENMESSAGE_WATCHDOG_APP` replaces the
`/Applications/OpenMessage.app` existence check (the relaunch still opens the
app by name). `OPENMESSAGE_WATCHDOG_NOW` (epoch seconds) pins the clock for
the cooldowns, the relaunch throttle, the future-time check on state files,
health.txt's `updated` and the outage and episode clocks, the disable flag's
age (measured from the flag's real modification time, so set that with
`touch -t` to match), and the python block's `now_ms`, which the silence
estimate now reads too (before dotfiles `b51582d` it read the wall clock).
Log line timestamps stay on the wall clock.
The estimate buckets its baseline by local day and hour, so a test that pins
the clock should pin `TZ` too.
`~/dotfiles/tests/test_openmessage_watchdog.py` runs the real script against a
fixture daemon, and the silence estimate against a temp v2 store, with all of
this sandboxed and stub `osascript`/`open`/`pgrep`/`pkill` first on `PATH`.
`test_openmessage_watchdog_append_errors.py` and
`test_openmessage_watchdog_pull_health.py` next to it cover those two alerts.
The suites use Hypothesis, which the plain `pytest` on Max's Mac lacks, so run
them through `uvx` (234 tests, 6 to 9 minutes at `2538865`):

```bash
cd ~/dotfiles && PYTHONDONTWRITEBYTECODE=1 uvx --with hypothesis pytest -q -p no:cacheprovider tests/test_openmessage_watchdog.py tests/test_openmessage_watchdog_append_errors.py tests/test_openmessage_watchdog_pull_health.py
```

### Reading the backend's os_log

**`log` is a zsh builtin** (this cost an hour). In non-interactive zsh
(scripts, `zsh -c`, an agent's shell tool), `log show …` and `log stream …`
hit the builtin and fail with `log:1: too many arguments` instead of reading
the unified log. Interactive zsh on macOS disables the builtin in
`/etc/zshrc`, which is why the same command works in Terminal. Call
`/usr/bin/log` explicitly.

The app pipes the backend's stdout and stderr (zerolog writes to stderr) into
os_log under subsystem `com.openmessage.app`, category `Backend`, every line at
Info level whatever its zerolog level. `log` shows only default-level entries
unless asked (`log show` needs `--info`), and macOS keeps Info entries only in
memory, so a quarantine cause from hours ago is gone. Capture live:

```bash
/usr/bin/log stream --level info \
  --predicate 'subsystem == "com.openmessage.app" AND category == "Backend"'
```

**Does the phone send full-size images (#264)?** When a new message names only
a picture's thumbnail, the backend asks the phone for the original, once per
connection. Two Info lines tell what came of it:

- `Asked the phone for a full-size image` is logged when the request ends, up
  to 45 s later, so it can follow the other line. Alone, it means no answer
  yet. `failed=true` proves nothing: libgm also fails an accepted request.
- `The phone named a full-size image it was asked for` means that an update of
  the message named the original, `after` ms later. The phone might have sent
  that update anyway. A reconnect in between loses it.

No line at all proves nothing either way: the picture may have come with its
original, from the backlog, more than 24 hours late or without the ID that a
request needs. Test with one new picture at a time, and wait a minute.

To reproduce a quarantine offline, copy the store with sqlite3's `.backup`,
which is safe while the app runs and includes what is still in the `-wal` file:

```bash
sqlite3 -readonly "$HOME/Library/Application Support/OpenMessage/v2/store.sqlite3" ".backup '/tmp/v2-copy.sqlite3'"
```

Take the account's frames from the window before the alert and feed them
through a worker built with that codec's real decoder. Model it on
`newGoogleEchoHarness` in `internal/ingest/google_echo_e2e_test.go`; the
harness in `worker_paths_test.go` uses a fake decoder. The frames that fail
are the quarantined ones. No ready-made replay test exists.

**Don't replay quarantined frames into the live store.** No command does it, and
clearing `processed_at_ms` in the `inbox` table makes the worker apply them at
its next start. An old conversation snapshot then overwrites the thread's title
and members with what was true when it arrived. One from before a phone swap or
restore can also move a live thread's phone ID to another thread
(`googleConversationEventTarget`), so new messages land in the wrong thread or
start a new one. Wait for the thread's next live snapshot instead, then run a
window backfill from just before the gap for the messages history skipped.

### Parking the launchd watchdog

**Before intentionally keeping the app down for more than a few minutes**
(re-pairing, a slow deploy, long debugging), park the launchd watchdog:

```bash
echo "re-pairing Google" > "$HOME/Library/Application Support/OpenMessage/watchdog-disabled"
```

While the flag exists, every run logs
`skip: disable flag present (set Nh ago; reason: re-pairing Google)` and exits:
no probe, no relaunch, no watchdog alert. The reason is the first non-blank
line in the flag's first 512 bytes, with leading spaces dropped, cut to 120
characters. Tabs, CRs and other control bytes become spaces, and so do
non-ASCII bytes, since launchd runs the script without a `LANG`; keep the
reason to one line of plain ASCII. An empty flag, as `touch` makes, logs only
`(set Nh ago)`. N counts whole hours since the file was last modified, so
touching or rewriting the flag restarts it. health.txt shows
`watchdog=disabled` with the same age and reason, and `paused_since`.
(The app's own silence notification
and the chief-of-staff watcher don't read the flag.) Remove it when you're
done, whatever the outcome. Nothing ages it out. A flag forgotten from
2026-08-29 17:44 to 09-03 16:00 (1,278 consecutive skipped runs) silenced the
6-hourly `all_quiet` alerts in the middle of a two-week outage: the v2 inbox
has no frames from any platform between 08-20 18:55 and 09-03 16:03. If alerts
seem to have stopped, read health.txt or `tail` the log first; a parked
watchdog says so on every run. The watchdog also skips while an
`openmessage pair` process is running, but only while it runs, so don't rely
on it for multi-step procedures. The
quick deploy recipe below doesn't need parking if the app is back within a few
minutes: with no app process, a relaunch takes two failed probes 5 minutes
apart (counting one that failed before a skip), and the watchdog skips while
`/Applications/OpenMessage.app` is missing.

## Pairing & the "zombie session"

**Symptom:** sends fail with `OUTGOING_FAILED:UNKNOWN`; `/api/status` shows
`google.connected=true`; reconnect and app restarts don't help. The Google
Messages **linked-device session has lapsed** — the phone silently unlinked the
device (common after travel / network changes). The connection flag lies; the
session is dead for sends.

Key facts:

- The native macOS **Platforms** view (`OpenMessageApp.swift`) only offers a
  re-pair control when the session is **absent** (`!google.paired` →
  `ContentView` shows `PairingView`). While it believes it's connected it shows
  "Open inbox / Sync history" with **no re-pair button**. That "Open inbox"
  string is **native Swift, not a stale webview cache** — don't go chasing
  WKWebView caches (a red herring that cost real time). As of PR #42 the **web
  UI** surfaces a "Google Messages isn't sending — Re-pair" banner when
  `google.needs_repair` is set (3 consecutive Google send failures while
  connected). Issue #43 tracks adding the same affordance to the native view.
- **New QR pairing is no longer supported by OpenMessage.** Google
  [documents its withdrawal in the US](https://support.google.com/messages/answer/9077245?co=GENIE.Platform%3DDesktop&hl=en),
  and the [upstream transport retired QR login](https://github.com/mautrix/gmessages/releases/tag/v0.2605.0).
  Use **Google Account pairing** with emoji confirmation. Bare `openmessage pair`
  prints instructions without touching the session; use `pair --google`,
  `--google-file path`, or (macOS and Linux) `--google-chrome [profile]` to start.
  Existing sessions still load normally; do not remove one solely because it
  originated from QR pairing.

### Re-pair recipe (the one that works)

Last used 2026-10-16 to move the live install from a QR pairing to
Google-account pairing (see
[pulls that return nothing](#pulls-that-return-nothing-phone-switched-to-google-account-pairing)).

1. **Have the user at the phone first.** `pair` shows the emoji seconds after
   it starts, and the phone shows a Google Messages prompt to pick the
   matching emoji. The app stays quit for the whole wait, so do not start
   while the user is away. On 2026-10-16 an unattended attempt sat for over 10
   minutes. `pair` now gives up after 5 minutes (`gaiaConfirmTimeout`) and
   sends the phone a pairing cancel. A second Ctrl-C ends it at once; it
   also returns on its own 30 s after any cancel (`gaiaCancelGrace`), because
   libgm's long-poll connect wait ignores cancellation.
2. Park the launchd watchdog
   ([parking it](#parking-the-launchd-watchdog)); the flag stops its
   relaunches and its alerts alike. Then
   `osascript -e 'quit app "OpenMessage"'` and check that nothing listens on
   port 7007.
3. Pair with the cookies of the user's signed-in Chrome profile:
   ```
   OPENMESSAGES_DATA_DIR="$HOME/Library/Application Support/OpenMessage" \
     openmessage pair --google-chrome            # or: --google-chrome "<profile dir>"
   ```
   - It reads the cookies right before pairing, with the same native reader
     the self-heal uses (keychain → PBKDF2 → AES; see
     [self-healing](#self-healing-as-of-74-requirements-fixed-2026-07-20--try-this-before-any-manual-cookie-surgery)).
     It prints how many it read, never their values.
   - The profile must be signed in to the Google account the phone's Google
     Messages uses. Chrome's `Local State` maps each profile directory to its
     account (`profile.info_cache.<dir>.user_name`). The phone's account is
     the address inside the `GAIA_1` frame's field-11 container (see
     [pulls that return nothing](#pulls-that-return-nothing-phone-switched-to-google-account-pairing)).
     The default profile is `Default`, or `OPENMESSAGE_CHROME_PROFILE` if set.
   - It refuses to pair while a backend that may hold this data dir's Google
     session answers on the API port. That means `/api/status` names the
     same `auth.data_dir` and does not report `google.paired`,
     `google.connected` and `google.client_loaded` all false. Such a backend
     rewrites `session.json` on token refresh and cookie rotation, so it would
     overwrite the new pairing. Deleting `session.json` only flips `paired`:
     a client that is still loaded writes the old session back. A backend
     with no Google client is no conflict: a first pairing in Docker, or the
     macOS app after `/api/unpair`. It waits up to 15 s of wall time for one that is stopping;
     each probe's timeout is capped at the time left.
   - Before asking the phone anything, it copies an existing `session.json`
     to `session.json.bak-<time>`, and it stops if that copy fails, so a
     confirmed pairing is never lost to a failed backup. To roll back, quit
     the app and move that file back.
   - `pair` builds a fresh session and never reads the old `session.json`,
     so there is no need to delete it first. (Older notes here said a stale
     `session.json` made new pairings dead on arrival. The cause was never
     established; a backend still running on the old session fits, and the
     guard above now refuses that.)
   - `--google-chrome` supports macOS (Keychain) and Linux (GNOME Keyring /
     `secret-tool`, KWallet, and `v10` `"peanuts"` fallback). A bare
     profile name such as `"Profile 1"` resolves beside the default profile (and
     on Linux searches across installed Chrome/Chromium data dirs if unset).
   - Builds without `--google-chrome`: `pair --google-file <cookiefile>`,
     where the file holds a `name=value; …` cookie header. Decrypt the Chrome
     cookies the way `internal/googlecookies` does, or with
     `scripts/refresh-google-session-cookies-macos.py` /
     `scripts/refresh-google-session-cookies-linux.py`. Extract them right
     before pairing: an older extract has returned HTTP 401.
4. `pair` prints `EMOJI: <emoji>`. The user taps the matching emoji in the
   Google Messages prompt on the phone. The Gaia client init can time out
   once; just retry.
5. On `Pairing successful!`, relaunch the app (`open -a
   /Applications/OpenMessage.app`) and remove the watchdog's
   `watchdog-disabled` flag. Remove the flag whatever the outcome.
6. Verify: `/api/status` → `google.connected`, then `google.pull_health`
   with `last_outcome: "ok"` and no `account_switch`. Check `v2_ingest` for
   `quarantined: 0`. Then have the user send one real message and check that
   it shows `OUTGOING_DELIVERED`.

The macOS app's own pairing screen cannot do this: its embedded Google
sign-in is blocked by Google ("sign-in not allowed in this app"). It takes a
pasted cookie header or cURL command instead (`pair --google-stdin`).

### Self-healing (as of #74; requirements fixed 2026-07-20) — try this before any manual cookie surgery

The macOS and Linux backends **refresh expired Google cookies in-process** and reconnect
on their own. When the reconnect watchdog sees an expired session
(`auth token: HTTP 401` / `SESSION_COOKIE_INVALID`) it reads the user's
signed-in Chrome cookies, rewrites `auth_data.cookies` in `session.json`, and
reconnects — no re-pair, no script. Implemented in `internal/googlecookies`
(macOS Keychain plus Linux `secret-tool`, KWallet, and `"peanuts"` fallback;
PBKDF2 → AES-128-CBC, handles the Chrome 130+ `SHA256(host)` prefix, and
snapshots the cookie DB + WAL for freshness).
`refreshGoogleSessionCookies` prefers an explicit
`OPENMESSAGE_COOKIE_REFRESH_SCRIPT` if set, else this native path;
`canRefreshGoogleCookies()` gates whether the watchdog refreshes or parks.

**Cookie requirements (the 2026-07-20 fix):** a Google-account libgm session
authenticates with the five `.google.com` account cookies
(SID/HSID/SSID/APISID/SAPISID) + SAPISIDHASH — proven live against both
`/web/config` and the RegisterRefresh RPC. A `messages.google.com:OSID`
service cookie exists **only** if the user has opened Messages-for-web in that
Chrome profile; it is preferred when present but **never required**. (Before
the fix, refresh hard-required it, so on profiles that never visited
messages.google.com every repair failed with `missing required cookies:
messages.google.com:OSID` and the app looped in `needs_repair` forever — a
re-pair bought minutes, then died again.)

**Expected steady-state — check WHICH BINARY first.** Before diagnosing any
latched `needs_repair`, confirm the running backend is the fixed build:

```bash
RUNBIN=$(ps -o command= -p "$(lsof -nP -iTCP:7007 -sTCP:LISTEN -t | head -1)" | awk '{print $1}')
echo "$RUNBIN"; strings "$RUNBIN" | grep -c 'persisted rotated Google cookies'   # 0 = pre-fix build
```

**This is the single highest-yield check** — it has explained both stale-build
outages so far (2026-07-22, ~11 min latched; 2026-07-25, 06:54→13:21 local,
~6h26m). Many `.app` bundles on
a dev machine share `CFBundleIdentifier com.openmessage.app` (stale worktree
builds, dated backups, the R8 rollback copy), so LaunchServices can resolve
Spotlight/Dock/`open -a OpenMessage`/notification clicks to a **pre-fix**
build, which then latches `needs_repair` exactly like the original bug. Verify
the resolution and always launch by explicit path:

```bash
osascript -e 'tell application "Finder" to get POSIX path of (application file id "com.openmessage.app" as alias)'
open /Applications/OpenMessage.app
```

Stale-listener hazard (observed 2026-07-25): after quitting the GUI and
launching `/Applications/OpenMessage.app`, port 7007 was **still served by the
old bundle's backend**. (`BackendManager` has adopt/stop logic for existing
backends — `BackendManager.swift` "Reusing existing backend pid" / "Stopping
conflicting backend pid" — but with two same-ID bundles the outcome was a stale
listener.) After any relaunch, verify the listener is the binary you intended
and that the old PID exited:

```bash
ps -o pid=,command= -p "$(lsof -nP -iTCP:7007 -sTCP:LISTEN -t | head -1)"
```

**Observed lifetimes vary by regime; there is no known fixed timer.** An
out-of-band probe replaying a *copy* of the session (2026-07-20, n=1) got
`SESSION_COOKIE_INVALID` after ~14 minutes with Chrome active; fresh-pair
sessions died in ~3-4 min (observed 4×, one account, 2026-07-19). On fixed
builds, observed `auth_expired` episodes were 7/21 08:58, 7/22 16:12, 7/23
09:56, and 7/28 21:58 — roughly 0-2/day on this one account — **each
self-healing in ≤~2.5 min** (three cleared within a 60s sample). The two long
latches (7/22 11:21, ~11 min; 7/25 06:54→13:21, ~6h26m) both occurred while
**pre-fix builds** were running and ended when a fixed binary was
deployed/launched. Why lifetimes differ is **not established** — do not treat
any interval as a law. Healthy looks like: mostly connected, with rare
`auth_expired` dips that self-heal in ~1-2.5 min via Chrome cookie import.
Minutes-scale heal churn is **not** normal — check `google.repairs_paced`
(below).
Rotated cookies are also persisted to `session.json` (throttled, ~5 min) so a
restart resumes from fresh values instead of pair-time snapshots. That write is
atomic (temp file + fsync + rename), so a crash mid-save can never truncate the
paired credentials; a failed save retries at a tenth of the interval instead of
waiting a full one.

**The repair pacing counter.** Automatic repairs are paced to at least
`OPENMESSAGE_REPAIR_MIN_INTERVAL` (default 90s). Every delayed repair logs
`Delaying Google credential repair` (with `wait` and `paced_total`) and bumps
`google.repairs_paced` in `/api/status`:

```bash
om_curl http://127.0.0.1:7007/api/status | jq '.google.repairs_paced'
```

The counter records exactly one thing: **how many repair requests were delayed
by the floor**. A climbing count proves requests arrived faster than the
configured interval — it does not identify why (could be fast revocation, a
crash/reconnect loop, or repeated manual Reconnect presses while a repair
waits). Retries of a *failed* repair never count: the supervisor waits at
least the same interval before retrying (`Policy.RepairRetryFloor`), so they
never reach the gate early. For context, observed expiries on fixed builds
were ~0-2/day (one account).

**A failed repair is retried, not parked (as of the 2026-10-22 fix).** Before
it, one failed cookie refresh parked the supervisor in Blocked with no log
line and nothing to retry it; on 2026-10-22 19:26 that kept SMS dead until a
manual cookie refresh and restart. Now:

- A refresh error (Chrome cookie DB copy, keychain, missing cookies, the
  session write, the 20 s timeout) is retried with backoff: at least
  `OPENMESSAGE_REPAIR_MIN_INTERVAL` (90 s), then full jitter over a window that
  doubles per consecutive failure, up to 5 min. No generation starts until a
  refresh succeeds. The first two failures stay quiet; from the third in a
  row (`repair_failing: true`, about 3–4.5 minutes after the expiry when each
  refresh fails fast, up to a minute more when each runs into the 20 s refresh
  timeout) status also raises
  `needs_repair`, so the watchdog and the app's health notification fire,
  while the retries go on. A refresh that keeps failing is usually Chrome
  (signed out of the account, keychain access refused), never a re-pair; once
  Chrome is fixed the next retry heals it with no Reconnect.
- It parks only for a terminal error: no refresh mechanism at all
  (`google_cookie_refresh_unavailable`, the one case that asks for a re-pair),
  or a terminal class from the lifecycle (Gaia logout, unusable session). It
  also parks after five consecutive expiries in one episode, the first plus
  four repairs whose fresh cookies Google rejected too
  (`block_reason: repeated_failure` with `error_class: credentials_expired`):
  check that Chrome is signed in to the account, then press Reconnect; re-pair
  only if that fails too. The count resets whenever a generation shows any
  activity, so a generation that gets a long-poll event before each 401
  (`ListenRecovered`, then a set-active 401) repairs again every pacing
  interval instead of tripping the circuit; `repairs_paced` climbing is the
  signal for that loop.
- A libgm ping or set-active-session rejected with HTTP 401 now goes to
  repair at once. Before, it took three failed pings (~2-3 min) and a
  transient reconnect to learn the same thing from the new long poll
  (observed 2026-10-22 21:01→21:03).
- Pressing Reconnect while a failed repair waits retries it now
  (`RetryCredentialRepairNow`); the pacing gate still applies.

Every repair attempt and result is logged, with the error:

```
INF Google credential repair: refreshing session cookies   attempt=N trigger=google_auth_expired
INF Refreshed Google session cookies from Chrome            cookies=60 changed=10
INF Google credential repair succeeded; reconnecting        attempt=N took=…
WRN Google credential repair failed; will retry             attempt=N error="…" retry_in=…
ERR Google credential repair failed and cannot be retried automatically; …
ERR Google Messages supervisor parked; it will not retry until Reconnect   block_reason=…
```

`changed=0` means Chrome holds the very cookies Google just rejected, so the
reconnect will likely 401 again. The supervisor's own view is in
`/api/status`:

```bash
om_curl http://127.0.0.1:7007/api/status | jq '.google | {connected, auth_expired, reconnecting, needs_repair, supervisor}'
```

`supervisor.state` is the lifecycle state (`online`, `connecting`, `backoff`,
`repairing_credentials`, `blocked`, …), `supervisor.block_reason` says why it
parked, `supervisor.retry_at_ms` is when the next attempt is due, and
`supervisor.repair` holds the episode's `attempts` and the newest attempt's
`last_started_ms`, `last_finished_ms`, `last_outcome` (`running`,
`succeeded`, `failed_retrying`, `failed_blocked`) and `last_error`. The last
repair's fields stay after the account heals, so the cause of the previous
episode is still readable.

What the flags mean now: `auth_expired` + `reconnecting` is a cookie refresh
in progress or waiting to retry; it needs nothing from anyone. `needs_repair`
is set only when a person must act: the supervisor parked
(`supervisor.state == "blocked"`), the refresh has failed three times in a row
(`repair_failing`, still retrying, fix Chrome), or sends keep failing while
connected (the zombie). `supervisor.repair.consecutive_failures` counts the
failed refreshes since the last success. The web banner, the macOS menu bar alert and the settings status
follow the same split: "Reconnecting… No re-pair needed" while recovering, and
the parked reason (with Re-pair only when the session is the problem) once it
stops.

An `auth_expired` session with its device link intact revives by cookie
rewrite alone — **do not re-pair** while `reconnecting` is true; that resets
nothing the refresh can't fix and risks pairing throttles. So the **first**
thing to try when SMS is dead is nothing — wait ~2-3 min (the one observed
live heal took 2m20s; the 2026-10-22 21:03 heal took 180 ms after the 401
reached the supervisor). If it hasn't recovered, **read the repair errors
before deciding to re-pair** (`supervisor.repair.last_error` and the log lines
above) — the causes are broader than "the cookies are gone": Chrome/keychain/
profile access, missing or undecryptable cookies, a session-file write
failure, network or server rejection, or a genuinely revoked device link.
Re-check the running binary (above) and whether Chrome still holds the five
`.google.com` account cookies first; only once those are ruled out fall back to
the manual re-pair recipe above. To reproduce a refresh by hand, run
`scripts/refresh-google-session-cookies-macos.py` with the app quit. The app
also posts a **health notification** (once, on the rising edge) when Google
flips to `needs_repair` or WhatsApp logs out, so a dead platform can't sit
silent for days.

Prereq: the app must be **non-sandboxed** (it is — `OpenMessage.entitlements`
is hardened-runtime only) so the backend can read Chrome's cookie DB and the
`Chrome Safe Storage` keychain item. First keychain read may prompt once;
Always Allow persists it.

### gmessages fork contract

**Current contract (rebased onto `v0.2612.0`):** `go.mod` requires
`go.mau.fi/mautrix-gmessages v0.2612.0` and replaces it with
`github.com/dalkommatt/gmessages` commit
[`cac04adcfcc4`](https://github.com/dalkommatt/gmessages/commit/cac04adcfcc4935ab60da86e9ef9ab154a4d4497)
on branch `v0.2612-openmessage`, based on upstream `mautrix/gmessages`
`v0.2612.0` ([`4c5af55002f4`](https://github.com/mautrix/gmessages/commit/4c5af55002f4667bf58ce0d53cdef1b2f442a051),
also pushed as tag `v0.2612.0` on `dalkommatt/gmessages` so Go's module fetcher
validates the `v0.2612.1-0.*` pseudo-version).

`v0.2612.0` changed some behavior OpenMessage sees:

- **Two new `ListenFatalError` causes.** libgm raises `ErrPairingPermissionDenied`
  after three phone requests in a row get a permission-denied 403, and
  `ErrPairingKeysRejected` after 20 data events in a row fail to decrypt.
  Upstream's bridge asks to re-link on both. OpenMessage treats them as a lost
  connection: it keeps the session and reconnects. Only `GaiaLoggedOut` ends a
  pairing.
- **`DoGaiaPairing` is gone.** `pair` calls `StartGaiaPairing` and
  `FinishGaiaPairing` itself.
- **Pairing can get a BotGuard challenge** (`events.ErrAttestationRequired`, a
  403 with Tachyon error 49). `pair` doesn't answer it and fails with that
  error.
- **`ListContacts` takes a page token.** OpenMessage still reads only the first
  page.

The fork carries **nine linear commits** over `v0.2612.0`:

1. `libgm: don't complete data requests with payload-less frames`. A read
   (list/get conversations, messages, contacts, thumbnails, full-size images)
   answered by a frame that carries the field-11 account container and no
   encrypted payload, or a single-object lookup answered by a bare header,
   keeps its waiter open for up to 10 s (`DefaultResponsePayloadGrace`) so a
   real response arriving afterward is delivered, and otherwise fails with
   `*libgm.ResponsePayloadError` (matching `libgm.ErrNoResponsePayload`)
   instead of returning a silent empty success. Once an account-container frame
   arrives for a waiter, follow-up bare headers are also rejected until a real
   encrypted payload arrives; standalone bare headers on listings and encrypted
   empty payloads remain legitimate empty results. See "Pulls that return
   nothing" below.
2. `libgm: allow configuring ResponseHardTimeout per client`. Adds
   `SetResponseHardTimeout` / `ResponseHardTimeout` (defaulting to upstream's
   60 s when unset) so `newGMClient` configures 35 s (`client.RequestTimeout`),
   letting unanswered lookups, sends, reactions, read receipts, and liveness
   probes return `libgm.ErrPhoneNotResponding` well inside OpenMessage's 60 s
   dispatcher bound and 75 s probe timeout.
3. `libgm: preserve relay/phone-wait outcomes, ping/gaia cleanup, and response handoff`.
   Delivers claimed responses before liveness callbacks, preserves
   `*ResponsePayloadError` on whole-call deadline expiry during payload grace,
   returns typed `*PhoneWaitCanceledError` + `WithRelayAcceptedHook` to
   separate post-relay phone waits from HTTP relay failures, retains HTTP
   status on 5xx retry expiry and stalled 401 bodies, ignores closed ping
   channels on disconnect, and unregisters canceled Gaia pairing waiters.
4. `libgm: update random-sequence oracle for post-account bare headers`. Aligns
   the randomized frame-sequence invariant test with the post-account-container
   bare-header rejection rule.
5. `libgm: centralize wait result precedence and surface 401 before body read`.
   Ensures timer/deadline ties never discard buffered `*ResponsePayloadError`,
   explicit cancellation takes deterministic precedence over grace errors, and
   HTTP 401 surfaces immediately before reading an optional error body.
6. `libgm: scope fast-fail 401 to relay RPCs and guard nil waiter in tie test`.
   Only relay calls fail at once on a 401; every other request still reads the
   error body.
7. `libgm: dispatch GaiaLoggedOut before queueing its ack`
   ([MaxGhenis/gmessages#2](https://github.com/MaxGhenis/gmessages/pull/2)).
   The handler sees a logout before the ack can fail with a 401 and start a
   credential repair. A logout frame no longer counts as phone activity.
8. `libgm: make the event handler safe to replace`
   ([MaxGhenis/gmessages#3](https://github.com/MaxGhenis/gmessages/pull/3)).
   `SetEventHandler` can run while the ping and long-poll goroutines read the
   handler, as OpenMessage does when it stops a connection.
9. `libgm: keep MarkRead waiting for the phone's answer`. Upstream `v0.2612.0`
   returns once the relay accepts the request. OpenMessage needs the answer: a
   read receipt the phone never confirms has to time out, be marked uncertain
   and count towards phone-silence detection.

**Keep the fork rebased on upstream.** The weekly `gmessages-fork-drift.yml`
workflow records the upstream base (`4c5af55002f4`), tag `v0.2612.0` on the
fork (supporting annotated or lightweight tags), fork branch
(`v0.2612-openmessage`), and all carried commit subjects, and fails when
upstream tags a newer release. Unreleased commits on upstream `main` are only
counted in the run summary. When rebasing, replay the carried patches, push the
matching upstream base tag on the fork, verify the auth-refresh
retry (`0b54a8fe6520`) is still present, and update the fork pin,
`EXPECTED_PATCHES`, and recorded SHAs together.
`TestGMessagesForkContract`, `TestGMessagesForkRejectsPayloadlessResponses` and
`TestGMessagesForkEventHandling` in `gmessages_fork_contract_test.go` pin the
`go.mod` replacement and run the fork's behavioural, race, timeout,
relay-outcome and event tests under `-race` by name. The durable architectural fix (move SMS/RCS onto an Android companion) is
issue #75.

**Historical note (pre-`v0.2611.0` fork era):** earlier builds pinned
`MaxGhenis/gmessages` at `6495a585293d` over upstream base `3433cc07d5ea`
(which first brought in upstream's 2026-05-05
[`0b54a8fe6520`](https://github.com/mautrix/gmessages/commit/0b54a8fe65207f81d353ffe63f4d2549c2eb7976)
auth-refresh retry fix for #73) with three carried patches:
`Add ListConversationsWithCursor`, payload-less response rejection, and
`SetRequestTimeout` / `UnansweredRequestError` ([MaxGhenis/gmessages#1](https://github.com/MaxGhenis/gmessages/pull/1)).
Those first and third patches were superseded once OpenMessage moved to
`v0.2611.0`'s context-first API.

### Pulls that return nothing (phone switched to Google-account pairing)

**Symptom (recorded 2026-10-07 15:56 and throughout 10-08; the 10/6
relaunches' backfills also pulled nothing):** new messages still arrive
(`freshness.google.latest_received_ms` keeps advancing) and
`phone_responding` is `true`, but every pull comes back empty. Startup backfill
logs `Fetched conversations count=0`, deep backfill reports
`conversations_found=0, errors=0`, and `GetOrCreateConversation` /
`GetConversation` return no conversation, so sends fail with "transport
returned no conversation". The account had ~1,040 Google conversations.

**Cause, observed on the wire:** the phone had switched to Google-account
(Gaia) pairing while OpenMessage's session is a QR (Bugle) pairing. The phone
answers each data request (and each liveness ping) with exactly one frame of
message type `GAIA_1` that carries only the field-11 account container (the
Google account address) and no field-8 response payload. No real response
follows. libgm used to hand that frame to the waiting request as a
pre-allocated, empty response with a nil error. The same container arrives as
`GET_UPDATES` frames, which libgm logs as `Got unknown event type` with
`decrypted_data=EhMKE…` and turns into a synthetic `events.AccountChange`
(upstream mautrix-gmessages reports this state as "You switched to Google
account pairing, please log in to continue using SMS/RCS").

**What you see now:**

- libgm logs `Phone answered a pending request without a response payload`
  and, 10 s later, `Phone never sent a response payload; failing the request`.
  They carry the envelope shape and no content, as `frame` on the first and
  `last_frame` on the second (`message_type`, `f5`/`f8`/`f11` presence and
  lengths, `decoded_size`, `unknown_len`, `account_switch`). Answers that arrive after their request
  already finished are logged as `Received response with no pending request`.
- Pulls fail with an error that matches `libgm.ErrNoResponsePayload`; deep
  backfill counts them in `errors`. Lookups on the legacy send and
  new-conversation paths fail after the answer delay plus the 10 s grace
  with "Google Messages on your phone switched to Google-account pairing…".
  A queued send is retried less and less often and refused after six tries,
  about 13 minutes; it can be retried by hand once the pairing is fixed.
  These errors deliberately do not count toward `needs_repair`: that would
  park the transport, and push is the only delivery still working in this
  state.
- `/api/status` → `google.pull_health` records the last pull (`last_trigger`,
  `last_outcome` = `ok|empty|no_payload|error`, `last_error`) and raises
  `empty_with_local_history: true` when the latest INBOX listing or targeted
  lookup returned no data while the store held at least `threshold` (10)
  Google conversations. `account_switch: true` means the phone sent the
  account-switch notice. The next INBOX listing or targeted lookup that
  returns data clears it; other folders, later pages and transport errors
  leave it alone. The threshold is a heuristic: an account whose INBOX is
  legitimately empty while archived threads remain would also raise it.
- On Max's install the launchd watchdog turns this flag into a macOS
  notification (key `pull_empty`; see [staleness alerts](#staleness-alerts)).

```bash
om_curl http://127.0.0.1:7007/api/status | jq '.google.pull_health'
```

**Fix:** not a reconnect, a restart, or a cookie refresh: none of them
changes the phone's pairing mode (two app restarts on 10/8 changed nothing).
Upstream mautrix-gmessages' (commented-out) alert for this state reads
"Switched to google account pairing, please switch back or relogin with
`login-google`" (`pkg/connector/handlegmessages.go`). The two remedies:

1. Re-link OpenMessage with Google-account pairing
   ([re-pair recipe](#re-pair-recipe-the-one-that-works),
   `pair --google-chrome`). **Applied on the live install 2026-10-16**:
   the first pull after relaunch returned 100 conversations with
   `last_outcome: ok`, the account switch was gone, and a real send was
   delivered.
2. Switch the phone back to QR/device pairing. Not tried: decision d1104
   records that Google's help page says QR pairing for web is no longer
   offered in the US, so the option may not exist.

### Don't over-reconnect

Connecting/disconnecting the Google web session many times in a short window
(repeated restarts, `reconnect` calls, multiple `pair` runs) gets the account
**throttled** — the long-poll drops and `/api/status` shows
`"Google Messages connection lost; reconnecting…"` in a loop with a perfectly
valid session. The fix is to **stop and let it cool down** (minutes up to ~1h),
not to hammer reconnect. Sends may land in brief connected windows meanwhile.

## WhatsApp linking (QR and phone-number code)

Hard-won facts from the 2026-07-03/04 re-pair ordeal:

- **Passkey-protected accounts can't use phone-number code linking.** If the
  account has a WhatsApp passkey, the server accepts the typed code
  (`companion_finish` returns ok) and then sends `passkey_prologue_request` —
  a WebAuthn challenge only the user's real authenticator can answer. The
  phone shows "Couldn't link device"; the desktop used to idle silently
  (whatsmeow logged "Unhandled notification"). The bridge now surfaces a
  clear "account is protected by a passkey — scan the QR code instead" error
  via `events.PairPasskeyRequest`. QR linking does **not** involve the
  passkey step (the camera scan is the verification).
- **Code + QR windows are short.** Pairing codes expire in ~2 minutes;
  QR refs rotate ~20–60s within a ~3-minute session that ends silently
  (`qr_event: "timeout"`). Generate the code / show the QR only when the
  user's phone is already on the entry/scanner screen.
- **"Couldn't link device. Try again later." on every QR scan = WhatsApp
  refusing, not our bug.** Two causes: (a) zombie companion entries from
  failed attempts eating the 4-device limit — have the user clear stale
  entries in WhatsApp → Linked Devices; (b) a temporary linking throttle
  after repeated failed attempts — stop retrying for a few hours (hammering
  extends it). If a single clean attempt after cleanup + cooldown still
  fails, remove the WhatsApp passkey (Settings → Account → Passkeys), link,
  re-add it.
- **Debugging:** whatsmeow logs used to be discarded (`waLog.Noop`); they now
  flow through the bridge logger (`component=whatsmeow`). Debug-level os_log
  lines are NOT persisted — capture live with
  `log stream --predicate 'subsystem == "com.openmessage.app"' --level debug`
  **before** the attempt; `log show` after the fact only has warn/error.
- **`go.work` gotcha:** the repo root had an untracked `go.work` whose
  `use ../tmp/whatsmeow` silently overrode go.mod's whatsmeow pin for every
  workspace-mode build (including `macos/build.sh`). If a dependency bump
  mysteriously doesn't take, check `go.work`.

## WhatsApp messages that arrive while a generation is torn down

A lifecycle generation ends on a dropped socket, a keepalive or send failure,
a supervisor Stop or a logout. whatsmeow may be inside a node handler at that
moment (decrypting a message, storing an app-state patch). Before PR #236 that
could lose data in two ways:

- **Messages.** The adapter cancelled the context whatsmeow runs node handlers
  with, and modernc.org/sqlite interrupts a statement whose context ends. A
  prekey message could store its advanced Signal session and then fail on the
  prekey removal. A plain message's session write could commit and still be
  reported as cancelled (the driver checks the context after the statement
  finishes). A message decrypted after the generation stopped observing
  ingress was dropped from v2, while whatsmeow still counted it handled. In
  each case the server's redelivery was decrypted against the advanced
  session. That fails with `received message with old counter`, which
  whatsmeow ignores and then acknowledges, so the message was gone for good.
- **App state.** whatsmeow stores a patch's new collection version before its
  value MACs, in separate statements. A cancel between them left the version
  advanced without the MACs. The patch's changes (contact names, which
  OpenMessage reads from whatsmeow's contact store) were never applied, and
  every later patch touching the same entries failed with
  `failed to verify patch vN: mismatching LTHash`.

How it works now:

- whatsmeow decrypts each message and stores its plaintext in
  `whatsmeow_event_buffer` (in `whatsapp-session.db`) in one transaction
  (`EnableDecryptedEventBuffer`). The session store opens with
  `_txlock=immediate`, so that transaction waits for SQLite's write lock
  instead of failing with `SQLITE_BUSY` when another connection is writing.
- On an install with v2 ingest (a v2 sink behind the supervisor), the bridge
  reports a message handled only once its v2 ingress frame is committed. A
  message that finds no observing generation, a closed admission, a stale
  generation or an append error is reported not handled, with the log line
  `WhatsApp message not committed to ingress; leaving it for redelivery`.
  whatsmeow then keeps the plaintext and sends no delivery receipt. When the
  server redelivers the stanza (it does so for an unacknowledged message on a
  later connection; whatsmeow's event buffer is built on that, and the tests
  simulate it rather than exercise the real server), whatsmeow re-dispatches
  the buffered plaintext and the v2 inbox dedupes it by key. An append error
  leaves the message out of v2 until the next connection.
- The legacy store takes a message on its first delivery whether or not v2
  committed it, as before. When the redelivery of a frame legacy already took
  without a v2 commit arrives, the legacy write is skipped, so an edit, revoke
  or receipt status applied to the row in between is not undone. The bridge
  remembers those frames in memory, so after a restart a redelivery writes
  legacy again.
- On a legacy-only install (the default: no v2 sink), the supervisor's
  generation sink reports `DurableIngress() == false`, every message is
  reported handled, and whatsmeow acknowledges it as before.
- The context `ConnectPaired` hands whatsmeow is cancelled by the generation
  only while it dials and handshakes. After that, teardown closes the socket,
  which ends the handler loop, and a handler that is already running finishes
  its writes.
- Rows in `whatsmeow_event_buffer` whose `plaintext` is not NULL are messages
  decrypted but not yet handled. whatsmeow deletes rows older than 14 days
  (its comment says the server buffers events for that long).

Reading old logs: `received message with old counter` right after a
reconnect, with no matching message in v2, is a message the old teardown
path lost. A collection stuck on `mismatching LTHash` stays stuck until
whatsmeow does a full resync of it, and OpenMessage does not trigger one yet.

Tests: `internal/whatsapplive/handler_teardown_test.go` sends real Signal
ciphertext from a second Signal store through whatsmeow's real handler, the
bridge, the adapter and the supervisor. It retires the generation before
every session-store call for prekey, ordinary and group messages, with
the handler context both detached and cancelled, on v2-ingest and
legacy-only installs. It also covers an
app-state patch interrupted between its version and MAC writes.

## WhatsApp LIDs stored as phone numbers

A WhatsApp LID (`<digits>@lid`) has an all-digit user part, like a phone
number (`<digits>@s.whatsapp.net`), so its digits alone never say which it
is. Until this fix both `jidToPhone` helpers turned any all-digit user into
`+<digits>`: the legacy bridge stored a LID whose number `canonicalJID` did not
know that way, and the WhatsApp Desktop importer every LID sender. Migration
then minted an `e164` identity for the LID's digits. In v2 such a sender shows
a phone number that is no one's, matches phone searches, and a reaction or read
receipt to their group message names `<lid digits>@s.whatsapp.net`. The same
check passed new-style group JIDs (`120363…@g.us`) and newsletters for phone
numbers, so a legacy group with no subject was named `+120363…`, and a
newsletter's posts named it as their sender by that number.

What each path stores now:

- **v2 live ingest** (unchanged): the phone number when whatsmeow knows the
  LID's number, else `<digits>@lid` (`ingest.whatsAppIdentity`).
- **Legacy bridge**: the same value (`whatsapplive.StoredAddress`), so a
  migrated row names the identity a live frame does: the phone number, else
  the sender's JID (a LID, a hosted or bot JID, a newsletter), and nothing for
  a group or broadcast list. A chat with no name yet is named by its JID,
  which a real name replaces when one arrives. `phoneForJID` no longer falls
  back to a contact's `RedactedPhone` (the masked `+1 ••• ••21` a LID group
  shows a non-contact by): once a LID gets no number from `jidToPhone`, that
  fallback would store the mask's digits as one. It stays a display name.
- **Desktop importer**: the number Desktop pairs the LID with (the chat's or
  member's `ZCONTACTIDENTIFIER` when it is a phone-number JID or `+<digits>`,
  or `LID.sqlite`), else `<digits>@lid`.

**Repairing existing v2 identities** (the dry run may run beside the app;
`--apply` needs the daemon down, takes the instance lock, refuses while
`/api/status` answers, and copies `v2/store.sqlite3*` to
`v2/repair-backups/<stamp>/` first; park the watchdog before applying):

```bash
OPENMESSAGES_DATA_DIR="$HOME/Library/Application Support/OpenMessage" \
  openmessage repair whatsapp-lid --report lid-repair.json   # dry run
# review, then add --apply
```

The repair rewrites an `e164` identity of the WhatsApp account only when a
record that keeps the JID's server names its digits as a LID and no record
names them as a phone number. It reads, read-only: the whatsmeow session store
(`whatsapp-session.db`: `whatsmeow_lid_map`, the device row, contacts),
WhatsApp Desktop (`ChatStorage.sqlite` chats, members and senders, and
`LID.sqlite`; `--desktop-db ''` skips it), and the v2 store itself (the
account's `<digits>@lid` identities and chats, its own number, and every
number on another platform's account). Each source's line in the report says
whether it was read, missing or failed; a source that fails only means less
evidence, so fewer identities change. Digit length is never evidence. A LID
becomes the form v2 ingest gives a LID: its phone number when the records pair
it with exactly one (and nothing names that number a LID), otherwise
`<digits>@lid`. The repair can know a number live ingest does not yet:
`canonicalJID` asks only whatsmeow and the session store's LID map, not
Desktop. Until whatsmeow learns that pair, a new live message from the LID
names it `<digits>@lid`, a second identity beside the number; any LID whose
number becomes known after its first message gets the same split today.
When that identity exists the two merge: messages,
roster rows, reactions (the newer per person and message) and the person link
move, and display names that only repeat the LID's digits are cleared. It
refuses, and reports, an identity also named as a phone number
(`also-a-phone-number`), this account's own (`own-identity`), one whose LID
pairs with this account's own number (`target-is-own-identity`), and one whose
target links to a different person (`target-links-another-person`). Running it
again plans nothing new. It changes only the v2 store; the legacy
`messages.db` keeps its old rows. It rewrites only LIDs: a group's or
newsletter's digits stored as `+<digits>` before the fix (a group title, a
newsletter's sender) stay as they are, since no record names those digits a
LID.

Read receipts parse their stored sender the way reactions do
(`whatsapplive.MarkReadRequest`; see "WhatsApp read-receipt senders" below).
So after the repair a group receipt names a sender the repair left as
`<digits>@lid` by that LID, and one it rewrote to a phone number the way any
stored number is named. No production path queues a v2 read receipt yet:
nothing outside tests calls `messaging.MessageService.MarkRead`.

## signal-cli

Require **signal-cli ≥ 0.14.10**. 0.14.1 throws
`NullPointerException: …getSender() … content is null` on certain inbound
envelopes, exits non-zero, never ACKs, and re-hits the same poison message every
poll — a crash loop that flaps the Signal `connected` flag every few seconds and
makes the whole UI flicker; `0.14.5–0.14.9` can also drop in-flight
acknowledged envelopes during `unsubscribeReceive` (`AsamK/signal-cli#2153`,
fixed in `0.14.10`). `brew upgrade signal-cli` fixes it. (PR #41 also hardened
the UI to ignore redundant status pushes.)

### Re-linking Signal (QR)

- **Each QR lives about 90 seconds** (observed 2026-10-21: `signal-cli
  --verbose link` logged `[ProvisioningSocket] … onClosing … reason: Timeout`
  90 s after start), and signal-cli then prints "Link request timed out,
  please try again." Have the phone on Settings → Linked devices → Link new
  device *before* the QR appears. Observed the same day: a phone that scanned
  an expired QR reported a network error. Per Signal Android's
  `LinkDeviceViewModel`, a phone whose link message is accepted but whose new
  device never appears waits 30 s, then closes the dialog without an error.
- **A fresh link prints a stderr line before its JSON.** Until the account's
  first receive, signal-cli's `last-receive-timestamp` is 0 and every command
  that loads the account logs `INFO AccountHelper - The Signal protocol expects that incoming
  messages are regularly received.`; after 7 days without a receive it logs a
  `WARN … Messages have been last received N days ago` instead
  (`AccountHelper.checkAccountState`). The account probe reads CombinedOutput,
  so before the line-wise decode it parsed neither buffer: the post-link probe
  found no account, the link "failed" right after a good scan, and the status
  showed `last_error: "Associated with: +1…"` with `paired: true,
  connected: false`. On a build without that fix, unblock a fresh link by
  setting the timestamp, with no signal-cli running on that config dir:
  `sqlite3 <datadir>/signal-cli/data/<path>.d/account.db "INSERT INTO key_value
  (key, value) VALUES ('last-receive-timestamp', <now ms>) ON CONFLICT(key) DO
  UPDATE SET value=excluded.value;"`, then `POST /api/signal/connect`.
- **Restore media after a re-link.** Unpair removes the whole `signal-cli/`
  dir. Clone the backup's `attachments/ avatars/ stickers/
  outgoing-attachments/` back with `cp -R -n -c -p` (APFS clones; no
  overwrite of what the new link wrote), never `data/`.

### Signal `needs_reauth` — read the fingerprint before believing the park

`needs_reauth: true` is the bridge's **interpretation** of a signal-cli error,
not necessarily server truth. Three live episodes (2026-07-20, 2026-07-24,
2026-08-06) parked a **valid** link for 12–22h because one boot-time
`listAccounts` came up empty and the bridge latched a permanent park; a single
`POST /api/signal/connect` reconnected in ~5s each time.

**Why an empty `listAccounts` is ambiguous** (mechanism verified live
2026-08-23 on signal-cli 0.14.5 with `--verbose --verbose`): `listAccounts` is
not a pure local read. signal-cli loads every account in `accounts.json`, and
the load runs its own account check (`AccountHelper.checkAccountState`) — a
**server round-trip** while the stored account is marked registered. Any
failure there makes signal-cli print one `WARN … Ignoring <number>: …` /
`Failed to load <number>: …` line and report **zero accounts with exit 0**:

- **Transient check failure** (network not up at login-time autostart, server
  hiccup): the account file keeps `"registered": true`, so the next probe can
  succeed — this is the false-park shape the episodes above match.
- **Genuine deregistration**: the server answers the check with
  `DeviceDeregisteredException: device was deregistered` → `[403]
  Authorization failed! (AccountCheckException)`, and signal-cli **persists
  `"registered": false`** into `data/<account>`. From then on every load
  throws `NotRegisteredException` *before* any network call — the park is
  real and only a re-link fixes it (observed live 2026-08-23; flipping the
  flag back to true just reproduced the 403 and re-persisted false).

The bridge classifies with corroboration instead of trusting one probe:

- The receive-start probe **retries in-generation** (3 attempts, paced),
  then checks `data/accounts.json`. Probe empty but accounts.json still lists
  the account → **transient** exit (`signal_account_probe_empty`), retried on
  supervisor backoff — no park, no `needs_reauth`.
- Only 3 **consecutive generations** of that disagreement park, under
  `signal_account_unreadable` — and that park **self-retests every 15 min**
  (one `RetryBlocked`; log line "Signal reauth park retest"), so a lingering
  transient park heals without manual intervention. While signal-cli still
  considers the account registered each retest costs one light server check;
  after a persisted `"registered": false` the retests fail locally with zero
  network traffic, so a genuinely deregistered account is never hammered. The
  streak count in `last_error` grows by one per retest — a large number means
  the park has been standing for hours, not that anything is thrashing.
- Server-confirmed evidence still parks fast and stays parked:
  a receive-loop "not registered" / "authorization failed" needs 2
  consecutive confirmations (seconds), then parks under
  `signal_account_invalid` with **no** automatic retest. Probe empty with
  accounts.json **also** empty parks immediately (`signal_account_invalid`).

Debugging a parked Signal — check, in order:

1. `/api/status` fingerprint/error. `signal_account_invalid` from `receive` →
   server-confirmed unlink; re-pair is real.
2. Contention: `pgrep -fl signal-cli`, `lsof` on the config dir (see the MCP
   fratricide section above).
3. The persisted server verdict:
   `jq .registered "$DATADIR/signal-cli/data/<account-file>"` — **`false`
   means the server rejected the device** (genuine; only a re-link fixes it);
   `true` with an `signal_account_unreadable` park means transient check
   failures — wait for the retest or fire `POST /api/signal/connect`.
4. To see the verdict live (only while the app's Signal supervisor is parked
   and no signal-cli process is running):
   `signal-cli --verbose --verbose --config "$DATADIR/signal-cli" listAccounts`
   — genuine shows `DeviceDeregisteredException` + `[403] Authorization
   failed!`; transient shows an IO-flavored "Error while checking account"
   with `registered` still true afterwards.

**Never unpair to "fix" a park**: unpair `os.RemoveAll`s the signal-cli dir
including CDN-expired media — permanent loss. Before a *genuine* re-link, back
up the whole `signal-cli/` dir first and restore the media subdirs
(`attachments`, `avatars`, `stickers`, `outgoing-attachments`) — not `data/` —
after the new link (recipe proven 2026-07-20; backups live under
`<datadir>/app-backups/`).

### Persistent JSON-RPC receive and shutdown behavior

OpenMessage runs a single persistent `signal-cli jsonRpc --receive-mode=manual`
subprocess (`signal-cli >= 0.14.10`, verified fail-closed before subscribing)
communicating via newline-delimited JSON-RPC 2.0 over private
`stdin`/`stdout` OS pipes (no listening sockets or loopback TCP ports). Once
`listAccounts` succeeds, it populates contacts and group metadata
(`listContacts` / `listGroups`), drains any crash-leftover
`signal-receive-wal.ndjson` and recovery-queue entries synchronously, and only
then calls `subscribeReceive` (scoped to `account`, with periodic safe renewal)
and processes `receive` notifications in batches alongside concurrent `send`,
`sendReaction`, `getAttachment` (with offline local-disk cache reads), and
`sendSyncRequest` RPCs (so a custom `signal-cli` wrapper supporting only old
one-shot CLI commands no longer works):

- signal-cli **caches and acks** each envelope before handling it, downloads
  its attachments **while handling it**, and emits the JSON-RPC notification
  only after that.
- **Daemon shutdown is graceful:** on cancellation or exit, the bridge calls
  `unsubscribeReceive` (since `signal-cli >= 0.14.10` is verified), closes
  `stdin` first (escalating to process-group `SIGTERM`/`SIGKILL` on Unix or Job
  Object termination on Windows only after grace), and drains all remaining
  buffered JSON-RPC notifications through pipe EOF to the WAL independently of
  process close deadlines. Stopping the child abruptly with `SIGKILL`
  mid-handling can still drop an in-hand message (the Signal session already
  advanced, so libsignal treats a retried cached copy as a duplicate).
- **Pre-dispatch send failures:** because commands go directly over the JSON-RPC
  pipe instead of serializing behind short-lived `receive` processes,
  pre-write failures (missing daemon, write-semaphore timeouts/cancellations)
  and pre-dispatch JSON-RPC rejections (`-32600`..`-32602`) return immediately as
  `signallive.IsSendNotDispatchedError` so the dispatcher retries safely.

**The native signal-cli and temp dirs.** Homebrew's `signal-cli` is a
GraalVM native image (`file $(which signal-cli)` reports Mach-O). It ignores
both `TMPDIR` and `SIGNAL_CLI_OPTS`, and takes `java.io.tmpdir` from
`getconf DARWIN_USER_TEMP_DIR`. The bridge therefore passes
`-Djava.io.tmpdir=<run dir>` as the first argument to a native binary
(Mach-O or ELF), once a `-Djava.io.tmpdir=… --version` run of that build has
succeeded. A JVM install keeps getting it through `SIGNAL_CLI_OPTS`, as
before. Unlike repeated one-shot CLI polling, the persistent process extracts
native libraries into `<run dir>` only once per session. A wrapper *script* around
the native binary gets neither, so if you wrap `signal-cli`, end the wrapper in
`exec signal-cli "$@"` so `SIGTERM` reaches `signal-cli` cleanly rather than
leaving an orphan process (`OPENMESSAGES_SIGNAL_CLI`). Builds before #259 had
each call extract libsignal (29 MB) into the Darwin temp dir, and a killed call
left it there as `libsignal<digits>/`. The periodic sweep looks only in the
process's own temp dir, which is `/tmp`: the app starts the backend with an
environment that has no `TMPDIR` (`BackendLauncherCore.swift`). So those
leftovers stay until removed by hand: `find "$(getconf DARWIN_USER_TEMP_DIR)" -maxdepth 1 -name
'libsignal*' -mtime +1`, with no signal-cli running. Active run dirs (tracked
via `activeDaemonPaths`, PID-tagged dir names, and `.daemon.pid`) are preserved
across sweeps; stale `attachments/<name>.<digits>.tmp` files from killed
processes are swept only before startup and after daemon exit; a stored
attachment whose sender named it `.tmp` (`<id>.tmp`) is not.

### Signal quote-replies on v2-primary

Signal quotes a message by its author and sent timestamp (sent as JSON-RPC
`quoteTimestamp`/`quoteAuthor`/`quoteMessage` parameters, and formatted as
`--quote-timestamp`/`--quote-author`/`--quote-message` by `signallive.QuoteArgs`).
The outbox stores only the quoted message's v2 remote ID, which for an incoming
message is a SHA-1 (`v2keys.SignalIncomingSourceID`), not a timestamp. So the
dispatcher (`messaging.replyRefForLease`) loads the quoted v2 message and puts
its author, `occurred_at_ms`, body and first attachment on the request's
`bridge.MessageRef`, which `signallive` resolves into quote fields without
requiring a legacy row. Before this, the Signal transport looked the quote up
in the legacy `messages.db` only (the retained receive handler still writes
it on v2-primary), and on v2-primary that lookup cannot find:

- any send this account made through the v2 outbox. The legacy projector runs
  only on legacy-primary, and the adapter expects no echo of its own sends;
- messages this account sent from the phone after cutover. Legacy keeps them
  as `signal:local:<sha1>`, v2 as the bare timestamp;
- incoming messages whose sender the legacy handler resolved differently from
  the capture-time contact cache (it refreshes contacts on a miss, capture
  does not), which puts them under different IDs.

Rules worth knowing when a quote looks wrong:

- The timestamp is `occurred_at_ms`. The decoder sets it to the Signal sent
  timestamp, and so does the migration, except for a text sent from the legacy
  desktop path: that row kept its completion time and a `local:<sha1>` ID, so a
  quote of it carries the completion time (a limitation the legacy store
  already had). The other exception is a message this account wrote whose
  remote ID is a decimal timestamp. A send through the outbox keeps its
  *submit* time as `occurred_at_ms`, and confirming it sets the remote ID to the
  timestamp signal-cli reported, so that ID wins.
- A reply submitted while its quoted send was still pending stored the quoted
  message's transport request ID. The dispatcher follows the outbox row from
  that ID to the message's current remote ID.
- A quoted message v2 does not hold, or an outgoing one still awaiting its
  transport ID, gets a bare ref, and the transport falls back to the legacy
  lookup. A delivery that fails with `signal reply target not found` is that
  case. Check the quoted message's own outbox row
  (`GET /api/v1/outbox/<outbox_id>`).
- On legacy-primary with `OPENMESSAGES_V2_SEND=1`, the mirror first reuses any
  existing prefixed `signal:<ts>` copy (preserving idempotency keys across
  retries if ingest later adds a bare-ID row). Otherwise it reuses an existing
  bare-ID Signal target in v2 when it is outgoing or has a stored sender
  identity (so dispatch carries the quote author without adding a
  `legacy-reply:` copy). In all other cases it keys the target by its legacy ID
  (`signal:<ts>`) with no sender or attachment, which still quotes from its
  legacy row when that row exists; if the legacy lookup fails, the send fails
  before signal-cli runs rather than quoting the mirror's sender-less copy.

### Signal reactions through the v2 outbox

Signal names the message a reaction targets by its author and sent timestamp
(passed to the daemon as JSON-RPC `sendReaction` `targetAuthor`/`targetTimestamp`
parameters, matching `signallive.ReactionTargetArgs`), never by an ID
OpenMessage stores. The dispatcher (`messaging.targetRefForLease`) puts the
target's sender, direction (`Outgoing`) and `occurred_at_ms` on the request's
`bridge.MessageRef`, and `signallive` sends a reaction only when the store
vouches for both halves of that name:

- **An incoming message** is named by its stored sender and `occurred_at_ms`,
  and only when its remote ID is a SHA-1 (40 hex digits,
  `v2keys.SignalIncomingSourceID`). That is the ID a Signal receiver gives a
  message it keyed by sender and sent timestamp, and each writer that uses it
  stores that timestamp as the occurred time: the v2 decoder, the legacy
  receiver, and a Signal Desktop import of a row that has a sent time. The ID
  itself is not sent.
- **A message this account sent** is named by this account and its remote ID,
  and only when that ID is a decimal timestamp. That is how a send Signal
  accepted is stored when its timestamp was kept: an outbox confirm sets the ID
  to the timestamp signal-cli reported, a sync message from the phone arrives
  under its own, and the legacy `SendMedia` and legacy-primary projector keyed
  their rows by signal-cli's. Its `occurred_at_ms` is not used. This is stricter than the
  quote rule above, because a quote carries the quoted text with it and a
  reaction carries nothing but the name.

Anything else stops before signal-cli runs. The row ends `rejected`
(`error_class: unsupported`, `error_code: send_reaction` on
`GET /api/v1/outbox/<id>`), because trying again can't name the message
either. Before, it went `not_dispatched` and retried every 5 s with no cap.
The reason is in the `error_detail` column of the `outbox` table in the v2
store:

- `signal reaction target timestamp is unavailable`, for this account's own
  message: its remote ID is not a Signal timestamp.
  - *Still on its outbox request ID.* A send that has not gone out (`queued`,
    `dispatching`, `not_dispatched`) never gets this far: the dispatcher holds
    the reaction before the adapter (`error_code: reaction_target_unsent`, see
    "Reactions stuck retrying" below), and it goes out once the send is
    confirmed under its timestamp. A canceled or rejected send never gets
    this far either: the dispatcher rejects the reaction
    (`reaction_target_never_sent`). An `uncertain` one is refused here: only
    signal-cli's answer brings the timestamp. A send Signal accepted whose
    local confirm failed (`store_failed`) can be named, because the
    dispatcher takes the timestamp from the outbox row's result.
  - *A migrated `local:<sha1>` message.* The legacy `SendText` stamped its row
    with the wall clock after signal-cli returned, not with Signal's
    timestamp. The phone's own sends were stored under the same alias with the
    right time, and nothing tells the two apart, so none of them can be
    reacted to through the outbox.
  - *A migrated scheduled send caught in `sending`*: imported under a derived
    request ID with its creation time and no outbox row.
- `signal reaction target timestamp is unavailable`, for an incoming message:
  its remote ID is not a SHA-1, or it has no occurred time.
  - *`received:<sha1>`*: a Signal Desktop row that had no sent time. The
    importer stores it under the time it was received and marks its source ID
    (`v2keys.SignalReceivedSourceID`).
  - *`signal:<id>`*: a legacy ID the legacy-primary mirror kept.
- `signal reaction target author is unavailable`: an incoming message stored
  with no sender. The legacy receiver stored a group message with no source
  that way, and the legacy-primary mirror (`v2wire.MirrorReplyTarget`) records
  none.

One gap remains that nothing can mark. Before the importer marked them, a
Signal Desktop row with no sent time was stored under a plain SHA-1 of its
received time. A re-import rewrites that source ID in the legacy store, but a
v2 store migrated before then still holds the row under the unmarked hash,
indistinguishable from a message keyed by its sent timestamp. A reaction to
it names the received time.

Before this the transport passed the v2 remote ID to `-t`. For a decoded
incoming message that is a SHA-1. signal-cli 0.14.8 refuses a non-integer
while parsing its arguments (`could not convert '<id>' to integer (64 bits)`,
exit 1), and the row ended `uncertain` with nothing sent.

On a v2-primary install every reaction from the web UI and the
`react_to_message` MCP tool takes this path; see "Reactions on v2-primary go
through the outbox" below.

### Signal attachments signal-cli never stored

signal-cli downloads an attachment exactly once, while `receive` handles its
envelope (`IncomingMessageHandler` → `AttachmentHelper.downloadAttachment`),
into `<signal-cli dir>/attachments/<remote id>.<ext>`. That file name is the
attachment `id` in the receive JSON, so an id like `aB3dE5fG7hJ9kL1mN2pQ.html` is correct.
OpenMessage's download (`getAttachment --id`) only reads that file
("Retrieve an already downloaded attachment"). When the receive-time download
fails, signal-cli logs `WARN AttachmentHelper - Failed to download
attachment (<remote id>), ignoring` plus the exception (0.14.9: on the
following lines), still prints and acknowledges the envelope, and keeps no
pointer it could fetch the file with later. No signal-cli command can fetch
it again: upstream treats this as by design (AsamK/signal-cli#2116), and
signal-cli has no command that sends Signal's linked-device
attachment-backfill request. While a download is in flight, signal-cli writes
`attachments/<name>.<random>.tmp` and deletes it in a `finally`. So no file
and no `.tmp` means the download started and failed cleanly. A leftover
`.tmp` means the process was killed mid-download.

What OpenMessage records (since this fix):

- The daemon stderr tracker parses those WARN blocks from `signal-cli`'s stderr
  (`signallive.parseAttachmentDownloadFailures`) and attaches them to the
  matching `receive` notification. The receive loop logs `signal-cli failed to
  download a Signal attachment while receiving it` with `attachment_id` and
  `cause`, stores the cause in `signal-receive-wal.ndjson` across crashes, and
  stores it in the envelope's `signal.jsonrpc` frame as `attachment_errors`
  (absent when nothing failed). The decoder projects it onto the attachment row
  as `last_error = 'receive: <cause>'`, and Signal's declared size as
  `size_bytes`. A replay from the receive WAL restores both `attachment_errors`
  and any raw log lines, and one from the recovery queue, which keeps only the
  JSON line, never erases a recorded cause.
- A download that gets "Could not find attachment with ID" is
  `signallive.ErrAttachmentNotStored` → `bridge.ErrMediaGone` →
  `media.ErrGone`, not a transient failure. The media service then marks the
  attachment **unavailable**: `last_error = 'unavailable: <reason>'`, with
  the receive-time cause appended when one was recorded. For the next hour
  (`unavailableRecheckAfter`, timed from `updated_at_ms`) requests answer
  from the row without running signal-cli. After that the next request asks
  once more, so a copy that comes back heals the row: for example signal-cli's
  `attachments/` restored after a re-link, which wipes it. The row stays
  `pending`, because the state column allows only `pending` and
  `downloaded` and an import must still be able to fill it.
  `/api/media/<id>` and `GET /api/v1/messages/<id>/attachments/<n>` answer
  **410 Gone** with `media: attachment is no longer available from its
  transport: signal-cli has no copy of attachment <id> …`. An unknown
  message or ordinal stays 404. A transport that is only unreachable (Signal
  not connected, any other signal-cli error) answers **503**. A transient
  failure never overwrites a receive-time cause or an unavailable mark. None
  of these is a 500.
- v2 reads mark an attachment as unavailable only while a download attempt's
  mark stands: an `unavailable:` `last_error` on a pending row, younger than
  the hour (`MessageAttachment.UnavailableReasonAt`). A receive-time report
  alone doesn't count. The mark shows as `media_unavailable` on the message.
  Past the hour the message reads as having a normal attachment again, so
  the UI fetches it and that fetch re-checks the transport. A transient
  failure at the re-check keeps the mark and restarts its hour. The
  web UI shows a disabled dashed card ("… unavailable · This app has no copy
  of the file. Ask the sender to send it again.") instead of a link. MCP
  message listings read `[attachment unavailable: this app has no copy, ask
  the sender to resend; message_id: …]`, and `download_media` answers
  `attachment unavailable: <reason>`. Media responses carry `ETag` (the blob
  hash) with `Cache-Control: private, no-cache`, so a replaced attachment is
  never served stale.

Before this fix the same case showed as a pending row with `size_bytes = 0`
and `last_error = "download_media: transient: download Signal attachment:
exit status 1: Could not find attachment with ID: <id>"`, `/api/media` 500,
and MCP `download_media` "message not found" (it searched only the legacy
store). Live case: 2026-10-21, an HTML file from a contact's linked device.
Its receive-time cause is unknown, because the WARN was discarded then.

Recover one, in order. First check another linked device: if Signal Desktop
shows the attachment as "File not available", it failed to download there
too. Then the sender's upload or the CDN copy is gone, nothing on this Mac
holds the bytes, and only a resend recovers them (the 2026-10-21 case).

1. **A backup of signal-cli's store has the file** (for example the
   pre-relink backup the "Re-linking Signal" section keeps): copy it back
   (`cp -n -p` into `<signal-cli dir>/attachments/`). Within an hour of its
   unavailable mark the attachment shows as a normal one again, and opening
   it downloads it as usual. To land it right away, import the file as in
   step 2.
2. **Another client of the account has it** (Signal Desktop on the same
   Mac, the phone): save the file from that client's UI. Don't open an HTML
   or other active attachment there; use its save/download action. Then hand
   it to the running app:

   ```bash
   openmessage media import <v2-message-id or v2msg:<id>:<n>> <saved file> [--sha256 HEX]
   ```

   This is `PUT /api/v1/messages/<id>/attachments/<n>` with the raw file as
   the body (optional `X-Content-SHA256`). The app accepts bytes only for a
   `pending` attachment, and only when they match the size Signal declared.
   It records the blob hash and marks the row `downloaded`. Re-sending the
   same bytes returns `imported: false`; different bytes for a downloaded
   attachment return 409, unless `--replace` (`?replace=true`) asks to swap
   them, which corrects an import of the wrong file. Empty files are
   refused. Rows written before this fix have `size_bytes = 0`,
   so the size isn't checked. Compare the file against `attachments[].size`
   in the message's frame (`inbox.payload` → `line.envelope.dataMessage`)
   first.

Then `download_media` with `save=true` (or `output_path`) writes a private
copy under the export root and returns its path and SHA-256.

## Reactions on v2-primary go through the outbox

On a v2-primary daemon the read API hands out v2 IDs (32-hex conversation and
message keys). The legacy reaction senders cannot place those: `/api/react`
used to tell platforms apart by a `signal:`/`whatsapp:` prefix or a
legacy-store lookup and fall back to Google Messages, so before this every
reaction from the UI or MCP to a v2 message, on any platform, went down the
Google path with a v2 message ID: with no Google client it answered
`503 not connected to Google Messages` (reproduced in
`TestR5ReactRoutesThroughTheOutboxOnV2Primary`), and with one it asked Google
to react to an ID that is not a Google message ID.
Legacy-primary daemons, including ones with `OPENMESSAGES_V2_SEND=1`, keep the
legacy senders unchanged.

**Routes.**

- `POST /api/react` `{conversation_id, message_id, emoji, action}` resolves the
  target by its v2 message ID and queues the reaction on the outbox
  (`MessageService.SendReaction`). The target decides the account and the
  conversation; `conversation_id` may be omitted, and when given must name the
  target's own conversation, by v2 ID or by its remote ID (`signal:+1…`, a
  WhatsApp JID, a Google thread id). It then waits up to 8 s for the reaction
  to settle, and the answer says how far it got:

  | Status | Body | Meaning |
  |---|---|---|
  | 200 | `success: true` | The platform accepted it (`confirmed`, or `store_failed`). |
  | 202 | `success: true, queued: true` | Stored, not delivered yet (`queued`, `dispatching`, `not_dispatched`). The app keeps retrying it; do not react again. A reaction to your own message that has not been sent yet (a scheduled send) waits here for it (`error_code: reaction_target_unsent`). |
  | 502 | `error` | `uncertain` (the transport call ended without an answer: it may have been applied) or `rejected` (the platform refused it, for example Google's phone answering `success: false` for a message whose ID will not change, stored as `error_class: unsupported`; it is not retried). A reaction to your own message whose send was canceled or rejected is `rejected` before any transport call (`error_code: reaction_target_never_sent`, error "the message it reacts to was never sent"). |
  | 409 | `error` | `canceled` before it was sent. |
  | 422 | `reaction_target_unavailable` | No v2 message with that ID, or not in that conversation. Nothing was queued. |
  | 501 | `error` | The account has no reaction sender (an import-only platform). |

  Every 2xx/409/502 answer carries `outbox_id` and `state`. The legacy handler
  answered only after the transport call; this one returns while delivery may
  still be in progress, which is what the 202 is for. A request without
  `idempotency_key` mints a new key, so repeating the POST queues a second
  reaction.
- `POST /api/v1/outbox/reactions` (same body plus a required
  `idempotency_key`) is the durable twin, like `/api/v1/outbox/messages`: it
  returns the submission at once and `GET /api/v1/outbox/<id>` follows it. A
  legacy-primary daemon answers it `409 legacy primary: use /api/react`.
- The MCP tool, in-process on a v2-primary daemon, queues on the outbox and
  waits up to 25 s. In transportless client mode it probes `/api/status` and,
  when the app reports `v2_primary`, submits to `/api/v1/outbox/reactions`
  and polls the delivery; otherwise it uses `/api/react`. Its result carries
  `outbox_id`, `state`, `idempotency_key` and `settled`; `settled: false` is not
  an error and means do not react again.

**What the user sees.** The adapters store nothing when they send a reaction
(the legacy senders updated the stored reactions themselves after the send).
So when the transport accepts a reaction, the outbox confirms the row and
writes the account's own reaction (`reactor_key = 'self'`, shown as "You") in
the same SQLite transaction (`OutboxRepository.ConfirmReaction`); without it
the reaction would appear only if a transport later reported it. Its time is
when the transport accepted it, and a later report for the same reactor key
replaces it when it carries a later time (the usual `ApplyReaction`
ordering). On Google Messages the phone's copy is authoritative instead:
every Google frame for a message applies that message's full reaction
snapshot (`ReplaceEmbeddedReactions`), which removes active reactors the
snapshot does not list, and the Google decoder names reactors by participant
ID rather than as self. So the next frame for the message replaces the "self"
row with the reactor the phone names, or removes it if the phone's copy does
not have the reaction yet; a reaction can disappear briefly and come back.
The transport's answer and the phone's frame race. When the outbox confirms a
Google reaction after a frame for the message that was received at or after
the transport call (`reaction_snapshot_fences.source_seq_ms`, the frame's
local receipt time, against the row's `transport_called_at_ms`) is already
stored, it writes no "self" row, because that frame may already list the
reaction. Before, both rows stayed active and the pill read 2 until the
message's next frame. A frame received after the call can still have left the
phone before the phone applied the reaction (the call is marked before the
adapter's conversation lookup, and a frame can carry another change to the
same message, such as another person's reaction). Then the reaction is hidden until the next
frame that lists it, the same gap the other order has, where that frame
tombstones the "self" row. A reaction that ends
`uncertain`, `rejected`, `not_dispatched` or `canceled` writes nothing, so the
thread shows only reactions that went out. While a reaction is `queued`,
`dispatching` or `not_dispatched` it is listed in the web UI's outbox tray,
with a Cancel button unless it is `dispatching`. If `/api/react` answered 202 and the reaction then ends
`rejected` or `uncertain`, the page that sent it shows a notice in the open
chat and keeps the reaction in the tray as failed, with a red count and a
Dismiss button. Only that page knows about it: a reload forgets it.

**WhatsApp reaction targets.** While a send's outcome is unknown
(`uncertain`), its message keeps the outbox request ID. WhatsApp knows it by
the ID the send derived from that (`whatsapplive.MessageIDForRequest`), so the
adapter names it that way when `bridge.MessageRef.UnderRequestID` is set.
Before, the reaction named an ID nobody had. If the send never arrived, the
reaction still reaches nothing.

WhatsApp names the message a reaction targets
by its chat, its ID, whether it is this account's own, and in a group its
sender (whatsmeow's `BuildMessageKey`, which reads an empty sender as this
account). The dispatcher passes the target's direction
(`bridge.MessageRef.Outgoing`) and stored sender, and
`whatsapplive.SendReactionRequest` addresses this account's message as its
own, an incoming message by its stored sender, and an incoming 1:1 message
with no stored sender as the other party's (the chat JID, as the legacy
sender did). An incoming group message with no stored sender cannot be
named, so nothing is sent: the row ends `rejected` (`error_class:
unsupported`, `error_detail` `send_reaction: unsupported: whatsapp reaction
target author is unavailable`). Before, both went out with an empty sender
and addressed a message of this account's that does not exist. Like a Signal
reaction whose target cannot be named (above), it is not retried: if the
message is later stored with its sender, react again.
In a group, a stored sender that is neither a sender's JID (on the
phone-number, LID, hosted or bot server) nor a phone number (digits, with or
without a leading `+`) is refused the same way; that includes the group's own
JID, which the history decoder stores as the sender of a group message that
names no participant. In a 1:1 chat such a sender is replaced by the chat, as
a missing one is.

In a group the sender is sent in the form the message arrived with, the form
whatsmeow puts in the keys it builds for a received message
(`MessageInfo.Sender`): the member's LID (`<digits>@lid`) when the message was
addressed by LID, the phone number otherwise. Live ingest stores the phone
number whenever whatsmeow knew the LID's number when the message arrived, and
`<digits>@lid` when it did not; history sync stores the phone number when the
sync's own number mappings name it, and otherwise the form the phone's history
gives. So `SendReactionRequest` sends a stored LID as it is, and maps a stored
phone number back to its LID (whatsmeow's LID store, then the session store's
`whatsmeow_lid_map`) when the group addresses members by LID. The store does
not record each message's addressing, so the group's current addressing stands
in for it: a message from before the group moved to LID addressing is named by
its LID too. The addressing comes from the whatsmeow group cache that
`SendMessage` reads to choose the identity it sends with; when the cache does
not hold the group, the lookup fetches it and `SendMessage` then uses that
copy. A phone number whose LID is not known, or a group whose addressing cannot
be read, goes out as stored (and `SendMessage` repeats the lookup and reports a
group it cannot read, as before). Before, a stored LID went out as
`<digits>@lid@s.whatsapp.net`, which names no member, and a stored phone number
went out as the phone number in a LID group. whatsmeow's own message-secret
lookup accepts a key's sender in either form, so the phone number may have
matched too; the LID is the form the message carries. 1:1 chats with a phone
number or a LID were never affected: whatsmeow puts no participant in their
messages' keys (a bot's chat, for one, does get one).

Messages migrated from the legacy store, or imported from WhatsApp Desktop,
before the fix in "WhatsApp LIDs stored as phone numbers" above can name a LID
sender by the LID's digits as a phone number (`+<lid digits>`). Such a sender
looks like a phone number here and goes out as `<lid digits>@s.whatsapp.net`
until `openmessage repair whatsapp-lid` rewrites it.

A WhatsApp send goes out under an ID derived from its request ID
(`whatsapplive.deriveWebMessageID`), and its message is renamed to that ID
when the send is confirmed. Until then the message is still named by the
request ID itself, an ID WhatsApp never sees. So a reaction to a WhatsApp
message of yours that has not been sent yet is held, and one to a message
whose send was canceled or rejected is rejected (see "Reactions stuck
retrying" below), rather than addressed to that ID. A message whose send is
`uncertain` or `store_failed` is still named by the request ID, but a reaction
to it is addressed to WhatsApp's ID (see "WhatsApp reaction targets" above).

**WhatsApp read-receipt senders.** A WhatsApp read receipt names the messages
it covers by their chat and IDs, and in a group by their sender too:
whatsmeow's `MarkRead` puts the sender in the receipt's `participant` attribute
(its documentation requires one in a group) and names one sender for every
message a receipt covers. `whatsapplive.MarkReadRequest` names a group sender
the way a reaction names it (above): a stored LID as stored, and a stored phone
number as its LID when the group addresses members by LID. That is also the
form whatsmeow's own delivery receipt for the message named, since it copies
the participant the message arrived with. Reading the group's addressing
fetches the group from WhatsApp if whatsmeow's cache does not hold it (which
also stores the LID of each member the response names by both number and LID,
so it is read before the number's LID is looked up). For a read receipt that
fetch has 10 s of the receipt's 45 s; if it fails or runs out, the receipt goes
out naming the stored phone number (`MarkRead` does not read the group cache).
The 10 s does not cover waiting for whatsmeow's group cache lock, which another
caller holds across its own fetch. A group receipt whose stored sender is
neither a sender's JID nor a phone number (the same test as for reactions) is
refused before anything is sent: the row ends `rejected` (`error_class:
unsupported`, `error_code: mark_read`, `error_detail` `mark_read: unsupported:
whatsapp read receipt sender is not a user's JID or phone number`), and the
read cursor keeps its new position. A message with no stored sender is not
refused. This account's own messages have none (neither the send path, ingest
nor migration gives an outgoing message a sender identity), so a receipt for
one goes out with no participant, as before. Before, a stored LID went out as
`<digits>@lid@s.whatsapp.net`, and any other value went out as
`<value>@s.whatsapp.net` (less a leading `+`; a bare `+` went out with no
participant). In a 1:1 chat `MarkRead` sends no participant, so nothing changed
there. When a request covers messages from several stored senders, the WhatsApp
adapter sends one receipt per sender, in the order each first appears. Before,
one receipt named the first message's author for all of them. A refused sender
does not hold up the others' receipts; the refusal is reported after they are
sent. A transport failure ends the request, and so does the end of its context:
the 60 s `callTransport` bound covers the whole request. The dispatcher puts
one message, the read cursor's, in each request. As of 2026-10-21 no production
path queues a v2 read receipt: nothing outside tests calls
`messaging.MessageService.MarkRead`, and `/api/mark-read` only moves the
cursor. So none of this has reached a live install yet.

**Reactions stuck retrying.** A reaction the transport cannot deliver yet goes
`not_dispatched` and retries (every 5 s by default) with no cap. A target
that can't be named (above) is not among them, and neither is a refusal: when Google's phone answers a reaction
with `success: false`, the row ends `rejected` after one attempt
(`error_class: unsupported`, `error_code: send_reaction`, `error_detail`
`send_reaction: unsupported: Google Messages refused the reaction`), because a
retry would send the same request. Before that change it went
`not_dispatched` and was sent again every 5 s.

A reaction to a message of your own that is still named by its send's request
ID (Google's TmpID) depends on how far that send has got
(`messaging.targetSendProgress`):

- **Not sent yet** (`queued`, `dispatching`, `not_dispatched`, such as a
  scheduled send). The platform has no such message, so the dispatcher holds
  the reaction before the transport call, on every platform: no phone call, no
  transport attempt counted. The row goes `not_dispatched` with
  `error_class: transient`, `error_code: reaction_target_unsent` and
  `error_detail` `the message this reaction targets has not been sent yet (its
  send <outbox id> is <state>)`. It is tried again 1 ms after the send is next
  due (a scheduled send's time, or a retrying send's next attempt), and never
  sooner than 5 s. So a reaction to a message scheduled for tomorrow waits for
  tomorrow, and the dispatcher, which takes due rows in the order they fell
  due, sends the message first. Retrying the send early
  (`POST /api/v1/outbox/<send id>/retry`) or canceling it makes the reactions
  held for it due 1 ms later, in the same transaction
  (`OutboxRepository.Cancel`, `RetryNotDispatched`, `RetryRejected`): they
  follow a retried
  send at once, and a canceled send's reactions are rejected (next bullet).
  A cancel or retry that lands while the dispatcher is holding a reaction
  for that send (the reaction is `dispatching`, so the wake passes it by) is
  caught when the dispatcher reads the send again after recording the hold
  (`wakeIfSendChanged`).
  Before, the reaction went to the transport with the request ID: Google
  asked the phone with the TmpID, and a refusal was retried every 5 s until
  the send went out and its echo renamed the message, the send was canceled
  or rejected (the next refusal was then final), or someone canceled the
  reaction; WhatsApp addressed it to an ID no WhatsApp message has (above);
  Signal refused it before signal-cli, every 5 s.
- **Never sent** (`canceled`, or `rejected` by the platform). The platform
  never got the message and won't unless someone retries a refused send, which
  doesn't bring its reactions back, so the dispatcher rejects the
  reaction before the transport call: `rejected`, `error_class:
  unsupported`, `error_code: reaction_target_never_sent`, and `/api/react`
  answers 502 "the message it reacts to was never sent". Before, it went to
  the transport naming the request ID: Google asked the phone and rejected
  the reaction on its refusal, WhatsApp addressed it to no message (and
  recorded it as sent when WhatsApp accepted it), and Signal retried it
  every 5 s for good.
- **Sent less than a minute ago** (`confirmed` and waiting for the echo,
  `uncertain`, or `store_failed`, timed from the send row's `updated_at_ms`:
  when the transport's answer was recorded, or later lease recovery or a
  reconcile).
  The phone's echo may still rename the message to the phone's own ID, so the
  dispatcher marks the target `ProvisionalRemoteID`. A refusal of it goes
  `not_dispatched` (`error_detail` `send_reaction: transient: Google Messages
  refused a reaction to a message still named by its send's request ID`), and
  the retry after the echo names the phone's ID.
- **Sent a minute ago or more.** The target is no longer provisional, so a
  refusal is final (`rejected`, as above). The minute is
  `sqlite.EchoMaxLag`, the longest lag at which echo pairing
  (`internal/storage/sqlite/uncorrelated_echo.go`) considers an echo at all.
  On the live install all 44 measured echoes were first seen 0.28-0.79 s
  after their send, and pairing by content takes one only within about
  6.2 s. On the live install the phone sent every echo without a TmpID when
  this was checked (2026-10-16), and content pairing takes text sends only,
  so a media send keeps its TmpID for good. (A text whose echo was stored
  before its send was recorded can still be paired after the minute, by the
  startup repair or a later frame for the message; every measured echo
  arrived after.) A refused reaction to a message that keeps its TmpID is
  now sent at most 13 times per window (once per 5 s for the minute, then the
  final one; a later lease recovery or store repair of the send starts a new
  window), where before it was sent every 5 s for as long as the message
  kept it. If the phone did not have the message yet, react again once it does.

Find the reactions still retrying with:

```bash
om_curl "http://127.0.0.1:7007/api/v1/outbox?limit=100" | jq '.[] | select(.kind=="reaction")'
```

and cancel one with `POST /api/v1/outbox/<id>/cancel`.

**A count one higher than the reactors shown.** A migrated message whose legacy
reaction named nobody (`[{"emoji":"👍","count":1}]`) keeps it as an anonymous
reactor (`reactor_key = 'anon:👍'`, `migration/transform.go`). Reacting 👍 to it on v2 adds "me" beside
it, so the pill reads 2 with only "You" listed.

## Disk use: the WAL cap and free pages

Both stores set `journal_size_limit` to 64 MiB, which limits the retained WAL
size when a later write restarts the WAL after a complete checkpoint. Until PR
#277 neither set `journal_size_limit`, and SQLite never shrinks a WAL file on
its own: after a checkpoint it writes the file from the start again, so the
file kept the largest size it ever reached for as long as any process held the
store open. The daemon and every MCP client hold it open, and on 2026-11-03
`messages.db-wal` stood at 1.0 GB. Each store now sets the limit on every
connection through its DSN (`db.JournalSizeLimitBytes`,
`sqlite.journalSizeLimitBytes`), since the pragma holds per connection. Once a
checkpoint has copied every frame back and no reader still uses the WAL, the
next commit truncates the file to 64 MiB, or to that one transaction if it is
larger. An oversized WAL can therefore remain after a successful checkpoint
until the next write restarts the WAL; if it stays well above 64 MiB across
writes, checkpoints can't finish, usually because a reader keeps an old
snapshot open.

Deletes leave pages on SQLite's freelist. Later writes reuse them, but the
file doesn't shrink. On 2026-11-03, 1.69 GB of the legacy store's 1.88 GB sat
on the freelist, left by the delete-and-re-add churn and search-index
rebuilds that PR #273 stopped. The v2 store's freelist held nothing, so v2
gets only the WAL cap.

- **New legacy stores use incremental auto-vacuum.** `db.New` sets
  `auto_vacuum=INCREMENTAL` before the switch to WAL, which writes the first
  page and fixes the mode. An existing store keeps its mode: SQLite turns
  auto-vacuum on for a store that already has pages only during a VACUUM.
- **The daemon returns an incremental store's free pages.** The legacy
  free-page reclaimer (`cmd/legacy_free_pages.go`) runs only in the daemon
  (`serve` with transports, not demo). Its first pass comes 3 minutes after
  start, then one every 15 minutes. A pass starts once the freelist holds
  16 MiB and runs `PRAGMA incremental_vacuum` in 4 MiB steps, 200 ms apart,
  until a step comes up short, then runs a non-blocking `PASSIVE` checkpoint
  (retrying on subsequent intervals if an active reader delays it) so the main
  file shrinks on disk even when the reclaim wrote fewer than 1,000 WAL frames.
  It logs `returned the legacy store's free pages to the filesystem` with
  `freed_bytes`.
- **A store without auto-vacuum needs one rewrite.** On such a store the
  reclaimer logs once per daemon run: `the legacy store holds free pages that
  only a rewrite can return; quit the app and run openmessage compact
  --apply`.

### Compacting the legacy store

`openmessage compact` reports the store's main file, free pages, WAL and
auto-vacuum mode, and what `--apply` would need. It only reads, so it can run
beside the app. With no write-ahead log it reads the counts from the database
header. Beside a WAL it reads through SQLite with the `-shm` opened read-only,
so the app's latest commits count, and it never writes to the store, the
`-wal` or the `-shm`. (If the app quits at that moment, SQLite can leave an
empty `-wal`, as quitting can.) It stops (exit 3) when a nonempty `-wal` has
no `-shm`, as after an unclean shutdown or a copy, or when
`messages.db-journal` holds an interrupted write: open and quit the app once,
then run it again. It stops too when a `-wal` or `-shm` is not a regular file,
such as a symlink or a FIFO. Don't open the app then: it would change the mode
of the file a symlink points to, and SQLite refuses a symlinked `-wal` or
`-shm` and fails, or can block, on a FIFO. Remove a FIFO. Replace a symlink
with a copy of the file it points to when that file is this store's own
regular `-wal` or `-shm`, and remove any other symlink. It also stops when
`messages.db` holds less than one SQLite page (512 bytes), as after an
interrupted copy, because SQLite deletes a `-wal` beside a main file it takes
for empty: keep the `-wal` and restore the store from a backup.

```
OPENMESSAGES_DATA_DIR="$HOME/Library/Application Support/OpenMessage" openmessage compact
```

`--apply` rewrites the store. Quit the app first: it refuses while another
process holds the instance lock or anything answers on the app's port. In
order, it:

1. checks free disk. The backup, VACUUM's temporary copy (in `SQLITE_TMPDIR`,
   else `TMPDIR`) and the WAL during the rewrite each need about the size of
   the live pages plus a tenth and 64 MiB, added up per filesystem;
2. backs the store up with `VACUUM INTO`, which reads it without writing, to
   `--backup-dir` (default `<data-dir>/compact-backups/<UTC stamp>/`;
   `messages.db` 0600 in a 0700 directory), and runs `quick_check` on the
   backup. It resolves symlinks in the part of that path that already
   exists, then walks to the directory from `/` without following symlinks.
   It refuses the destination (exit 3) if any directory on the way belongs
   to someone other than you or root, or is group- or world-writable without
   the sticky bit, as a umask of 002 leaves `~/.local`; pass a private
   `--backup-dir` then. It holds the new directory and file open, and stops
   (exit 5) if the path no longer leads to them before or after `VACUUM INTO`,
   or after the backup's `quick_check` and digest;
3. digests every ordinary table of the backup and of the store, the search
   index's included: each table's row count and a sum of one SHA-256 per
   row, which ignores row order and rowids. If any table differs, another
   process wrote between the two reads, and it stops (exit 5) without
   rewriting anything;
4. opens the store with `db.OpenMaintenance` (URI-encoded `mode=rw`, skipping
   migrations and deduplication so no rows are altered) and verifies its
   digest still matches the backup;
5. runs `VACUUM` into incremental auto-vacuum, then a TRUNCATE checkpoint,
   which shrinks the main file to its live pages and empties the WAL. A store
   without auto-vacuum changes mode within that `VACUUM`; a FULL store
   changes right after it commits. Either way a `VACUUM` that fails before
   its rewrite commits leaves the store and its mode as they were. A failure
   after the rewrite commits, such as in a FULL store's mode switch or the
   checkpoint, exits 6 with the store already rewritten; a failed switch
   leaves it FULL;
6. digests the rewritten store once more against the verified backup, stops
   (exit 5) if any table changed, and runs `quick_check`.

It prints paths, sizes and counts, never message content. Exit codes: 2 the
app runs or another process holds the lock, 3 a preflight check failed (no
store, a truncated main file, a `-wal` or `-shm` that is not a regular file,
an unreadable WAL or journal, too little disk, the backup directory exists or
sits under a directory another user could change), 4 the backup failed, 5 a
check failed, 6 the rewrite failed. A second run finds nothing to do and takes
no backup.

On a clone of the live store (2026-11-03: a 1.75 GiB file, 1.57 GiB of it
free, 15 tables, 291,138 rows), `--apply` took 43 s, 9.7 s of it the rewrite.
The file went to 178 MiB with no free pages, the backup took another 178 MiB,
and free disk dipped 0.73 GiB at the peak. The app stays down that long. A
run this short needs no [watchdog
parking](#parking-the-launchd-watchdog): a relaunch takes two failed probes 5
minutes apart.

Close every process holding `messages.db` open — including the daemon, MCP
clients (`openmessage serve --mcp-stdio`), and one-shot CLI commands — before
running `--apply`. Compaction acquires SQLite's exclusive lock to guarantee
the backup matches what is rewritten, so an idle MCP client holding a shared
WAL lock will cause `--apply` to fail with exit 2 after taking the backup. If
an earlier run completed `VACUUM` with a busy checkpoint, rerunning `--apply`
when the store is already in incremental mode with zero free pages runs only
the `TRUNCATE` checkpoint without needing space for another backup or rewrite.

The backup stays where the command wrote it. Delete it once the app has run
normally on the compacted store.

## Deploying a new build to a live install

**`RELEASE=1` is required.** Without it `build.sh` stamps the dev bundle id
(`com.openmessage.app.dev`) on purpose — see [bundle-id
shadowing](#bundle-id-shadowing--only-one-app-may-claim-comopenmessageapp).
Copying a dev-id build into `/Applications` would silently orphan the
`defaults write com.openmessage.app V2Primary` lever and the notification grant.

```
RELEASE=1 DEVELOPER_ID="Developer ID Application: Max Ghenis (8VB5UKQZC6)" ./macos/build.sh
osascript -e 'quit app "OpenMessage"'      # fully quit; `open -a` on a running app won't relaunch it
rm -rf /Applications/OpenMessage.app && cp -R macos/build/OpenMessage.app /Applications/
xattr -cr /Applications/OpenMessage.app
open -a OpenMessage
```

A build with a new schema migration applies it when the new app starts,
before its v2 stack (and so v2 ingest) exists. Any other copy of the binary
must then match it: until it does, `openmessage read`/`status` and the MCP
client refuse the store (a newer binary asks you to reopen the app; an older
one reports the store as newer than supported). With the MCP config and
`/usr/local/bin/openmessage` pointing at the bundle's binary (see "MCP config"),
there is no other copy to update.

**Backend-only swap.** When the Swift app is unchanged since the installed
build, only the Go binary needs replacing. That skips the Swift build, the DMG,
and most of the disk. The installed build's `git describe` is the
`serverInfo.version` in an MCP `initialize` response; don't swap over a build
whose version ends in `-dirty`. Check the precondition against the working
tree, whose entitlements files the recipe signs with:
`git diff --stat <installed-commit> -- macos/` must print nothing.

Build to a file named `openmessage`: codesign takes the signing identifier from
the file name, and `build.sh` signs the helper as `openmessage`. Swap it in by
rename, never `cp` over the live path (see "MCP config" above for why):

```
mkdir -p /tmp/om-swap
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 GOWORK=off go build -trimpath \
  -ldflags="-s -w -X main.version=$(git describe --tags --always --dirty)" -o /tmp/om-swap/openmessage .
codesign --force --options runtime --entitlements macos/OpenMessageHelper.entitlements \
  --sign "Developer ID Application: Max Ghenis (8VB5UKQZC6)" /tmp/om-swap/openmessage
codesign -dv /tmp/om-swap/openmessage 2>&1 | grep -x 'Identifier=openmessage' || echo STOP
R=/Applications/OpenMessage.app/Contents/Resources
cp -p "$R/openmessage" ~/openmessage-backend.prev   # rollback copy, a bare file
osascript -e 'quit app "OpenMessage"'
cp /tmp/om-swap/openmessage "$R/openmessage.new" && mv -f "$R/openmessage.new" "$R/openmessage"
codesign --force --options runtime --entitlements macos/OpenMessage.entitlements \
  --sign "Developer ID Application: Max Ghenis (8VB5UKQZC6)" /Applications/OpenMessage.app
codesign --verify --deep --strict /Applications/OpenMessage.app
xattr -cr /Applications/OpenMessage.app
open -a OpenMessage
```

The identifier check must print `Identifier=openmessage`; if it prints `STOP`,
stop before the swap. To compact the legacy store in the same downtime, run
`OPENMESSAGES_DATA_DIR="$HOME/Library/Application Support/OpenMessage"
"$R/openmessage" compact --apply` after the `mv` and before `open -a
OpenMessage` (see [Compacting the legacy store](#compacting-the-legacy-store)). A quick swap needs no
[watchdog parking](#parking-the-launchd-watchdog): a relaunch takes two failed
probes 5 minutes apart. If you park it, remove
`$HOME/Library/Application Support/OpenMessage/watchdog-disabled` right after
`open -a OpenMessage`.

To roll back, stage the `.prev` copy and rename it into place (a copy, so the
`.prev` file survives), then re-sign the bundle:

```
cp -p ~/openmessage-backend.prev "$R/openmessage.new" && mv -f "$R/openmessage.new" "$R/openmessage"
```

A binary rollback works only when the new build added no migration
(`git diff --stat <installed-commit> -- internal/storage/sqlite/migrations/`
prints nothing): an older binary refuses a store migrated past it. Otherwise
the options are to roll forward, or to restore a copy of `v2/store.sqlite3`
taken before the swap with sqlite3 `.backup`. Don't copy the raw file and its
`-wal`/`-shm` instead: open MCP clients keep connections, and the last one to
close may checkpoint the WAL into the main file mid-copy. Restoring loses
whatever the new build stored after the swap. `openmessage backup` does not
copy `v2/`.
Keep the old binary as a bare file, not inside an `.app` (see "Bundle-id
shadowing"). An arm64-only binary is fine on an Apple Silicon install; the next
full `build.sh` deploy restores the universal one.

Confirm the deployed bundle kept the release id:

```
/usr/libexec/PlistBuddy -c 'Print :CFBundleIdentifier' /Applications/OpenMessage.app/Contents/Info.plist
# -> com.openmessage.app   (NOT ...app.dev)
```

**Building from a nested `.claude/worktrees/*` checkout needs `GOWORK=off`.**
Go walks up, finds `~/openmessage/go.work`, and resolves the main module to the
parent — `go build .` then fails with "main module … does not contain package
…/.claude/worktrees/<name>". Prefix the build with `GOWORK=off`.

## Bundle-id shadowing — only one .app may claim `com.openmessage.app`

LaunchServices resolves "OpenMessage" (Spotlight, Dock, `open -a OpenMessage`,
notification clicks) to *any* registered bundle declaring
`CFBundleIdentifier = com.openmessage.app`. Every build output, backup, and
Xcode archive used to declare it, so a stale build could be launched instead of
the installed app. This caused two outages; on 2026-07-25 a build predating the
self-heal OSID fix (PR #148) latched Google Messages in `needs_repair` for
~10.5h (06:54 → ~17:20).

Two fixes that **don't** work — verified 2026-07-25:

- `lsregister -u <path>` is **not durable**. Any LaunchServices rescan
  re-registers the bundle; a forced rescan brought all 14 straight back.
- Renaming `Foo.app` → `Foo.app.disabled` does nothing. LaunchServices
  registers on bundle *structure*, not the `.app` extension — it re-registered
  every renamed bundle at its new path.

What works:

- **Build outputs:** unless `RELEASE=1`, `build.sh` stamps
  `com.openmessage.app.dev` **and** names the bundle `OpenMessage (dev)`
  (`CFBundleName` + `CFBundleDisplayName`). Both matter: id-based launches
  (notification clicks, `open -b`) resolve by `CFBundleIdentifier`, but
  name-based launches (`open -a OpenMessage`, Spotlight) resolve by the
  registered *name*, which comes from the plist — **not** the `.app`
  filename (a bundle renamed on disk still registered as "OpenMessage" from
  its plist). With both stamped, neither launch path can land on a dev build.
- **Backups/archives kept on disk:** rename `Contents/Info.plist` →
  `Contents/Info.plist.disabled`. With no `Info.plist` LaunchServices can't read
  a bundle id. Lossless and reversible; see `~/openmessage-ROLLBACK-README.md`
  for the restore recipe.

**Sharp edge — don't run a dev GUI on the live machine.** Because the dev id
differs, macOS no longer dedupes it against the installed app: launching a dev
build alongside it starts a real second GUI. That GUI *adopts* the daemon
already listening on port 7007 (`BackendManager.reuseExistingBackendIfNeeded`
— transport-safe, it won't spawn a competing stack), but its stop path
SIGTERMs the adopted PID — **quitting the dev GUI kills the live backend out
from under the installed app.** If that happens, relaunch the installed app.
Tracked with the other dev-id-scoped traps in issue #165.

Audit (should print exactly `/Applications/OpenMessage.app`):

```
/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister -dump \
 | awk '/^[[:space:]]*path:[[:space:]]/ { p=$0; sub(/^[[:space:]]*path:[[:space:]]*/,"",p); sub(/ \(0x[0-9a-f]*\)$/,"",p) }
        /^[[:space:]]*identifier:[[:space:]]/ { id=$0; sub(/^[[:space:]]*identifier:[[:space:]]*/,"",id);
        if (id=="com.openmessage.app") print p; p="" }' | sort -u
```

Note `mdfind "kMDItemCFBundleIdentifier == 'com.openmessage.app'"` is **not** a
reliable audit — Spotlight keeps stale metadata for neutralized bundles and
skips dot-directories entirely (two hidden rollback bundles were found only by
a forced `lsregister -R -f`). Filter the `lsregister` dump by `identifier:` as
above.

The user's data and pairing **persist** — they live in the data dir, not in the
`.app` bundle. A fresh restart re-establishes the Google long-poll, which can
briefly show "reconnecting" before it settles (see throttling note above).

## Verifying after support work

- `curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:7007/` → 200
- `/api/status` → `google/whatsapp/signal` connection + `google.needs_repair`
  (and `google.repairs_paced`, which should stay 0/absent)
- A real send shows `OUTGOING_DELIVERED` in
  `/api/conversations/<id>/messages`. Don't re-send a user's real message as a
  "test" (duplicate risk on `UNKNOWN`, which is ambiguous about whether it sent);
  if you must test connectivity, get explicit per-send permission.
- For the ingest cutover checklist, run the [ingest smoke](#ingest-smoke)
  before switching readers.

### Ingest smoke

Read `om_curl http://127.0.0.1:7007/api/status | jq '.v2_ingest'`. A healthy
enabled stack reports `enabled: true`; under `per_account`, `appended` grows as
receive frames arrive, message-bearing frames advance `projected`, and
`quarantined` remains `0`. Catch-up history never moves `appended`,
`deduped` or `projected` (it has its own `history_*` counters), so their
growth is evidence of live delivery. An idle WhatsApp or Signal account can legitimately
stay at zero until a new inbound/history frame arrives.

The manual receive-only check is:

```sh
LIVE_PLATFORMS=google GOWORK=off go test -tags livetransport \
  -run TestLiveIngestVerification -v -count=1 -timeout 10m \
  ./internal/livetransport/
```

It sends nothing. Add `whatsapp` or `signal` to the comma-separated
`LIVE_PLATFORMS` list only when that platform will receive a real frame within
the test deadline; use `LIVE_GOOGLE_CONV`, `LIVE_WHATSAPP_CONV`, or
`LIVE_SIGNAL_CONV` to override the expected self-thread remote ID.
