// Cloudflare Worker: optional browser view of forwarded HTML mail.
//
// Ported and CORRECTED from tg_forsaken_mail_go/cloudflare_worker_script/mail-html.js.
// It backs the optional "view in browser" feature (requirements 12.1-12.5):
// the bot uploads a mail's raw HTML here (POST /upload) and links the stored
// document as "<upload_url>/mail/<uuid>" (GET /mail/<uuid>). A scheduled trigger
// purges documents older than 7 days.
//
// D1 schema (create once, out of band):
//   CREATE TABLE mail_data (id TEXT PRIMARY KEY, data TEXT, createTime INTEGER);
//
// Two bugs from the reference are fixed here (requirement 12.4):
//
//  1. Authentication. The reference authenticated /upload with a "?token=..."
//     query parameter compared to env.TOKEN. Tokens in URLs leak into access
//     logs, referrers and history. This version reads the "Authorization"
//     request header and expects "Bearer <env.TOKEN>", matching the corrected
//     uploader in internal/upload (task 12). Mismatch -> 401.
//
//  2. D1 single-row read. The reference called .first('data') (which returns a
//     single COLUMN VALUE, i.e. a string, or null) but then treated the result
//     as a row set: it checked `result.length === 0` and read `result[0].data`.
//     `.first('data')` never returns an array, so `.length` is undefined and
//     `result[0]` is wrong -- a hit would throw and a miss would not 404 cleanly.
//     The fix binds the uuid, awaits `.first('data')`, and treats a `null`
//     return as not-found (404); otherwise the string IS the HTML.
//
// Bounded input handling (requirement 12.4): a missing /mail path segment is a
// 400 (client must supply an id); a segment that cannot be a stored id (not a
// UUID) is treated as not-found (404) without a pointless DB round-trip.

// Security headers for the /mail/<uuid> HTML response (requirement 12.5).
//
// Chosen CSP: `sandbox; default-src 'none'; img-src * data:; style-src 'unsafe-inline'`
//   - sandbox                : loads the mail as a unique, opaque origin with an
//                              iframe-style sandbox. With NO allow-* tokens it
//                              blocks script execution AND form submission
//                              (no allow-scripts, no allow-forms), plus popups,
//                              top-navigation, same-origin access, etc.
//   - default-src 'none'     : deny every resource type unless re-allowed below
//                              (defense in depth: also blocks scripts, frames,
//                              connections, fonts, media, external stylesheets).
//   - img-src * data:        : allow images from any host and inline data: URIs,
//                              so mail imagery still renders.
//   - style-src 'unsafe-inline': allow inline styles only, so mail formatting
//                              renders (no external stylesheets, no scripts).
// Net effect: untrusted mail HTML renders with images and inline styling but
// can neither run JavaScript nor submit forms.
const MAIL_VIEW_HEADERS = {
    'Content-Type': 'text/html; charset=utf-8',
    'Content-Security-Policy': "sandbox; default-src 'none'; img-src * data:; style-src 'unsafe-inline'",
    'X-Content-Type-Options': 'nosniff',
    'Referrer-Policy': 'no-referrer',
};

// UUID validation (any RFC 4122 variant, case-insensitive). crypto.randomUUID()
// emits v4 values; a lenient hex/dash shape keeps this future-proof while still
// rejecting obvious garbage before it reaches D1.
const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

export default {
    async scheduled(event, env, ctx) {
        ctx.waitUntil(handleScheduled(event, env));
    },

    async fetch(request, env, ctx) {
        const { pathname } = new URL(request.url);

        if (pathname === '/upload' && request.method === 'POST') {
            return handleUpload(request, env);
        }

        if (pathname.startsWith('/mail/') && request.method === 'GET') {
            // "/mail/<uuid>" -> ['', 'mail', '<uuid>']; any trailing path is ignored.
            const uuid = pathname.split('/')[2];
            return handleMailView(uuid, env);
        }

        return jsonResponse({ success: false, message: 'Not Found' }, 404);
    },
};

// handleUpload stores the posted HTML body under a fresh UUID after verifying
// the Bearer token. On success it returns { uuid, success: true }.
async function handleUpload(request, env) {
    const presented = extractBearerToken(request);
    const expected = env.TOKEN; // configured Worker secret

    // Reject when the header is missing/malformed, when it does not match, or
    // when the Worker has no token configured (never run as an open endpoint).
    if (!expected || presented !== expected) {
        return jsonResponse({ success: false, message: 'Unauthorized' }, 401);
    }

    const body = await request.text();
    const uuid = crypto.randomUUID();
    const createTime = Date.now();

    try {
        await env.DB
            .prepare('INSERT INTO mail_data (id, data, createTime) VALUES (?1, ?2, ?3)')
            .bind(uuid, body, createTime)
            .run();

        return jsonResponse({ uuid, success: true }, 200);
    } catch (error) {
        return jsonResponse({ success: false, message: error.message }, 500);
    }
}

// handleMailView returns the stored HTML for a uuid with browser-isolation
// headers, or a JSON error for missing/invalid/not-found ids.
async function handleMailView(uuid, env) {
    if (!uuid) {
        // Missing path segment: the client must supply an id.
        return jsonResponse({ success: false, message: 'UUID is required' }, 400);
    }
    if (!UUID_RE.test(uuid)) {
        // Cannot be a stored id -> not-found, without querying D1.
        return jsonResponse({ success: false, message: 'Mail not found' }, 404);
    }

    try {
        // first('data') returns the single column value (a string) or null when
        // no row matches -- it is NOT a row set, so `.length` / `[0]` are wrong.
        const data = await env.DB
            .prepare('SELECT data FROM mail_data WHERE id = ?')
            .bind(uuid)
            .first('data');

        if (data == null) {
            // No row for this id (== catches both null and undefined; an empty
            // stored document is still a valid, servable hit).
            return jsonResponse({ success: false, message: 'Mail not found' }, 404);
        }

        return new Response(data, { status: 200, headers: MAIL_VIEW_HEADERS });
    } catch (error) {
        return jsonResponse({ success: false, message: error.message }, 500);
    }
}

// handleScheduled purges documents older than 7 days (requirement 12.4).
async function handleScheduled(event, env) {
    try {
        const cutoff = Date.now() - 7 * 24 * 60 * 60 * 1000;
        await env.DB
            .prepare('DELETE FROM mail_data WHERE createTime < ?1')
            .bind(cutoff)
            .run();

        console.log('delete expire mail successful at', new Date().toISOString());
    } catch (error) {
        console.error('delete expire mail failed:', error);
    }
}

// extractBearerToken returns the token from an "Authorization: Bearer <token>"
// header, or null when the header is absent or not a bearer credential. The
// scheme is matched case-insensitively (RFC 7235); the token is returned verbatim.
function extractBearerToken(request) {
    const header = request.headers.get('Authorization');
    if (!header) {
        return null;
    }
    const match = /^Bearer[ ]+(.+)$/i.exec(header);
    return match ? match[1] : null;
}

// jsonResponse builds a JSON Response with the given status code.
function jsonResponse(obj, status) {
    return new Response(JSON.stringify(obj), {
        status,
        headers: { 'Content-Type': 'application/json' },
    });
}
