// Tests for the optional mail-view Cloudflare Worker (mail-html.js).
//
// Covers requirements 12.4 and 12.5 (task 18.10):
//   - upload           POST /upload stores the HTML under a fresh uuid (200)
//   - read             GET  /mail/<uuid> returns the stored HTML (200)
//   - 404 / 400        unknown/invalid ids and routes
//   - auth             Bearer-token enforcement on /upload (401)
//   - cleanup          scheduled() purges rows older than 7 days
//   - security headers /mail/<uuid> carries the browser-isolation headers
//
// Zero external dependencies: this uses only Node's built-in test runner
// (node:test) and assertions (node:assert). Run it with:
//
//     node --test            (from this directory)
//     npm test               (equivalent, via package.json)
//
// The sibling package.json declares { "type": "module" } so Node loads the
// production worker (mail-html.js, an ES module using `export default`) with
// the same module semantics Cloudflare uses. The Cloudflare runtime bindings
// the worker touches (env.DB, env.TOKEN, ctx.waitUntil) are faked below; the
// web APIs it relies on (Request/Response/URL/Headers/crypto) are provided by
// modern Node's global scope. The worker code itself is NOT modified.

import { describe, it } from 'node:test';
import assert from 'node:assert/strict';
import { webcrypto } from 'node:crypto';

// crypto.randomUUID() is a global in Node >= 20; guard older runtimes without
// touching the worker so the test remains runnable everywhere.
if (!globalThis.crypto) {
    globalThis.crypto = webcrypto;
}

import worker from './mail-html.js';

const SEVEN_DAYS_MS = 7 * 24 * 60 * 60 * 1000;
const ONE_DAY_MS = 24 * 60 * 60 * 1000;
const VALID_TOKEN = 'super-secret-token';
const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

// --- Fake Cloudflare D1 binding -------------------------------------------
//
// Implements the D1 prepared-statement chain the worker uses:
//   prepare(sql).bind(...args).run()          -> INSERT / DELETE
//   prepare(sql).bind(...args).first('data')  -> single COLUMN VALUE or null
// Every executed statement is recorded (sql, args, method) so tests can assert
// which queries ran and with what parameters.
class FakeD1 {
    constructor() {
        this.rows = new Map(); // id -> { id, data, createTime }
        this.calls = []; // recorded executed statements
        this.failWith = null; // set to an Error to simulate a D1 failure
    }

    seed(id, data, createTime) {
        this.rows.set(id, { id, data, createTime });
        return this;
    }

    prepare(sql) {
        return new FakeStatement(this, sql);
    }

    inserts() {
        return this.calls.filter((c) => /^\s*INSERT/i.test(c.sql));
    }

    selects() {
        return this.calls.filter((c) => /^\s*SELECT/i.test(c.sql));
    }

    deletes() {
        return this.calls.filter((c) => /^\s*DELETE/i.test(c.sql));
    }
}

class FakeStatement {
    constructor(db, sql) {
        this.db = db;
        this.sql = sql;
        this.args = [];
    }

    bind(...args) {
        this.args = args;
        return this;
    }

    async run() {
        this.db.calls.push({ sql: this.sql, args: this.args, method: 'run' });
        if (this.db.failWith) {
            throw this.db.failWith;
        }
        if (/^\s*INSERT/i.test(this.sql)) {
            const [id, data, createTime] = this.args;
            this.db.rows.set(id, { id, data, createTime });
            return { success: true, meta: { changes: 1 } };
        }
        if (/^\s*DELETE/i.test(this.sql)) {
            const [cutoff] = this.args;
            let changes = 0;
            for (const [id, row] of [...this.db.rows]) {
                if (row.createTime < cutoff) {
                    this.db.rows.delete(id);
                    changes += 1;
                }
            }
            return { success: true, meta: { changes } };
        }
        return { success: true, meta: { changes: 0 } };
    }

    async first(column) {
        this.db.calls.push({ sql: this.sql, args: this.args, method: 'first', column });
        if (this.db.failWith) {
            throw this.db.failWith;
        }
        const [id] = this.args;
        const row = this.db.rows.get(id);
        if (!row) {
            return null; // D1 .first() returns null when no row matches
        }
        // .first(col) returns the single column value, not a row object.
        return column === undefined ? { ...row } : row[column] ?? null;
    }
}

// --- Fake execution context (ctx.waitUntil) -------------------------------
function makeCtx() {
    const pending = [];
    return {
        waitUntil(promise) {
            pending.push(Promise.resolve(promise));
        },
        settle() {
            return Promise.all(pending);
        },
    };
}

