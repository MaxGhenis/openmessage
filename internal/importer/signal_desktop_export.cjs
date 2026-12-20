const fs = require('node:fs');
const { isDeepStrictEqual } = require('node:util');
const vm = require('node:vm');
const assert = require('node:assert');

function loadAddon(addonPath) {
  return require(addonPath);
}

class Statement {
  #needsTranslation;
  #cache;
  #createRow;
  #translateParams;
  #native;

  constructor(addon, db, query, { persistent, pluck, bigint } = {}) {
    this.#needsTranslation = persistent === true && !pluck;
    const paramNames = [];
    this.#native = addon.statementNew(
      db,
      query,
      persistent === true,
      pluck === true,
      bigint === true,
      paramNames
    );
    const isArrayParams = paramNames.every((name) => name === null);
    const isObjectParams =
      !isArrayParams && paramNames.every((name) => typeof name === 'string');
    if (!isArrayParams && !isObjectParams) {
      throw new TypeError('Cannot mix named and anonymous params in query');
    }
    if (isArrayParams) {
      this.#translateParams = (params) => {
        if (!Array.isArray(params)) {
          throw new TypeError('Query requires an array of anonymous params');
        }
        return params;
      };
    } else {
      this.#translateParams = vm.runInThisContext(`
        (function translateParams(params) {
          if (Array.isArray(params)) {
            throw new TypeError('Query requires an object of named params');
          }
          return [
            ${paramNames
              .map((name) => `params[${JSON.stringify(name)}]`)
              .join(',\n')}
          ];
        })
      `);
    }
  }

  #updateCache(result) {
    if (this.#cache === result) {
      assert(this.#createRow !== void 0);
      return this.#createRow;
    }
    const half = result.length >>> 1;
    const lines = [];
    for (let i = 0; i < half; i += 1) {
      lines.push(`${JSON.stringify(result[i])}: value[${half} + ${i}],`);
    }
    this.#cache = result;
    const createRow = vm.runInThisContext(`(function createRow(value) {
      return {
        ${lines.join('\n')}
      };
    })`);
    this.#createRow = createRow;
    return createRow;
  }

  #checkParams(params) {
    if (params === void 0) {
      return void 0;
    }
    if (typeof params !== 'object' || params === null) {
      throw new TypeError('Params must be either object or array');
    }
    return this.#translateParams(params);
  }

  get(params) {
    const result = this.#addon.statementStep(
      this.#native,
      this.#checkParams(params),
      this.#cache,
      true
    );
    if (result === void 0) {
      return void 0;
    }
    if (!this.#needsTranslation) {
      return result;
    }
    return this.#updateCache(result)(result);
  }

  all(params) {
    const result = [];
    let singleUseParams = this.#checkParams(params);
    while (true) {
      const row = this.#addon.statementStep(
        this.#native,
        singleUseParams,
        this.#cache,
        false
      );
      singleUseParams = null;
      if (row === void 0) {
        break;
      }
      if (!this.#needsTranslation) {
        result.push(row);
        continue;
      }
      result.push(this.#updateCache(row)(row));
    }
    return result;
  }

  get #addon() {
    return global.__signalSqlAddon;
  }
}

class Database {
  #native;
  #addon;

  constructor(addon, path) {
    this.#addon = addon;
    this.#native = addon.databaseOpen(path);
  }

  pragma(source, { simple } = {}) {
    const stmt = new Statement(this.#addon, this.#native, `PRAGMA ${source}`, {
      persistent: true,
      pluck: simple === true,
    });
    return simple ? stmt.get() : stmt.all();
  }

  prepare(query, options = {}) {
    return new Statement(this.#addon, this.#native, query, {
      persistent: true,
      ...options,
    });
  }

  initTokenizer() {
    this.#addon.databaseInitTokenizer(this.#native);
  }

  close() {
    this.#addon.databaseClose(this.#native);
  }
}

// Signal's addon always opens read/write with CREATE. On Linux, where
// Signal Desktop is usually closed during an import, only give it a copy in
// the helper's private directory. SQLite rebuilds -shm from the WAL. macOS
// reads the running app's database in place every poll, as before.
function snapshot(source) {
  // Resolve symlinks first via realpath(3) so relative links with ".." after a
  // symlinked directory match SQLite's Unix VFS when locating -wal/-journal.
  const realSource = fs.realpathSync.native(source);
  const destination = __filename + '.sqlite';
  const suffixes = ['', '-wal', '-journal'];
  function state(suffix) {
    const file = fs.statSync(realSource + suffix, { bigint: true, throwIfNoEntry: suffix === '' });
    if (!file) return null;
    if (!file.isFile()) throw new Error('Expected a regular Signal database file');
    return [file.dev, file.ino, file.size, file.mtimeNs, file.ctimeNs];
  }

  const before = suffixes.map(state);
  const flags = fs.constants.COPYFILE_EXCL | fs.constants.COPYFILE_FICLONE;
  suffixes.forEach((suffix, i) => {
    if (before[i]) fs.copyFileSync(realSource + suffix, destination + suffix, flags);
  });
  if (!isDeepStrictEqual(before, suffixes.map(state))) {
    throw new Error('Signal Desktop database changed during copy. Retry with Signal Desktop closed.');
  }
  return destination;
}

function main() {
  const [dbPath, addonPath, sinceArg] = process.argv.slice(2);
  if (!dbPath || !addonPath) {
    throw new Error('usage: signal_desktop_export.cjs <db-path> <addon-path> [since-ms] < sql-key');
  }
  const sqlKey = fs.readFileSync(0, 'utf8').trim();
  if (!/^[0-9a-f]+$/i.test(sqlKey)) {
    throw new Error("Signal Desktop's database key is missing or is not hex");
  }
  const addon = loadAddon(addonPath);
  global.__signalSqlAddon = addon;

  const sinceMS = Number.parseInt(sinceArg || '0', 10) || 0;
  const source = process.env.OPENMESSAGE_SIGNAL_DB_SNAPSHOT === '1' ? snapshot(dbPath) : dbPath;
  const db = new Database(addon, source);
  try {
    db.pragma(`key = "x'${sqlKey}'"`);
    db.pragma('query_only = ON');
    db.initTokenizer();

    const conversations = db.prepare(`
      SELECT
        c.id AS id,
        c.type AS type,
        COALESCE(c.name, '') AS name,
        COALESCE(c.profileName, '') AS profile_name,
        COALESCE(c.profileFamilyName, '') AS profile_family_name,
        COALESCE(c.profileFullName, '') AS profile_full_name,
        COALESCE(c.e164, '') AS e164,
        COALESCE(c.serviceId, '') AS service_id,
        COALESCE(c.groupId, '') AS group_id,
        COALESCE(c.members, '') AS members,
        CASE WHEN typeof(c.active_at) IN ('integer','real') THEN CAST(c.active_at AS INTEGER) ELSE 0 END AS active_at
      FROM conversations c
      WHERE c.type IN ('private', 'group')
      ORDER BY c.active_at DESC, c.id ASC
    `).all();

    const messageColumns = new Set(db.prepare('PRAGMA table_info(messages)').all().map((col) => col.name));
    const hasServerTimestamp = messageColumns.has('serverTimestamp');
    const serverTimestampExpr = hasServerTimestamp
      ? "CASE WHEN typeof(m.serverTimestamp) IN ('integer','real') THEN CAST(m.serverTimestamp AS INTEGER) ELSE 0 END"
      : '0';

    // Desktop encrypts newer attachments on disk and keeps the key in localKey.
    const attachmentColumns = new Set(db.pragma('table_info(message_attachments)').map((col) => col.name));
    const encryptedExpr = attachmentColumns.has('localKey') ? 'COALESCE(length(ma.localKey), 0) > 0' : '0';

    const messagesSQL = `
      SELECT
        m.id AS id,
        m.conversationId AS conversation_id,
        m.type AS type,
        COALESCE(m.body, '') AS body,
        CASE WHEN typeof(m.sent_at) IN ('integer','real') THEN CAST(m.sent_at AS INTEGER) ELSE 0 END AS sent_at,
        CASE WHEN typeof(m.received_at) IN ('integer','real') THEN CAST(m.received_at AS INTEGER) ELSE 0 END AS received_at,
        ${serverTimestampExpr} AS server_timestamp,
        -- Signal declares this column STRING, so SQLite keeps '+15551234567' as a number.
        CASE WHEN typeof(m.source) = 'integer' THEN '+' || m.source ELSE COALESCE(m.source, '') END AS source,
        COALESCE(m.sourceServiceId, '') AS source_service_id,
        -- An edit changes the text but not this column, so it says nothing after one.
        m.mentionsMe IS 1 AND CASE WHEN json_valid(m.json) THEN json_extract(m.json, '$.editMessageTimestamp') END IS NULL AS mentions_me,
        CASE WHEN json_valid(m.json) AND typeof(json_extract(m.json, '$.editMessageTimestamp')) IN ('integer','real') AND CAST(json_extract(m.json, '$.editMessageTimestamp') AS INTEGER) > 0 THEN CAST(json_extract(m.json, '$.editMessageTimestamp') AS INTEGER) ELSE 0 END AS desktop_edit_ts,
        CAST(COALESCE(CASE WHEN json_valid(m.json) THEN json_extract(m.json, '$.quote') END, '') AS TEXT) AS quote_json,
        CAST(COALESCE(CASE WHEN json_valid(m.json) THEN json_extract(m.json, '$.reactions') END, '') AS TEXT) AS reactions_json,
        COALESCE(a.contentType, '') AS content_type,
        COALESCE(a.path, '') AS attachment_path,
        COALESCE(a.fileName, '') AS file_name,
        COALESCE(a.caption, '') AS caption,
        COALESCE(a.encrypted, 0) AS attachment_encrypted
      FROM messages m
      LEFT JOIN (
        SELECT
          ma.messageId,
          ma.contentType,
          ma.path,
          ma.fileName,
          ma.caption,
          ${encryptedExpr} AS encrypted
        FROM message_attachments ma
        JOIN (
          SELECT messageId, MIN(rowid) AS first_rowid
          FROM message_attachments
          GROUP BY messageId
        ) first
          ON first.messageId = ma.messageId
         AND first.first_rowid = ma.rowid
      ) a ON a.messageId = m.id
      WHERE (
        m.type IN ('incoming', 'outgoing')
        -- Some Signal Desktop message rows end up with non-standard type
        -- values ('text', 'story-reply', or empty) even though they carry a
        -- real user-typed body. Missing these loses messages silently.
        -- Fall back to "has a body or attachment" for any row that isn't
        -- explicitly a known system/notification type.
        OR (
          m.type NOT IN (
            'keychange', 'verified-change', 'group-v1-migration',
            'group-v2-change', 'profile-change', 'timer-notification',
            'delivery-issue', 'universal-timer-notification',
            'change-number-notification', 'contact-removed-notification',
            'conversation-merge', 'title-transition-notification',
            'phone-number-discovery', 'message-request-response-event',
            'session-switchover', 'chat-session-refreshed'
          )
          AND (
            COALESCE(m.body, '') <> ''
            OR EXISTS (SELECT 1 FROM message_attachments ma2 WHERE ma2.messageId = m.id)
          )
        )
      )
    `;

    const effectiveTS =
      "(CASE WHEN typeof(m.sent_at) IN ('integer','real') AND CAST(m.sent_at AS INTEGER) > 0 THEN CAST(m.sent_at AS INTEGER) WHEN typeof(m.received_at) IN ('integer','real') THEN CAST(m.received_at AS INTEGER) ELSE 0 END)";
    const editTS =
      "(CASE WHEN json_valid(m.json) AND typeof(json_extract(m.json, '$.editMessageTimestamp')) IN ('integer','real') THEN CAST(json_extract(m.json, '$.editMessageTimestamp') AS INTEGER) ELSE 0 END)";

    // Two rows can be one message to OpenMessage, and the last one written wins.
    // The latest edit comes last, so a full scan ends with the same text as an
    // incremental one that exports only the edited row.
    const importOrder = `${effectiveTS} ASC, ${editTS} ASC, m.id ASC`;

    const messages = sinceMS > 0
      ? db.prepare(
          messagesSQL +
            `
              AND (${effectiveTS} >= ? OR ${editTS} >= ?)
              ORDER BY ${importOrder}
            `
        ).all([sinceMS, sinceMS])
      : db.prepare(
          messagesSQL +
            `
              ORDER BY ${importOrder}
            `
        ).all();

    const maxServerTSRow = hasServerTimestamp
      ? db.prepare(`
          SELECT COALESCE(MAX(CASE WHEN typeof(serverTimestamp) IN ('integer','real') THEN CAST(serverTimestamp AS INTEGER) ELSE 0 END), 0) AS max_server_timestamp
          FROM messages
        `).get()
      : null;
    const max_server_timestamp = maxServerTSRow ? maxServerTSRow.max_server_timestamp : 0;

    return { conversations, messages, max_server_timestamp };
  } finally {
    db.close();
  }
}

const archive = main();
process.stdout.write(JSON.stringify(archive));
