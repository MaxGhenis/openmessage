const fs = require('node:fs');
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

  exec(sql) {
    this.#addon.databaseExec(this.#native, sql);
  }

  close() {
    this.#addon.databaseClose(this.#native);
  }
}

function main() {
  const [dbPath, keyArg, addonPath, sinceArg] = process.argv.slice(2);
  if (!dbPath || !keyArg || !addonPath) {
    throw new Error('usage: signal_desktop_export.cjs <db-path> <--key-stdin|sql-key> <addon-path> [since-ms]');
  }
  const sqlKey = keyArg === '--key-stdin' ? fs.readFileSync(0, 'utf8').trim() : keyArg.trim();
  if (!/^[0-9a-fA-F]+$/.test(sqlKey)) {
    throw new Error('missing or invalid SQLCipher hex key');
  }
  if (!fs.statSync(dbPath).isFile()) {
    throw new Error(`Signal Desktop database is not a regular file: ${dbPath}`);
  }
  const addon = loadAddon(addonPath);
  global.__signalSqlAddon = addon;

  const sinceMS = Number.parseInt(sinceArg || '0', 10) || 0;
  const db = new Database(addon, dbPath);
  try {
    db.pragma(`key = "x'${sqlKey}'"`);
    db.pragma('busy_timeout = 2000');
    db.pragma('query_only = ON');
    db.initTokenizer();
    // Use one read transaction across identity, conversation, and message queries so
    // concurrent Signal Desktop commits in WAL mode cannot orphan new messages.
    db.exec('BEGIN');
    try {
      let selfNumber = '';
      let selfServiceId = '';
      const itemsTable = db.prepare(`SELECT 1 AS present FROM sqlite_master WHERE type = 'table' AND name = 'items'`).get();
      if (itemsTable) {
        const itemRows = db.prepare(`
          SELECT id, COALESCE(json_extract(json, '$.value'), '') AS val
          FROM items
          WHERE id IN ('number_id', 'uuid_id')
        `).all();
        for (const row of itemRows) {
          const val = typeof row.val === 'string' ? row.val.trim() : '';
          if (row.id === 'number_id' && val) {
            selfNumber = val;
          } else if (row.id === 'uuid_id' && val) {
            selfServiceId = val;
          }
        }
      }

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
          COALESCE(c.active_at, 0) AS active_at
        FROM conversations c
        WHERE c.type IN ('private', 'group')
        ORDER BY c.active_at DESC, c.id ASC
      `).all();

      const messagesSQL = `
        SELECT
          m.id AS id,
          m.conversationId AS conversation_id,
          m.type AS type,
          COALESCE(m.body, '') AS body,
          COALESCE(m.sent_at, 0) AS sent_at,
          COALESCE(m.received_at, 0) AS received_at,
          COALESCE(m.source, '') AS source,
          COALESCE(m.sourceServiceId, '') AS source_service_id,
          COALESCE(json_extract(m.json, '$.quote'), '') AS quote_json,
          COALESCE(json_extract(m.json, '$.reactions'), '') AS reactions_json,
          COALESCE(a.contentType, '') AS content_type,
          COALESCE(a.path, '') AS attachment_path,
          COALESCE(a.fileName, '') AS file_name,
          COALESCE(a.caption, '') AS caption
        FROM messages m
        LEFT JOIN (
          SELECT
            ma.messageId,
            ma.contentType,
            ma.path,
            ma.fileName,
            ma.caption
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

      const messages = sinceMS > 0
        ? db.prepare(
            messagesSQL +
              `
                AND (CASE WHEN COALESCE(m.sent_at, 0) > 0 THEN m.sent_at ELSE m.received_at END) >= ?
                ORDER BY (CASE WHEN COALESCE(m.sent_at, 0) > 0 THEN m.sent_at ELSE m.received_at END) ASC, m.id ASC
              `
          ).all([sinceMS])
        : db.prepare(
            messagesSQL +
              `
                ORDER BY (CASE WHEN COALESCE(m.sent_at, 0) > 0 THEN m.sent_at ELSE m.received_at END) ASC, m.id ASC
              `
          ).all();

      process.stdout.write(JSON.stringify({
        self_number: selfNumber,
        self_service_id: selfServiceId,
        conversations,
        messages,
      }));
    } finally {
      try {
        db.exec('ROLLBACK');
      } catch (_) {}
    }
  } finally {
    db.close();
  }
}

main();
