# Adding Facebook Messenger and Google Chat

Design note, 2026-12-12. Nothing described here is built, and `go.mod` is unchanged. Nobody logged in to Facebook or Google, used anyone's cookies, or ran a third-party client against an account for it. The evidence is source code and web pages read that day, plus offline tests against fake local servers. *Inferred* marks a conclusion that nobody has tested. Line references are to mautrix-meta [`da2e1c8`][meta-head] and OpenMessage `d9c6c3599`.

## Recommendation

OpenMessage can probably support a personal Messenger account, starting with reading only. One question could still block encrypted chats: I found no report of anyone setting them up with facebook.com cookies, the sign-in recommended here, since Meta changed its side on 3 December. The first live test should check that first.

- **Run mautrix-meta's connector inside OpenMessage.** mautrix is an open-source project that links chat apps to Matrix, an open chat network, and mautrix-meta is its Messenger code. Its *connector* signs in, stays connected, and turns what Facebook sends into chats and messages for a Matrix server. We would write a small *local layer* that saves them to OpenMessage's store instead. mautrix's developers keep maintaining the hardest part, which is what to do when Facebook logs an account out or asks for a security check.
- **Save a raw copy of each update before the connector acts on it.** The connector can lose messages without saying so when a write fails. The raw copy should let us find and repair them. It takes a 16-line patch to the connector.
- **Don't use the encrypted-backup PIN.** mautrix-meta can read the encrypted backup that a six-digit PIN opens, but Meta [ended sessions][pr589] both times mautrix tried the lookup on users. Get old messages by paging back through unencrypted chats and by importing Facebook's own exports.
- **Prove it offline before any sign-in.** Facebook [allows one personal account per person][fb-terms], so nobody can practise on a spare one. Steps 1 to 6 are written and tested against a fake server, and the first sign-in comes after them.
- **Start when mautrix-meta's next release comes out**, expected on 16 December. The current one, v0.2611.0, can't set up encrypted chats on a new login, because Meta [removed an endpoint it calls][pr718].

Reading live messages takes six PRs and about 3,600 to 6,600 lines, not counting tests. History adds 900 to 1,500, and sending adds 900 to 1,650. Expect the upper half: OpenMessage's WhatsApp and Signal packages are each about 9,000 lines.

### Decisions for the owner