// Build a Request against an arbitrary absolute origin (the worker only reads
// the pathname + method + headers + body).
function req(path, init) {
    return new Request(`https://worker.example${path}`, init);
}

function bearer(token) {
    return { Authorization: `Bearer ${token}` };
}

describe('上传 (upload)', () => {
    it('stores the body under a fresh uuid and returns { uuid, success: true }', async () => {
        const db = new FakeD1();
        const env = { DB: db, TOKEN: VALID_TOKEN };
        const html = '<html><body><h1>hello</h1></body></html>';

        const res = await worker.fetch(
            req('/upload', { method: 'POST', headers: bearer(VALID_TOKEN), body: html }),
            env,
            makeCtx(),
        );

        assert.equal(res.status, 200);
        assert.match(res.headers.get('Content-Type'), /^application\/json/);

        const body = await res.json();
        assert.equal(body.success, true);
        assert.match(body.uuid, UUID_RE);

        // Exactly one INSERT, carrying id/data/createTime.
        const inserts = db.inserts();
        assert.equal(inserts.length, 1);
        assert.match(inserts[0].sql, /INSERT INTO mail_data \(id, data, createTime\)/i);
        const [id, data, createTime] = inserts[0].args;
        assert.equal(id, body.uuid);
        assert.equal(data, html);
        assert.equal(typeof createTime, 'number');

        // Row is retrievable from the store under the returned uuid.
        const row = db.rows.get(body.uuid);
        assert.ok(row, 'row persisted');
        assert.equal(row.data, html);
    });

    it('round-trips: an uploaded document is then readable at /mail/<uuid>', async () => {
        const db = new FakeD1();
        const env = { DB: db, TOKEN: VALID_TOKEN };
        const html = '<p>round trip</p>';

        const up = await worker.fetch(
            req('/upload', { method: 'POST', headers: bearer(VALID_TOKEN), body: html }),
            env,
            makeCtx(),
        );
        const { uuid } = await up.json();

        const view = await worker.fetch(req(`/mail/${uuid}`), env, makeCtx());
        assert.equal(view.status, 200);
        assert.equal(await view.text(), html);
    });
});

describe('读取 (read)', () => {
    it('returns the stored HTML with status 200 for a known uuid', async () => {
        const uuid = crypto.randomUUID();
        const html = '<html>stored</html>';
        const db = new FakeD1().seed(uuid, html, Date.now());

        const res = await worker.fetch(req(`/mail/${uuid}`), { DB: db, TOKEN: VALID_TOKEN }, makeCtx());

        assert.equal(res.status, 200);
        assert.equal(await res.text(), html);
        // It consulted D1 exactly once with the bound uuid.
        const selects = db.selects();
        assert.equal(selects.length, 1);
        assert.deepEqual(selects[0].args, [uuid]);
    });

    it('serves an empty stored document as a 200 hit (not a 404)', async () => {
        const uuid = crypto.randomUUID();
        const db = new FakeD1().seed(uuid, '', Date.now());

        const res = await worker.fetch(req(`/mail/${uuid}`), { DB: db, TOKEN: VALID_TOKEN }, makeCtx());

        assert.equal(res.status, 200);
        assert.equal(await res.text(), '');
    });
});

describe('404 / 400', () => {
    it('returns 404 for an unknown-but-valid uuid (after querying D1)', async () => {
        const db = new FakeD1();
        const res = await worker.fetch(
            req(`/mail/${crypto.randomUUID()}`),
            { DB: db, TOKEN: VALID_TOKEN },
            makeCtx(),
        );
        assert.equal(res.status, 404);
        assert.equal(db.selects().length, 1); // a valid shape IS looked up
    });

    it('returns 404 for a non-uuid id WITHOUT hitting D1', async () => {
        const db = new FakeD1();
        const res = await worker.fetch(req('/mail/not-a-uuid'), { DB: db, TOKEN: VALID_TOKEN }, makeCtx());
        assert.equal(res.status, 404);
        assert.equal(db.calls.length, 0); // rejected before any DB round-trip
    });

    it('returns 400 when the /mail/ id segment is missing', async () => {
        const db = new FakeD1();
        const res = await worker.fetch(req('/mail/'), { DB: db, TOKEN: VALID_TOKEN }, makeCtx());
        assert.equal(res.status, 400);
        assert.equal(db.calls.length, 0);
    });

    it('returns 404 for unknown paths and mismatched methods', async () => {
        const env = { DB: new FakeD1(), TOKEN: VALID_TOKEN };
        const cases = [
            req('/', { method: 'GET' }),
            req('/nope', { method: 'GET' }),
            req('/upload', { method: 'GET' }), // /upload requires POST
            req(`/mail/${crypto.randomUUID()}`, { method: 'POST' }), // /mail requires GET
        ];
        for (const r of cases) {
            const res = await worker.fetch(r, env, makeCtx());
            assert.equal(res.status, 404, `${r.method} ${new URL(r.url).pathname}`);
        }
        // None of the 404 routes above touch D1.
        assert.equal(env.DB.calls.length, 0);
    });
});

