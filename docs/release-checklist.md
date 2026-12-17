# OpenMessage Release Checklist

Use this before shipping a TestFlight/App Store build, public website update, or signed macOS release.

Pushing a `v*` tag runs the `Release` workflow, which builds the CLI binaries and
the macOS app and publishes a GitHub Release. A separate job then publishes a
`linux/amd64` and `linux/arm64` image of the pushed commit to
`ghcr.io/maxghenis/openmessage`, tagged with the release tag. There is no `latest`
tag. If the image fails, the release still goes out. A fork publishes to its own
`ghcr.io/<owner>/<repository>`.

- **Only `vX.Y.Z` or `vX.Y.Z-suffix` tags of at most 128 characters get an image,**
  with a suffix of letters, digits and dots, such as `v0.3.0-rc.1`. Another tag,
  such as `v0.3.0+build.1` or `v0.3.0-rc-1`, gets a release, and the image job fails.
- **Don't move a published tag.** If the tag names another commit by the time the
  image job runs, including on a rerun, the job publishes nothing. If you move it
  while the image is building, the old commit's image can still be published.
- **Manual runs never publish an image,** so an old tag can't put an image of a
  server without the control token on the registry.
- **After the first image is published,** make the package public in its settings on
  GitHub, or people can't pull it without signing in.

## 1. Worktree And Privacy Preflight

- Run `git status --short` and confirm every changed file is intentional.
- Confirm private recovery files, chat exports, screenshots, and local databases are not tracked. In particular, `.tmp-openmessage-recover-filtered.sql` must stay untracked and ignored locally.
- Check new screenshots and demo assets for real names, private chats, phone numbers, maps, and account data.
- Confirm app version/build numbers are updated where the release channel requires them.

## 2. Automated Checks

- Run `go test ./internal/web ./internal/client ./internal/db ./internal/app`.
- Run `npm run test:e2e`.
- Run the macOS app from a clean start and confirm the backend stays alive for at least a basic send/receive session.
- If publishing the website, run the site build and verify the production route before promotion.

## 3. Messaging Dogfood Matrix

- Google Messages: pairing, reconnect, SMS send/receive, RCS attribution, image receive, notifications, and read receipts.
- WhatsApp: pairing, reconnect, text send, image plus caption send, reaction send/receive, group leave, group names, and avatar loading.
- Signal: pairing, history/backfill, group names, image receive, reactions, and stale connection recovery.
- Long threads: opening, sending, receiving, older-message scrollback, media hydration, and bottom pin behavior.
- Multi-route contacts: contact list chips, main-pane platform tabs, send target switching, and unread state.

## 4. Diagnostics

- Open Settings and export/copy diagnostics after a clean launch.
- Confirm `/api/diagnostics` includes `schema_version`, `generated_at_iso`, `backend`, `memory`, `capabilities`, platform counts, and bridge status snapshots.
- Attach diagnostics to issues when investigating crashes, backend exits, dropped connections, stale media, or missing notifications.
- Do not paste message bodies, contact exports, or database dumps into public issues.

## 5. Website And Storefront

- Update website copy when launch-quality platform support changes.
- Regenerate screenshots from sanitized demo data only.
- Verify `openmessage.ai` and any deep links return 200 before announcing.
- Confirm the App Store/TestFlight notes match the shipped platform support.

## 6. Release Gate

- No open P1/P2 review findings or known privacy leaks.
- No failing required CI checks.
- Release artifacts and container images are generated from the intended commit/tag.
- Confirm both container platforms can be pulled and the Compose health check passes.
- Rollback path is known before promoting a website deployment or public build.

## 7. Homebrew Cask

Do this after the release workflow has published the release. Get the DMG's hash from GitHub:

```bash
gh release view vX.Y.Z --repo MaxGhenis/openmessage --json assets \
  --jq '.assets[] | select(.name == "OpenMessage.dmg") | .digest | ltrimstr("sha256:")'
```

- In `Casks/openmessage.rb`, set `sha256` to that hash and `version` to the tag without its `v`. If `LSMinimumSystemVersion` in `macos/OpenMessage/Sources/Info.plist` changed, update `depends_on macos:` too. Then open a PR.
- Never replace a published DMG. If the cask pins that version, Homebrew rejects the new bytes and `brew install` fails. Publish a new version instead.