1. **Accept the [account risk](#account-risk)?** Answer this first, because a no skips most of the work. The usual bad outcome is a forced log-out or a security check. A disabled account is rarer but reported. Say yes only if you could live with losing the account, for days or for good. The first sign-in still waits for a separate go.
2. **[License](#licensing) OpenMessage as AGPL-3.0-or-later?** Answer before publishing a release with Messenger in it. The suggestion is yes.

If the answer on risk is no, build only the export importer: step 3, the part of step 2 that lets the ingest worker accept Messenger, then step 7a. It never connects to Facebook and doesn't need mautrix-meta. It brings in old messages up to the day of the export, and no new ones.

## How live messages work

The official API can't do this. Meta's Messenger Platform [works through a Facebook Page][platform], and its docs describe no access for a personal profile. Europe's messaging-interoperability route is for [providers that sign an agreement with Meta][interop], not individuals.

Messenger has two connections, and reading everything needs both:

| | Unencrypted chats | Encrypted chats |
| --- | --- | --- |
| Carries | Groups and one-to-one chats that Meta hasn't encrypted, Marketplace, older history | One-to-one chats that Meta has encrypted, and encrypted groups |
| Client | [`messagix.Client`][new-client], over Meta's own websocket | [`PrepareE2EEClient`][prepare], which returns a `whatsmeow.Client`, the library OpenMessage uses for WhatsApp |
| Message ID | `mid.$…` | A long number chosen by the sender's app |
| Time | Milliseconds | Whole seconds |
| If OpenMessage can't save a message | Meta is told it arrived anyway | Meta isn't told, if the connector's event buffer is set to 0, so it should send the message again (*inferred*) |

mautrix-meta has no `internal/` packages, so OpenMessage can import all of it, as it does `mautrix-gmessages`.

- **Sign-in uses three cookies**, [`xs`, `c_user` and `datr`][cookies], from a signed-in facebook.com session. mautrix-meta also offers a password login that imitates a Meta mobile app. Prefer cookies, because OpenMessage then never sees the password.
- **Encrypted chats need a second credential.** [`RegisterE2EE`][register] adds OpenMessage to the account as an encrypted device. That client gets its tokens through the unencrypted one, so one OpenMessage account must own both connections.
- **Disconnecting must remove that device.** Ending only the Facebook session [leaves it registered][pr676].
- **Some accounts are in a Meta experiment** that hides new messages in some unencrypted chats from the web connection. mautrix-meta [recovers them][pr764], usually [5 to 9 seconds late][pr775]. v0.2611.0 lacks that fix too.

### Why not write our own

We could use only mautrix-meta's client package, `pkg/messagix`, and write the rest.

| | Write our own | Run mautrix's connector (recommended) |
| --- | --- | --- |
| What we write | Reconnecting, lockout handling, gap filling, chat mapping, decoding | The local layer, a decoder for its events, the raw copy and repairs, and the adapter that stops and restarts it |
| When Meta changes its behaviour | We notice upstream's fix and copy it. The four files we would be rewriting took 71 commits in six months | We update the version and reapply our patch |
| Losing messages | Our inbox gets each one first | It can drop one and report success, so it needs the raw copy |
| Reading live messages | 4,800–8,200 lines | 3,600–6,600 lines |
| Helps with Google Chat | Little | 1,700–2,900 of those lines are shared |

[`bottled-fb-messenger`][bottled] already runs mautrix-meta's connector unmodified with a local store. We ran the real connector against a fake server. These results are for unencrypted chats:

- The test store refused one write and every write after it. The connector still told the server that everything had arrived, but only one of four messages was saved. **So the local layer must stop at the first failed write and restart.**
- After a restart, the connector recovered the missing messages when the fake server's reply included each chat's newest message. When the reply listed only the chat, it recovered nothing, but that rests on our guess at how Meta answers the connector's next request.
- When an edit arrived before its message was saved, the connector dropped the edit, 20 times out of 20. The raw copy had all 20.

The encrypted half of the patch and the repair itself are untested. Switch to writing our own if step 2 can't make OpenMessage's store match what the fake server sent, or if the first live test shows that recovery fails in practice.

### Build check

Scratch copies of OpenMessage compile and pass `go vet` with mautrix-meta's whole connector linked in. The WhatsApp, Signal and bridge-adapter tests pass with its client, except one GIF test that also fails on unmodified `main` on that Mac. The macOS arm64 binary grows from 47 MB to 68 MB.

The connector raises `whatsmeow`, `go.mau.fi/util` and `golang.org/x/net`. `go.mod` must also copy upstream's `replace` line for `github.com/imroc/req/v3`, because Go ignores a dependency's own.

## Message history

mautrix-meta's roadmap still lists message history as undone for encrypted chats. That is out of date: [version 26.10 added it][changelog], [off by default][backfill-flag], through the PIN.

| Source | Covers | Misses or costs | Matches live messages by |
| --- | --- | --- | --- |
| Paging over the live connection | Unencrypted chats | Every chat that is now encrypted, including its older, unencrypted part. The connector pages those only with the PIN | Message ID |
| Encrypted backup, through the PIN | Encrypted chats, as far back as the backup goes | The session risk, and another enrolled device. [Skips messages it can't decrypt][skip] | Message ID |
| Facebook's "Download your information" | Unencrypted chats, as JSON with media. *Inferred:* also the older part of chats that are now encrypted | No message IDs, and people only by display name | Chat, sender, time and text |
| Messenger's "Download secure storage data" | Encrypted chats in the backup | No message IDs, replies or edits. One user found [chats and attachments missing][valerian] | Chat, sender, time and text |
| Messenger's web page | Encrypted chats, loaded by the page's own code | Needs a script or extension in a signed-in browser, and breaks when Meta changes the page | Message ID (*inferred*) |

**Duplicates.** Outside Google Messages, OpenMessage treats two messages as the same only when account, conversation and message ID all match. Paged messages carry the same IDs as live ones. Exported messages carry none. The ingest worker refuses a message without an ID, and one with an invented ID becomes a second copy.

The importer therefore has to compare before it writes: same chat, sender, **whole second** and text. Milliseconds won't do. Live encrypted messages don't have them, and the export's last three digits probably come from [a formula over the message ID][sort-order], not the clock (*inferred*). One real export would show how well this works.

**Order.** Import the exports once the live connection knows the chats, so that a chat known only by name can join the right conversation. If the encrypted export turns out incomplete, a small web-page exporter comes next. [`messenger-archive`][valerian] is a public-domain example.

**Imports must write the v2 store**, because `openmessage import` writes only the legacy one. v2 already has an import path that adds missing messages and never overwrites one, but `internal/ingest/worker.go` allows it only for Google.

## Where it fits in OpenMessage

Messenger would be a fourth `bridge.Adapter`, with one account whose `bridge_key` is `messenger`. No table lists the allowed platforms, so v2 needs no migration. **It would work only on v2-primary installs**, which are still opt-in.

| Area | Change |
| --- | --- |
| Startup and `inbox` | `liveAccountSpec` in `cmd/v2stack.go` and the ingest worker accept only Google, WhatsApp and Signal |
| `identities` | Add a Facebook ID kind. `internal/v2keys/derive.go` would file a bare Facebook ID as a username and `123@msgr` as an email address |
| Conversations | A one-to-one chat keeps its number when it turns encrypted. A group gets a new one, so the two need linking |
| Supervisor | The connector reconnects by itself, so the adapter reports its state and never starts a competing attempt. If only the encrypted connection fails, unencrypted chats must stay up |
| Freshness | Judge each connection separately, as `smspath.go` does for SMS. Otherwise the busier one hides a dead one |
| Fallbacks to Google | The scheduler's `conversationPlatform`, and `accountBootstrap` and `accountPlatform` in `internal/v2wire/mirror.go`, treat anything unknown as Google Messages. So do the legacy send and reaction APIs |
| Web UI | The platform filter builds itself from the data, and an unknown platform already shows as read-only. Add the name, colour, icon and pairing card |
| MCP tools | Add the platform to `get_status`, `list_conversations`, `search_messages` and `import_messages`, then to the send and reaction tools |
| Photos | v2 reads return only a message's first attachment, so an album would show one photo |
| Backup | `openmessage backup` copies a fixed list of files that includes neither the v2 store nor the connector's database. It must add both |

### Steps

| Step | What it does | Lines |
| --- | --- | --- |
| 1 | Raise the three shared libraries to what the new mautrix-meta release needs. WhatsApp runs on them alone for a week while we write step 2 | Under 100 |
| 2 | Write the local layer, the raw copy and a first decoder, and let the ingest worker accept Messenger. Run the real connector, both connections, against a fake server and the v2 store. Refuse writes and kill the process at each point, and check that nothing is lost. **This decides between the two designs** | 1,050–1,800 |
| 3 | Add the platform to the account setup, identities, freshness and MCP tools, and close the Google fallbacks | 200–400 |
| 4 | Write the sign-in and the live reading of unencrypted chats | 1,100–1,900 |
| 5 | Read encrypted chats, link moved groups, fetch media, and repair gaps from the raw copy | 850–1,700 |
| 6 | Pairing card, status, macOS alert, disconnect and backup | 400–800 |
| | *First sign-in, on the owner's go: a few days, reading only, watched* | |
| 7a | Import Facebook's two exports, and open the ingest worker's import path to Messenger. Needs step 3 and step 2's ingest change, but no connection | 900–1,500 with 7b |
| 7b | Page back through unencrypted chats | |
| 8 | Send text, reactions and media | 900–1,650 |

If 7a ships without a live connection, its chats, people and overlapping messages need merging when one arrives.

No open issue or PR adds Messenger. Several open PRs change the same ingest file, so steps 2, 3 and 7 should start from whatever has merged by then. [#233][om233] and [#234][om234] would open the import path to WhatsApp and Signal. If either has merged, step 7a extends it to Messenger.

## Account risk

Facebook's terms [bar automated access without permission][fb-terms]. Every option except the official exports carries some risk.

- **The usual outcome is a forced log-out or a security check.** mautrix [warns of blocks][mautrix-auth] that last until you pass a captcha, add a phone number or reset the password.
- **Disabled accounts are rarer, but reported.** In mautrix-meta's [main lockout thread][meta44], open since March 2024, two people saw a "disabled" message, and one of them, on Facebook, reported no recovery. An Instagram user reported a ban. With [mautrix's older bridge][fb236], one account was suspended as permanent in 2023, then restored.
- **I found no published rate for ordinary use.** One deployment appears to run [about 28,000 sessions][pr559] (*inferred*; Facebook and Instagram aren't split), so the code is in wide use.
- **A lockout can spread.** Other sites that use Facebook sign-in [get an error][fb-errors] for an account under a security check, until its owner logs in to Facebook and clears it. Facebook also [deactivates a Page][fb-pages] when nobody with access has full control. After Facebook disables an account for breaking its rules, the terms bar opening another without permission.
- **Contacts may see a notice.** People with security alerts on [can see in the chat][fb-alerts] when a contact signs in on a new device. Whether this device triggers it is unknown.

To lower the risk:

- Before signing in, download both Facebook exports, check that the account's recovery options work, and give a second person full control of any Page that matters.
- Use the Mac and network the account already uses, and slow down the connector's first sync.
- Stop at the first security check instead of retrying, as the connector already does. Load its example setting of at least an hour between full reconnects, because the code has no default. One encrypted-connection failure (code 418) ignores that setting, and we should close the gap.

**Where credentials would live.** In the app's data folder, like today's Google, WhatsApp and Signal credentials, with the same owner-only file permissions. The connector keeps cookies, encryption keys and its own message index in one database, which must be separate from `whatsapp-session.db`. Anyone who copies it can use the Messenger account. It wouldn't be in the macOS Keychain, and neither are the current ones.

## Licensing

This is a question for the owner, not legal advice.

- OpenMessage's `LICENSE` is the Unlicense, a public-domain dedication. The binary already includes AGPL-3.0 code (`mautrix-gmessages`) and GPL-3.0 code (`libsignal`). [Issue #157][om157] raised this and is still open.
- mautrix-meta is also AGPL-3.0. It adds no new kind of obligation, but makes the open question harder to leave.
- The AGPL covers a distributed program as a whole, which must come with the licence text and its source. Settling #157 means adding both to the downloads and making the website's licence notice match.
- Running Messenger as a separate program wouldn't settle it, because Google Messages support already puts AGPL code in the main binary.
- mautrix-meta also pulls in `github.com/beeper/poly1305`, which has no licence file. Most of its files carry the Go authors' BSD notice.

Two similar apps, [tuimessenger][tui] and [messenger-mac][msgrmac], put the whole app under the AGPL. The simplest way to settle #157 is to license OpenMessage the same way, as AGPL-3.0-or-later.

## Alternatives

- [`Beirun/messenger-mcp`][beirun] reads encrypted chats from a hidden Chrome window, without sender or time. It opens messenger.com, which Meta [said would close][techcrunch] from April 2026. It doesn't fit.
- [`ishan-parihar/facebook-lyr`][lyr] doesn't read encrypted chats, and notes in its code that Facebook has shut down the sending endpoint it calls. It doesn't fit either.
- [`bottled-fb-messenger`][bottled] and [`bottled-bridge-core`][core] are the closest working example of the recommended design, and include an importer for the encrypted export. Both are AGPL-3.0 and began in October.
- [`rgryta/messenger-sync`][sync] has useful pacing limits.

## Google Chat

Google's Chat API [needs a Google Workspace account][gchat-api], so a personal Gmail account needs an unofficial client here too. Google Chat should come after Messenger, because it reuses the local layer. It needs its own go: this note doesn't rate the risk to a Google account. If the answer on Messenger is no, Google Chat is still possible, but has to include the shared lines.

### Which codebase to build on

Build on [`Deniel9204/mautrix-googlechat`][deniel], in our own fork. All three candidates are AGPL-3.0.

| | `Deniel9204` | mautrix [`megabridge` branch][gchat-mega] | mautrix [Python bridge][gchat-py] |
| --- | --- | --- | --- |
| Last commit | October 2026 | April 2025 | July 2025 |
| Client builds inside OpenMessage | Yes, Go | Yes, Go | No, Python |
| Tests for the client | 6,460 lines | None | None |
| Lists chats | Sends the full request | Leaves out a part, which [returned no chats][gchat119] in the Python bridge (*inferred* here) | Leaves it out unless a limit is set. A fix is open |
| Old messages | Newest topics only | One page of recent changes | Newest topics only |
| To fix first | Can hang while connecting | Logs message text, and can deliver events out of order | Nothing, as we would only read it |

Its client is a Go rewrite of mautrix's Python one, and its formatting and sign-in come partly from `megabridge`, so our fork should credit mautrix as well. It is young: it calls itself pre-alpha, and I found no public report from anyone running it besides its author. [A fork of it][siegs] has more fixes to choose from, one at a time.

### What we would write

1. **Connection fixes.** The client changes cookie names to capitals, so `__Secure-1PSIDTS`, the [sixth cookie that one Gmail user needed in November][gchat115], goes out misspelled. It waits without a limit on a reply that [Google was seen to hold open][courier-hang], and doesn't tell us when cookies change so that we can save them.
2. **Paging for old messages.** All three leave out one field of the request that lists topics. Six other public clients use it to ask for older ones, and one [reports going from 14 to 393 messages][courier-page]. Nobody has shown a complete history.
3. **Catching up after a restart.** The connector skips messages sent while the app was closed (*inferred*).
4. **A better Takeout import.** `openmessage import gchat` drops attachments, reactions and edits, uses the first topic's ID as the chat's ID, and writes only the legacy store. Takeout's message IDs have the same parts as live ones, so the two should match (*inferred*).

Sign-in, connection state, identities, status and screens add about 1,200–2,300 lines. Items 1 to 4 aren't sized.

**Use a separate Google sign-in.** If Chrome, Google Messages and Google Chat shared one session, each would hold its own copy of cookies that change, and one could sign out the others (*inferred*).

### What to offer upstream

Nothing yet, and nothing without the owner's go. mautrix's [contribution rules][contributing] ask for a discussion in the project's Matrix room first, and for a person to test the change and write the issue and PR text. An agent can't do that part.

| Offer | To | Ready when |
| --- | --- | --- |
| The cookie-name fix | `Deniel9204`, after checking whether the fork that already has it will offer it | Any time. A test shows it without a login |
| Paging for old messages, and a limit on the wait | `Deniel9204` | We have run both on a test Gmail account |
| The raw-copy hook, and a fix for dropped edits if we write one | mautrix-meta | Step 2 has passed |

mautrix already has an open [chat-list fix][gchat119] and [sixth-cookie report][gchat115], so those need nothing from us. Ask whether a Go rewrite [is still planned][gchat118] before offering anything to `megabridge`.

## What only a real account can settle

**Messenger**
- Whether facebook.com cookies can set up encrypted chats today. The December fix was tested on two app logins and one messenger.com cookie login.
- What Meta sends after a gap, which decides whether the connector's recovery works.
- Whether the account is in the experiment that hides messages, and whether contacts see a notice.
- How complete the encrypted export is, and how well it matches live messages.

**Google Chat**
- Whether the client connects at all on a personal account, with five cookies or six, and stays connected for a day.
- How far back the older-topics request reaches.

[meta-head]: https://github.com/mautrix/meta/tree/da2e1c8ec0a3e027846fa3663f512cc4efef5539
[pr718]: https://github.com/mautrix/meta/pull/718
[pr589]: https://github.com/mautrix/meta/pull/589
[pr676]: https://github.com/mautrix/meta/pull/676
[pr764]: https://github.com/mautrix/meta/pull/764
[pr775]: https://github.com/mautrix/meta/pull/775
[pr559]: https://github.com/mautrix/meta/pull/559
[meta44]: https://github.com/mautrix/meta/issues/44
[fb236]: https://github.com/mautrix/facebook/issues/236
[platform]: https://developers.facebook.com/docs/messenger-platform/overview
[interop]: https://developers.facebook.com/m/messaging-interoperability/
[new-client]: https://github.com/mautrix/meta/blob/da2e1c8ec0a3e027846fa3663f512cc4efef5539/pkg/messagix/client.go#L79
[prepare]: https://github.com/mautrix/meta/blob/da2e1c8ec0a3e027846fa3663f512cc4efef5539/pkg/messagix/e2ee-client.go#L37
[cookies]: https://github.com/mautrix/meta/blob/da2e1c8ec0a3e027846fa3663f512cc4efef5539/pkg/messagix/cookies/cookies.go#L48
[register]: https://github.com/mautrix/meta/blob/da2e1c8ec0a3e027846fa3663f512cc4efef5539/pkg/messagix/e2ee-register.go#L103
[changelog]: https://github.com/mautrix/meta/blob/da2e1c8ec0a3e027846fa3663f512cc4efef5539/CHANGELOG.md#v2610
[backfill-flag]: https://github.com/mautrix/meta/blob/da2e1c8ec0a3e027846fa3663f512cc4efef5539/pkg/connector/example-config.yaml#L34-L36
[skip]: https://github.com/mautrix/meta/blob/da2e1c8ec0a3e027846fa3663f512cc4efef5539/pkg/messagix/securehistory/history.go#L377-L381
[sort-order]: https://github.com/mautrix/meta/blob/da2e1c8ec0a3e027846fa3663f512cc4efef5539/pkg/messagix/securehistory/resign.go#L110-L118
[valerian]: https://github.com/valeriangalliat/messenger-archive
[fb-terms]: https://www.facebook.com/legal/terms
[fb-errors]: https://developers.facebook.com/docs/graph-api/guides/error-handling/
[fb-pages]: https://www.facebook.com/help/184605634921611
[fb-alerts]: https://www.messenger.com/help/1577627185919537
[mautrix-auth]: https://docs.mau.fi/bridges/go/meta/authentication.html
[techcrunch]: https://techcrunch.com/2026/02/19/meta-is-shutting-down-messengers-standalone-website/
[tui]: https://github.com/whyyor/tuimessenger
[msgrmac]: https://github.com/ksiemionek/messenger-mac
[beirun]: https://github.com/Beirun/messenger-mcp
[lyr]: https://github.com/ishan-parihar/facebook-lyr
[bottled]: https://github.com/cloud-in-a-bottle/bottled-fb-messenger
[core]: https://github.com/cloud-in-a-bottle/bottled-bridge-core
[sync]: https://github.com/rgryta/messenger-sync
[gchat-api]: https://developers.google.com/workspace/chat/troubleshoot-chat-apps
[deniel]: https://github.com/Deniel9204/mautrix-googlechat
[siegs]: https://github.com/theSiegs/mautrix-googlechat/tree/hardening
[gchat-mega]: https://github.com/mautrix/googlechat/tree/megabridge
[gchat-py]: https://github.com/mautrix/googlechat
[gchat115]: https://github.com/mautrix/googlechat/issues/115
[gchat118]: https://github.com/mautrix/googlechat/issues/118
[gchat119]: https://github.com/mautrix/googlechat/pull/119
[courier-hang]: https://github.com/VitruvianSoftware/vitruvian-core/pull/4319
[courier-page]: https://github.com/VitruvianSoftware/vitruvian-core/pull/5136
[contributing]: https://docs.mau.fi/bridges/general/contributing.html
[om157]: https://github.com/MaxGhenis/openmessage/issues/157
[om233]: https://github.com/MaxGhenis/openmessage/pull/233
[om234]: https://github.com/MaxGhenis/openmessage/pull/234