describe('鉴权 (auth)', () => {
    it('rejects a missing Authorization header with 401 and no insert', async () => {
        const db = new FakeD1();
        const res = await worker.fetch(
            req('/upload', { method: 'POST', body: '<html>x</html>' }),
            { DB: db, TOKEN: VALID_TOKEN },
            makeCtx(),
        );
        assert.equal(res.status, 401);
        assert.equal(db.inserts().length, 0);
    });

    it('rejects malformed Authorization headers with 401 and no insert', async () => {
        const db = new FakeD1();
        for (const header of ['Token abc', 'Bearer', 'Bearer ', 'Basic Zm9vOmJhcg==']) {
            const res = await worker.fetch(
                req('/upload', { method: 'POST', headers: { Authorization: header }, body: 'x' }),
                { DB: db, TOKEN: VALID_TOKEN },
                makeCtx(),
            );
            assert.equal(res.status, 401, `header: ${JSON.stringify(header)}`);
        }
        assert.equal(db.inserts().length, 0);
    });

    it('rejects a wrong token with 401 and no insert', async () => {
        const db = new FakeD1();
        const res = await worker.fetch(
            req('/upload', { method: 'POST', headers: bearer('the-wrong-token'), body: 'x' }),
            { DB: db, TOKEN: VALID_TOKEN },
            makeCtx(),
        );
        assert.equal(res.status, 401);
        assert.equal(db.inserts().length, 0);
    });

    it('rejects uploads when env.TOKEN is unset, even with a bearer token', async () => {
        const db = new FakeD1();
        const res = await worker.fetch(
            req('/upload', { method: 'POST', headers: bearer(VALID_TOKEN), body: 'x' }),
            { DB: db /* no TOKEN configured */ },
            makeCtx(),
        );
        assert.equal(res.status, 401);
        assert.equal(db.inserts().length, 0);
    });
});

describe('清理 (cleanup)', () => {
    it('deletes rows older than 7 days using a (now - 7d) cutoff when DELETE_MAIL_DAYS is unset', async () => {
        const db = new FakeD1();
        const now = Date.now();
        const oldId = crypto.randomUUID();
        const freshId = crypto.randomUUID();
        db.seed(oldId, '<old/>', now - 8 * ONE_DAY_MS); // expired (8 days old)
        db.seed(freshId, '<fresh/>', now - 1 * ONE_DAY_MS); // kept (1 day old)

        const env = { DB: db, TOKEN: VALID_TOKEN }; // no DELETE_MAIL_DAYS configured
        const ctx = makeCtx();

        const before = Date.now();
        await worker.scheduled({ scheduledTime: before, cron: '0 0 * * *' }, env, ctx);
        await ctx.settle(); // the delete runs inside ctx.waitUntil()
        const after = Date.now();

        // A single DELETE keyed on createTime, with a cutoff ~ now - 7 days.
        const deletes = db.deletes();
        assert.equal(deletes.length, 1);
        assert.match(deletes[0].sql, /DELETE FROM mail_data WHERE createTime < /i);
        const [cutoff] = deletes[0].args;
        assert.ok(
            cutoff >= before - SEVEN_DAYS_MS && cutoff <= after - SEVEN_DAYS_MS,
            `cutoff ${cutoff} not within [${before - SEVEN_DAYS_MS}, ${after - SEVEN_DAYS_MS}]`,
        );

        // Effect: the expired row is gone, the fresh row remains.
        assert.equal(db.rows.has(oldId), false);
        assert.equal(db.rows.has(freshId), true);
    });

    it('honors env.DELETE_MAIL_DAYS when set to a custom retention window', async () => {
        const db = new FakeD1();
        const now = Date.now();
        const THIRTY_DAYS_MS = 30 * ONE_DAY_MS;
        const oldId = crypto.randomUUID();
        const freshId = crypto.randomUUID();
        db.seed(oldId, '<old/>', now - 31 * ONE_DAY_MS); // expired under a 30d policy
        db.seed(freshId, '<fresh/>', now - 8 * ONE_DAY_MS); // kept (would be expired under the 7d default)

        // Worker env vars/secrets arrive as strings.
        const env = { DB: db, TOKEN: VALID_TOKEN, DELETE_MAIL_DAYS: '30' };
        const ctx = makeCtx();

        const before = Date.now();
        await worker.scheduled({ scheduledTime: before, cron: '0 0 * * *' }, env, ctx);
        await ctx.settle();
        const after = Date.now();

        const deletes = db.deletes();
        assert.equal(deletes.length, 1);
        const [cutoff] = deletes[0].args;
        assert.ok(
            cutoff >= before - THIRTY_DAYS_MS && cutoff <= after - THIRTY_DAYS_MS,
            `cutoff ${cutoff} not within [${before - THIRTY_DAYS_MS}, ${after - THIRTY_DAYS_MS}]`,
        );

        assert.equal(db.rows.has(oldId), false);
        assert.equal(db.rows.has(freshId), true);
    });

    it('falls back to the 7-day default when DELETE_MAIL_DAYS is invalid (non-numeric, zero, or negative)', async () => {
        for (const badValue of ['not-a-number', '0', '-5', '']) {
            const db = new FakeD1();
            const now = Date.now();
            const oldId = crypto.randomUUID();
            db.seed(oldId, '<old/>', now - 8 * ONE_DAY_MS); // expired under the 7d default

            const env = { DB: db, TOKEN: VALID_TOKEN, DELETE_MAIL_DAYS: badValue };
            const ctx = makeCtx();

            const before = Date.now();
            await worker.scheduled({ scheduledTime: before, cron: '0 0 * * *' }, env, ctx);
            await ctx.settle();
            const after = Date.now();

            const [cutoff] = db.deletes()[0].args;
            assert.ok(
                cutoff >= before - SEVEN_DAYS_MS && cutoff <= after - SEVEN_DAYS_MS,
                `DELETE_MAIL_DAYS=${JSON.stringify(badValue)}: cutoff ${cutoff} not within 7d default window`,
            );
            assert.equal(db.rows.has(oldId), false, `DELETE_MAIL_DAYS=${JSON.stringify(badValue)}: row should be purged under 7d default`);
        }
    });
});

describe('安全头 (security headers)', () => {
    it('serves /mail/<uuid> HTML with browser-isolation headers', async () => {
        const uuid = crypto.randomUUID();
        const db = new FakeD1().seed(uuid, '<html>x</html>', Date.now());

        const res = await worker.fetch(req(`/mail/${uuid}`), { DB: db, TOKEN: VALID_TOKEN }, makeCtx());
        assert.equal(res.status, 200);

        // CSP present and sandboxed. Scripts and forms stay blocked, but
        // ordinary link clicks must still work (regression test for the "link
        // clicks do nothing" bug caused by a sandbox with zero allow-* tokens,
        // which per spec blocks ALL navigation out of the page).
        const csp = res.headers.get('Content-Security-Policy');
        assert.ok(csp, 'Content-Security-Policy header present');
        assert.match(csp, /\bsandbox\b/);
        assert.doesNotMatch(csp, /allow-scripts/);
        assert.doesNotMatch(csp, /allow-forms/);
        assert.match(csp, /\ballow-top-navigation-by-user-activation\b/);
        assert.match(csp, /\ballow-popups\b/);

        assert.equal(res.headers.get('X-Content-Type-Options'), 'nosniff');
        assert.equal(res.headers.get('Referrer-Policy'), 'no-referrer');
        assert.match(res.headers.get('Content-Type'), /^text\/html/);
    });
});

describe('server errors (D1 failures) -> 500', () => {
    it('returns 500 when the insert throws', async () => {
        const db = new FakeD1();
        db.failWith = new Error('d1 unavailable');
        const res = await worker.fetch(
            req('/upload', { method: 'POST', headers: bearer(VALID_TOKEN), body: 'x' }),
            { DB: db, TOKEN: VALID_TOKEN },
            makeCtx(),
        );
        assert.equal(res.status, 500);
        assert.equal((await res.json()).success, false);
    });

    it('returns 500 when the read throws', async () => {
        const uuid = crypto.randomUUID();
        const db = new FakeD1().seed(uuid, 'x', Date.now());
        db.failWith = new Error('d1 unavailable');
        const res = await worker.fetch(req(`/mail/${uuid}`), { DB: db, TOKEN: VALID_TOKEN }, makeCtx());
        assert.equal(res.status, 500);
    });
});
