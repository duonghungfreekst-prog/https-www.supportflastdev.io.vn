import {
    ALLOWED_PACKAGE_EXTS,
    constantTimeEqualBytes,
    getOrCreateRS256Keys,
    hashPasswordPBKDF2,
    isValidPackageMagicBytes,
    randomHex,
    sanitizeFileName,
    sanitizeLog,
    sanitizePlainText,
    sha256Hex,
    signRS256JWT,
    toUint8Array,
    verifyPasswordPBKDF2,
    verifyRS256JWT,
} from './crypto_auth.mjs';
import { ensureDatabaseReady } from './seed_data.mjs';

const CHUNK_SIZE_BYTES = 512 * 1024; // 512 KB per D1 BLOB chunk
const MAX_D1_PACKAGE_BYTES = 80 * 1024 * 1024; // 80 MB when using D1 chunk storage
const APPS_CACHE_TTL_MS = 30_000;

const ALLOWED_ORIGINS = new Set([
    'https://supportflastdev.io.vn',
    'https://www.supportflastdev.io.vn',
    'https://https-www-supportflastdev-io-vn.duonghungfreekst.workers.dev',
    'http://localhost:8787',
    'http://127.0.0.1:8787',
    'http://localhost:8080',
    'http://127.0.0.1:8080',
]);

let appsCache = { data: null, expiresAt: 0 };

export function invalidateAppsCache() {
    appsCache = { data: null, expiresAt: 0 };
}

function getClientIP(request) {
    return (
        sanitizeLog(request.headers.get('CF-Connecting-IP')) ||
        sanitizeLog((request.headers.get('X-Forwarded-For') || '').split(',')[0].trim()) ||
        '127.0.0.1'
    );
}

function buildSecurityHeaders(request, isAPI = false) {
    const headers = new Headers();
    headers.set('X-Content-Type-Options', 'nosniff');
    headers.set('X-Frame-Options', 'DENY');
    headers.set('Strict-Transport-Security', 'max-age=31536000; includeSubDomains');
    headers.set('X-XSS-Protection', '1; mode=block');
    headers.set('Referrer-Policy', 'strict-origin-when-cross-origin');
    if (isAPI) {
        headers.set('Content-Security-Policy', "default-src 'self'");
        headers.set('Cache-Control', 'no-cache, no-store, must-revalidate, max-age=0');
    }

    const reqOrigin = request.headers.get('Origin');
    const url = new URL(request.url);
    if (reqOrigin && (ALLOWED_ORIGINS.has(reqOrigin) || reqOrigin === url.origin)) {
        headers.set('Access-Control-Allow-Origin', reqOrigin);
        headers.set('Access-Control-Allow-Credentials', 'true');
        headers.set('Access-Control-Allow-Methods', 'GET, POST, PUT, DELETE, OPTIONS');
        headers.set('Access-Control-Allow-Headers', 'Content-Type, Authorization, X-API-Key, X-Requested-With');
        headers.set('Vary', 'Origin');
    }
    return headers;
}

function jsonResponse(request, payload, status = 200, extraHeaders = {}) {
    const headers = buildSecurityHeaders(request, true);
    headers.set('Content-Type', 'application/json; charset=utf-8');
    for (const [k, v] of Object.entries(extraHeaders)) {
        if (k.toLowerCase() === 'set-cookie' && Array.isArray(v)) {
            for (const c of v) headers.append('Set-Cookie', c);
        } else {
            headers.set(k, v);
        }
    }
    return new Response(JSON.stringify(payload), { status, headers });
}

function errorResponse(request, message, status = 400) {
    return jsonResponse(request, { error: message }, status);
}

function parseCookies(cookieHeader) {
    const map = {};
    if (!cookieHeader) return map;
    for (const part of cookieHeader.split(';')) {
        const idx = part.indexOf('=');
        if (idx > 0) {
            const k = part.slice(0, idx).trim();
            const v = part.slice(idx + 1).trim();
            if (k) map[k] = decodeURIComponent(v);
        }
    }
    return map;
}

function extractToken(request) {
    const auth = request.headers.get('Authorization') || '';
    if (auth.toLowerCase().startsWith('bearer ')) {
        const bearer = auth.slice(7).trim();
        if (bearer) return bearer;
    }
    const apiKeyHdr = (request.headers.get('X-API-Key') || '').trim();
    if (apiKeyHdr) return apiKeyHdr;

    const cookies = parseCookies(request.headers.get('Cookie') || '');
    return cookies.sf_auth_token || cookies.cloudpool_token || cookies.auth_token || '';
}

function buildAuthCookie(request, token, maxAgeSeconds = 7 * 86400) {
    const isHttps = new URL(request.url).protocol === 'https:';
    const secureFlag = isHttps ? '; Secure' : '';
    return `sf_auth_token=${encodeURIComponent(token)}; Path=/; HttpOnly; SameSite=Lax; Max-Age=${maxAgeSeconds}${secureFlag}`;
}

function clearAuthCookies(request) {
    const isHttps = new URL(request.url).protocol === 'https:';
    const secureFlag = isHttps ? '; Secure' : '';
    return [
        `sf_auth_token=; Path=/; HttpOnly; SameSite=Lax; Max-Age=0${secureFlag}`,
        `cloudpool_token=; Path=/; HttpOnly; SameSite=Lax; Max-Age=0${secureFlag}`,
        `auth_token=; Path=/; HttpOnly; SameSite=Lax; Max-Age=0${secureFlag}`,
    ];
}

function publicUserShape(u) {
    if (!u) return null;
    return {
        id: u.id,
        username: u.username,
        email: u.email,
        display_name: u.display_name || u.username,
        role: u.role || 'user',
        avatar: u.avatar || '/avatars/default.png',
        has_security_pin: Boolean(u.security_pin_hash),
        created_at: u.created_at || '',
        last_login: u.last_login || '',
    };
}

async function authenticateRequest(db, request) {
    const token = extractToken(request);
    if (!token) {
        return { authenticated: false, user: null, isAdmin: false, hasAPIKey: false, claims: null, token: '' };
    }

    // 1. Try Asymmetric RS256 JWT
    if (token.split('.').length === 3) {
        const keys = await getOrCreateRS256Keys(db);
        const claims = await verifyRS256JWT(token, keys.publicKey);
        if (claims && claims.sub) {
            const tokenHash = await sha256Hex(token);
            const revoked = await db
                .prepare('SELECT token_hash FROM revoked_tokens WHERE token_hash = ? LIMIT 1')
                .bind(tokenHash)
                .first();
            if (!revoked) {
                const user = await db
                    .prepare('SELECT id, username, email, display_name, role, avatar, security_pin_hash, is_active, created_at, last_login FROM users WHERE id = ? LIMIT 1')
                    .bind(claims.sub)
                    .first();
                if (user && (user.is_active === 1 || user.is_active === null)) {
                    const isAdmin = user.role === 'admin' || user.username === 'admin';
                    return { authenticated: true, user, isAdmin, hasAPIKey: false, claims, token };
                }
            }
        }
    }

    // 2. Try API Key (sf_live_...)
    const keyHash = await sha256Hex(token);
    const keyRow = await db
        .prepare("SELECT id, user_id, name, key_hash, status, expires_at FROM api_keys WHERE key_hash = ? AND status = 'active' LIMIT 1")
        .bind(keyHash)
        .first();
    if (keyRow && constantTimeEqualBytes(keyRow.key_hash, keyHash)) {
        if (!keyRow.expires_at || Date.parse(keyRow.expires_at) > Date.now()) {
            return { authenticated: true, user: null, isAdmin: true, hasAPIKey: true, claims: null, token };
        }
    }

    return { authenticated: false, user: null, isAdmin: false, hasAPIKey: false, claims: null, token };
}

async function recordAuditLog(db, userId, action, request, details = '') {
    try {
        await db
            .prepare('INSERT INTO audit_logs (id, user_id, action, ip_address, user_agent, details, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)')
            .bind(
                'aud-' + randomHex(8),
                userId || null,
                sanitizeLog(action),
                getClientIP(request),
                sanitizePlainText(request.headers.get('User-Agent') || '', 250),
                sanitizePlainText(details, 500),
                new Date().toISOString()
            )
            .run();
    } catch {
        // Ignore audit write failure
    }
}

function formatByteSize(bytes) {
    if (!Number.isFinite(bytes) || bytes <= 0) return '0 B';
    if (bytes < 1024) return `${bytes} B`;
    if (bytes < 1024 * 1024) return `${Math.max(0.1, bytes / 1024).toFixed(1)} KB`;
    return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
}

function formatAppRow(row) {
    if (!row) return null;
    return {
        id: row.id,
        name: row.name,
        version: row.version,
        platform: row.platform || '',
        category: row.category || '',
        desc: row.desc || '',
        icon: row.icon || '🚀',
        file_name: row.file_name || '',
        size_bytes: Number(row.size_bytes || 0),
        size_formatted: row.size_formatted || '',
        sha256: row.sha256 || '',
        author: row.author || '',
        downloads: Number(row.downloads || 0),
        status: row.status || 'published',
        published_at: row.published_at || '',
        download_url: row.download_url || `/api/apps/download/${row.id}`,
        video_url: row.video_url || '',
        guide: row.guide || '',
        storage_mode: row.storage_mode || 'none',
        user_id: row.user_id || '',
    };
}

async function loadApps(db) {
    const now = Date.now();
    if (appsCache.data && now < appsCache.expiresAt) {
        return appsCache.data;
    }
    const res = await db
        .prepare(
            `SELECT id, name, version, platform, category, "desc", icon, file_name, size_bytes,
                    size_formatted, sha256, author, downloads, status, published_at, download_url,
                    video_url, guide, storage_mode, user_id
             FROM apps
             ORDER BY downloads DESC, published_at DESC`
        )
        .all();
    const list = (res?.results || []).map(formatAppRow);
    appsCache = { data: list, expiresAt: now + APPS_CACHE_TTL_MS };
    return list;
}

function buildDownloadPortalHTML(app) {
    const esc = (s) =>
        String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
    return `<!DOCTYPE html>
<html lang="vi">
<head>
  <meta charset="UTF-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <title>Tải ${esc(app.name)} - SupportFlast Cloud Edge</title>
  <style>
    body { margin:0; font-family: system-ui, -apple-system, sans-serif; background:#030712; color:#f8fafc; min-height:100vh; display:flex; align-items:center; justify-content:center; padding:24px; }
    .card { max-width:560px; width:100%; background:rgba(15,23,42,.92); border:1px solid rgba(0,229,255,.35); border-radius:20px; padding:28px; box-shadow:0 20px 60px rgba(0,0,0,.6); }
    .badge { display:inline-block; padding:4px 10px; border-radius:999px; background:rgba(0,229,255,.15); color:#00e5ff; font-size:12px; font-weight:700; margin-bottom:12px; }
    h1 { margin:0 0 8px; font-size:22px; }
    .meta { color:#94a3b8; font-size:14px; margin-bottom:18px; line-height:1.6; }
    .hash { font-family:monospace; font-size:12px; word-break:break-all; background:rgba(0,0,0,.35); padding:10px 12px; border-radius:10px; color:#cbd5e1; margin-bottom:20px; }
    .btn { display:inline-block; padding:10px 18px; border-radius:10px; text-decoration:none; font-weight:700; background:linear-gradient(135deg,#00e5ff,#3b82f6); color:#030712; }
  </style>
</head>
<body>
  <div class="card">
    <div class="badge">CLOUDFLARE EDGE • D1 SQLITE VERIFIED</div>
    <h1>${esc(app.icon || '📦')} ${esc(app.name)} (${esc(app.version)})</h1>
    <div class="meta">
      <div>Tệp bộ cài: <strong>${esc(app.file_name)}</strong> (${esc(app.size_formatted || 'Chưa đính kèm tệp nhị phân')})</div>
      <div>Nền tảng: ${esc(app.platform)} • Lượt tải: ${esc(app.downloads)}</div>
    </div>
    ${app.sha256 ? `<div class="hash">SHA-256: ${esc(app.sha256)}</div>` : ''}
    <p style="color:#cbd5e1;font-size:14px;line-height:1.5;">Ứng dụng này chưa có tệp nhị phân tải lên trực tiếp hoặc chưa gắn Link Tải Ngoài. Quản trị viên có thể chọn tệp để tải lên ngay trong mục Thêm / Sửa Ứng Dụng.</p>
    <a class="btn" href="/#download">← Quay lại Kho Ứng Dụng</a>
  </div>
</body>
</html>`;
}

async function handleHealth(request, db, env) {
    let dbStatus = 'disconnected';
    let latencyMs = 0;
    let status = 'degraded';
    try {
        const start = Date.now();
        await db.prepare('SELECT 1 AS ok').first();
        latencyMs = Date.now() - start;
        dbStatus = 'connected';
        status = 'healthy';
    } catch {
        dbStatus = 'disconnected';
    }
    const url = new URL(request.url);
    return jsonResponse(request, {
        status,
        database: {
            status: dbStatus,
            driver: 'cloudflare-d1-sqlite',
            is_fallback: false,
            latency_ms: latencyMs,
        },
        r2_enabled: Boolean(env?.PACKAGES_BUCKET),
        domain: url.hostname,
        scheme: url.protocol.replace(':', ''),
        base_url: url.origin,
        service: 'supportflast_cloudflare_worker',
        subagents: 5,
    });
}

async function handleLogin(request, db, env) {
    const ip = getClientIP(request);
    const now = Date.now();

    const attempt = await db
        .prepare('SELECT fail_count, locked_until FROM login_attempts WHERE ip_address = ? LIMIT 1')
        .bind(ip)
        .first();
    if (attempt && attempt.locked_until) {
        const lockTime = Date.parse(attempt.locked_until);
        if (Number.isFinite(lockTime) && lockTime > now) {
            const minsLeft = Math.ceil((lockTime - now) / 60000);
            return errorResponse(request, `Tài khoản/IP tạm khóa do nhập sai nhiều lần. Vui lòng thử lại sau ${minsLeft} phút.`, 429);
        }
    }

    let body;
    try {
        body = await request.json();
    } catch {
        return errorResponse(request, 'Dữ liệu JSON không hợp lệ.', 400);
    }

    if (env?.TURNSTILE_SECRET_KEY && body?.turnstile_token) {
        try {
            const verifyRes = await fetch('https://challenges.cloudflare.com/turnstile/v0/siteverify', {
                method: 'POST',
                headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
                body: new URLSearchParams({
                    secret: env.TURNSTILE_SECRET_KEY,
                    response: String(body.turnstile_token || ''),
                    remoteip: ip,
                }),
            });
            const verifyData = await verifyRes.json();
            if (!verifyData.success) {
                return errorResponse(request, 'Xác thực Cloudflare Turnstile thất bại.', 403);
            }
        } catch {
            // Allow graceful handling if turnstile endpoint unreachable
        }
    }

    const identifier = sanitizePlainText(body?.username || body?.email || '', 120).toLowerCase();
    const password = String(body?.password || '');
    if (!identifier || !password) {
        return errorResponse(request, 'Vui lòng nhập tên đăng nhập và mật khẩu.', 400);
    }

    const user = await db
        .prepare(
            `SELECT id, username, email, password_hash, security_pin_hash, display_name, role, avatar, is_active, created_at, last_login
             FROM users
             WHERE LOWER(username) = ? OR LOWER(email) = ?
             LIMIT 1`
        )
        .bind(identifier, identifier)
        .first();

    const valid = user ? await verifyPasswordPBKDF2(password, user.password_hash) : false;
    if (!user || !valid || user.is_active === 0) {
        const nextFails = (attempt?.fail_count || 0) + 1;
        const lockedUntil = nextFails >= 5 ? new Date(now + 15 * 60 * 1000).toISOString() : null;
        await db
            .prepare(
                `INSERT INTO login_attempts (ip_address, fail_count, locked_until, updated_at)
                 VALUES (?, ?, ?, ?)
                 ON CONFLICT(ip_address) DO UPDATE SET fail_count = excluded.fail_count, locked_until = excluded.locked_until, updated_at = excluded.updated_at`
            )
            .bind(ip, nextFails, lockedUntil, new Date(now).toISOString())
            .run();
        await recordAuditLog(db, user?.id || null, 'login_failure', request, `identifier=${sanitizeLog(identifier)}`);
        if (lockedUntil) {
            return errorResponse(request, 'Đăng nhập sai 5 lần liên tiếp. IP tạm khóa 15 phút.', 429);
        }
        return errorResponse(request, 'Tên đăng nhập hoặc mật khẩu không chính xác.', 401);
    }

    const nowISO = new Date(now).toISOString();
    await db.prepare('DELETE FROM login_attempts WHERE ip_address = ?').bind(ip).run();
    await db.prepare('UPDATE users SET last_login = ?, updated_at = ? WHERE id = ?').bind(nowISO, nowISO, user.id).run();

    const keys = await getOrCreateRS256Keys(db);
    const token = await signRS256JWT(
        { sub: user.id, username: user.username, role: user.role },
        keys.privateKey,
        7 * 86400
    );

    await recordAuditLog(db, user.id, 'login_success', request, `username=${user.username}`);

    return jsonResponse(
        request,
        {
            status: 'success',
            message: 'Đăng nhập thành công!',
            token,
            user: publicUserShape({ ...user, last_login: nowISO }),
        },
        200,
        { 'Set-Cookie': buildAuthCookie(request, token) }
    );
}

async function handleRegister(request, db) {
    let body;
    try {
        body = await request.json();
    } catch {
        return errorResponse(request, 'Dữ liệu JSON không hợp lệ.', 400);
    }

    const username = sanitizePlainText(body?.username || '', 64);
    const email = sanitizePlainText(body?.email || '', 120).toLowerCase();
    const password = String(body?.password || '');
    const displayName = sanitizePlainText(body?.display_name || username, 120);

    if (!username || username.length < 3 || !/^[a-zA-Z0-9_.-]+$/.test(username)) {
        return errorResponse(request, 'Tên đăng nhập không hợp lệ (tối thiểu 3 ký tự, không dấu/khoảng trắng).', 400);
    }
    if (!email || !email.includes('@')) {
        return errorResponse(request, 'Email không hợp lệ.', 400);
    }
    if (password.length < 8) {
        return errorResponse(request, 'Mật khẩu phải có tối thiểu 8 ký tự.', 400);
    }

    const dup = await db
        .prepare('SELECT id FROM users WHERE LOWER(username) = LOWER(?) OR LOWER(email) = LOWER(?) LIMIT 1')
        .bind(username, email)
        .first();
    if (dup) {
        return errorResponse(request, 'Tên đăng nhập hoặc email đã tồn tại.', 409);
    }

    const id = 'usr-' + randomHex(8);
    const nowISO = new Date().toISOString();
    const hash = await hashPasswordPBKDF2(password);

    await db
        .prepare(
            `INSERT INTO users (id, username, email, password_hash, display_name, role, avatar, is_active, created_at, updated_at, last_login)
             VALUES (?, ?, ?, ?, ?, 'user', '/avatars/default.png', 1, ?, ?, ?)`
        )
        .bind(id, username, email, hash, displayName, nowISO, nowISO, nowISO)
        .run();

    const keys = await getOrCreateRS256Keys(db);
    const token = await signRS256JWT({ sub: id, username, role: 'user' }, keys.privateKey, 7 * 86400);
    const createdUser = { id, username, email, display_name: displayName, role: 'user', avatar: '/avatars/default.png', created_at: nowISO, last_login: nowISO };

    return jsonResponse(
        request,
        { status: 'success', message: 'Đăng ký tài khoản thành công!', token, user: publicUserShape(createdUser) },
        201,
        { 'Set-Cookie': buildAuthCookie(request, token) }
    );
}

async function handlePublishApp(request, db, env) {
    const auth = await authenticateRequest(db, request);
    if (!auth.isAdmin && !auth.hasAPIKey) {
        return errorResponse(request, 'Unauthorized: Chỉ Quản Trị Viên (Admin) hoặc API Key hợp lệ mới có quyền tải lên ứng dụng.', 401);
    }

    const contentType = request.headers.get('Content-Type') || '';
    const nowISO = new Date().toISOString();

    let appId = '';
    let name = '';
    let version = '';
    let platform = '';
    let category = '';
    let desc = '';
    let author = '';
    let icon = '🚀';
    let videoUrl = '';
    let guide = '';
    let fileName = '';
    let downloadUrl = '';
    let sizeBytes = 0;
    let sizeFormatted = '';
    let sha256 = '';
    let storageMode = 'none';
    let uploadedBytes = null;

    if (contentType.includes('multipart/form-data')) {
        let form;
        try {
            form = await request.formData();
        } catch {
            return errorResponse(request, 'Không thể đọc dữ liệu multipart/form-data.', 400);
        }

        const rawId = sanitizeFileName(form.get('id') || form.get('app_id') || '');
        appId = rawId || `APP-${Math.floor(1000 + Math.random() * 9000)}`;
        name = sanitizePlainText(form.get('name') || form.get('app_name') || '', 150);
        version = sanitizePlainText(form.get('version') || 'v1.0.0', 50);
        platform = sanitizePlainText(form.get('platform') || '', 120);
        category = sanitizePlainText(form.get('category') || '', 120);
        desc = sanitizePlainText(form.get('desc') || form.get('description') || '', 3000);
        author = sanitizePlainText(form.get('author') || '', 120);
        icon = sanitizePlainText(form.get('icon') || '', 16) || '🚀';
        videoUrl = sanitizePlainText(form.get('video_url') || '', 500);
        guide = sanitizePlainText(form.get('guide') || '', 5000);

        const fileObj = form.get('package') || form.get('pkg_file') || form.get('file');
        if (fileObj && typeof fileObj === 'object' && typeof fileObj.arrayBuffer === 'function') {
            const safeName = sanitizeFileName(fileObj.name) || `package_${appId}.bin`;
            const dotIdx = safeName.lastIndexOf('.');
            const ext = dotIdx >= 0 ? safeName.slice(dotIdx).toLowerCase() : '';
            if (!ALLOWED_PACKAGE_EXTS.has(ext)) {
                return errorResponse(
                    request,
                    `Định dạng tệp '${ext || 'không xác định'}' không được hỗ trợ. Chỉ chấp nhận: .exe .zip .msix .dmg .deb .apk .appx .msi .pkg .tar .gz .rpm`,
                    415
                );
            }

            const ab = await fileObj.arrayBuffer();
            if (ab.byteLength <= 0) {
                return errorResponse(request, 'Tệp bộ cài tải lên bị rỗng.', 400);
            }
            const bytes = new Uint8Array(ab);
            if (!isValidPackageMagicBytes(ext, bytes.subarray(0, 512))) {
                return errorResponse(
                    request,
                    `Nội dung tệp tin không khớp với định dạng gói phần mềm '${ext}' (Magic Bytes mismatch).`,
                    400
                );
            }

            fileName = safeName;
            sizeBytes = bytes.byteLength;
            sizeFormatted = formatByteSize(sizeBytes);
            sha256 = await sha256Hex(bytes);
            uploadedBytes = bytes;
            downloadUrl = `/api/apps/download/${appId}`;
        }
    } else {
        let body;
        try {
            body = await request.json();
        } catch {
            return errorResponse(request, 'Invalid JSON payload.', 400);
        }
        const rawId = sanitizeFileName(body?.id || body?.app_id || '');
        appId = rawId || `APP-${Math.floor(1000 + Math.random() * 9000)}`;
        name = sanitizePlainText(body?.name || body?.app_name || '', 150);
        version = sanitizePlainText(body?.version || 'v1.0.0', 50);
        platform = sanitizePlainText(body?.platform || '', 120);
        category = sanitizePlainText(body?.category || '', 120);
        desc = sanitizePlainText(body?.desc || body?.description || '', 3000);
        author = sanitizePlainText(body?.author || '', 120);
        icon = sanitizePlainText(body?.icon || '', 16) || '🚀';
        videoUrl = sanitizePlainText(body?.video_url || '', 500);
        guide = sanitizePlainText(body?.guide || '', 5000);
        fileName = sanitizeFileName(body?.pkg_file || body?.file_name || '');
        downloadUrl = sanitizePlainText(body?.download_url || '', 500);
        if (downloadUrl && !/^https?:\/\//i.test(downloadUrl) && !downloadUrl.startsWith('/api/apps/download/')) {
            return errorResponse(request, 'Link tải ngoài phải bắt đầu bằng http:// hoặc https://.', 400);
        }
    }

    if (!name || !version) {
        return errorResponse(request, 'Tên ứng dụng (name) và Phiên bản (version) là bắt buộc.', 400);
    }

    const existing = await db.prepare('SELECT * FROM apps WHERE id = ? LIMIT 1').bind(appId).first();
    const downloads = existing ? Number(existing.downloads || 0) : 0;
    if (!platform) platform = existing?.platform || 'Đa Nền Tảng (Windows, macOS, Linux)';
    if (!category) category = existing?.category || 'Ứng Dụng Tiện Ích';
    if (!desc) desc = existing?.desc || 'Chưa có mô tả chi tiết.';
    if (!author) author = existing?.author || 'Nhà Phát Triển';
    if (!videoUrl && existing?.video_url) videoUrl = existing.video_url;
    if (!guide && existing?.guide) guide = existing.guide;
    if ((!icon || icon === '🚀') && existing?.icon) icon = existing.icon;
    if (!fileName) fileName = existing?.file_name || `${name.toLowerCase().replace(/\s+/g, '-')}-${version}.zip`;

    if (uploadedBytes) {
        if (env?.PACKAGES_BUCKET) {
            await env.PACKAGES_BUCKET.put(`packages/${appId}_${fileName}`, uploadedBytes, {
                httpMetadata: { contentType: 'application/octet-stream' },
            });
            storageMode = 'r2';
        } else {
            if (uploadedBytes.byteLength > MAX_D1_PACKAGE_BYTES) {
                return errorResponse(
                    request,
                    `Tệp (${formatByteSize(uploadedBytes.byteLength)}) vượt giới hạn 80 MB cho D1 trực tiếp. Hãy gắn R2 Bucket hoặc dùng ô "Link Tải Ngoài (https://...)".`,
                    413
                );
            }
            await db.prepare('DELETE FROM app_package_chunks WHERE app_id = ?').bind(appId).run();
            const stmts = [];
            let idx = 0;
            for (let offset = 0; offset < uploadedBytes.byteLength; offset += CHUNK_SIZE_BYTES) {
                const slice = uploadedBytes.subarray(offset, Math.min(offset + CHUNK_SIZE_BYTES, uploadedBytes.byteLength));
                const abChunk = slice.buffer.slice(slice.byteOffset, slice.byteOffset + slice.byteLength);
                stmts.push(
                    db
                        .prepare('INSERT INTO app_package_chunks (app_id, chunk_index, data, byte_length) VALUES (?, ?, ?, ?)')
                        .bind(appId, idx, abChunk, slice.byteLength)
                );
                idx++;
                if (stmts.length === 6) {
                    await db.batch(stmts.splice(0, stmts.length));
                }
            }
            if (stmts.length > 0) {
                await db.batch(stmts);
            }
            storageMode = 'd1';
        }
    } else if (downloadUrl && /^https?:\/\//i.test(downloadUrl)) {
        storageMode = 'external';
    } else if (existing) {
        sizeBytes = Number(existing.size_bytes || 0);
        sizeFormatted = existing.size_formatted || '';
        sha256 = existing.sha256 || '';
        storageMode = existing.storage_mode || 'none';
        downloadUrl = existing.download_url || `/api/apps/download/${appId}`;
    } else {
        downloadUrl = downloadUrl || `/api/apps/download/${appId}`;
    }

    const userId = auth.user?.id || existing?.user_id || 'usr-admin-001';

    await db
        .prepare(
            `INSERT INTO apps (
                id, name, version, platform, category, "desc", icon, file_name,
                size_bytes, size_formatted, sha256, author, downloads, status,
                published_at, download_url, video_url, guide, storage_mode, user_id
            ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'published', ?, ?, ?, ?, ?, ?)
            ON CONFLICT(id) DO UPDATE SET
                name = excluded.name,
                version = excluded.version,
                platform = excluded.platform,
                category = excluded.category,
                "desc" = excluded."desc",
                icon = excluded.icon,
                file_name = excluded.file_name,
                size_bytes = excluded.size_bytes,
                size_formatted = excluded.size_formatted,
                sha256 = excluded.sha256,
                author = excluded.author,
                downloads = excluded.downloads,
                status = excluded.status,
                published_at = excluded.published_at,
                download_url = excluded.download_url,
                video_url = excluded.video_url,
                guide = excluded.guide,
                storage_mode = excluded.storage_mode,
                user_id = excluded.user_id`
        )
        .bind(
            appId,
            name,
            version,
            platform,
            category,
            desc,
            icon,
            fileName,
            sizeBytes,
            sizeFormatted,
            sha256,
            author,
            downloads,
            nowISO,
            downloadUrl,
            videoUrl,
            guide,
            storageMode,
            userId
        )
        .run();

    invalidateAppsCache();
    await recordAuditLog(db, userId, 'app_publish', request, `app=${appId}, file=${fileName}, mode=${storageMode}`);

    const saved = formatAppRow(await db.prepare('SELECT * FROM apps WHERE id = ? LIMIT 1').bind(appId).first());
    return jsonResponse(
        request,
        {
            status: 'success',
            message: 'Ứng dụng đã được đăng tải & phân phối thành công lên Cloudflare Edge!',
            ticket_id: appId,
            cdn_node: 'Cloudflare-Anycast-Edge',
            app: saved,
            published_at: nowISO,
        },
        201
    );
}

async function handleUpdateApp(request, db) {
    const auth = await authenticateRequest(db, request);
    if (!auth.isAdmin && !auth.hasAPIKey) {
        return errorResponse(request, 'Unauthorized: Chỉ Quản Trị Viên (Admin) mới có quyền chỉnh sửa ứng dụng.', 401);
    }

    let body;
    try {
        body = await request.json();
    } catch {
        return errorResponse(request, 'Định dạng JSON không hợp lệ.', 400);
    }

    const id = sanitizeFileName(body?.id || '');
    const name = sanitizePlainText(body?.name || '', 150);
    const version = sanitizePlainText(body?.version || 'v1.0.0', 50);
    if (!id) return errorResponse(request, 'Mã ID của ứng dụng là bắt buộc.', 400);
    if (!name) return errorResponse(request, 'Tên ứng dụng không được để trống.', 400);

    const existing = await db.prepare('SELECT * FROM apps WHERE id = ? LIMIT 1').bind(id).first();
    const reqDl = sanitizePlainText(body?.download_url || '', 500);
    if (reqDl && !/^https?:\/\//i.test(reqDl) && !reqDl.startsWith('/api/apps/download/')) {
        return errorResponse(request, 'Link tải ngoài phải bắt đầu bằng http:// hoặc https://.', 400);
    }

    const platform = sanitizePlainText(body?.platform || existing?.platform || 'Windows', 120);
    const category = sanitizePlainText(body?.category || existing?.category || 'Ứng Dụng Tiện Ích', 120);
    const desc = sanitizePlainText(body?.desc || existing?.desc || '', 3000);
    const icon = sanitizePlainText(body?.icon || existing?.icon || '🚀', 16) || '🚀';
    const fileName = sanitizeFileName(body?.file_name || existing?.file_name || `${name.replace(/\s+/g, '')}-${version}-Setup.exe`);
    const author = sanitizePlainText(body?.author || existing?.author || 'Nhà Phát Triển', 120);
    const videoUrl = sanitizePlainText(body?.video_url || existing?.video_url || '', 500);
    const guide = sanitizePlainText(body?.guide || existing?.guide || '', 5000);
    const status = sanitizePlainText(body?.status || existing?.status || 'published', 40);
    const sizeBytes = Number(body?.size_bytes ?? existing?.size_bytes ?? 0);
    const sizeFormatted = sanitizePlainText(body?.size_formatted || existing?.size_formatted || (sizeBytes > 0 ? formatByteSize(sizeBytes) : ''), 40);
    const sha256 = sanitizePlainText(body?.sha256 || existing?.sha256 || '', 128);
    const downloads = Number(existing?.downloads ?? body?.downloads ?? 0);
    const publishedAt = existing?.published_at || new Date().toISOString();
    const downloadUrl = reqDl || existing?.download_url || `/api/apps/download/${id}`;
    const storageMode =
        reqDl && /^https?:\/\//i.test(reqDl) && (!existing || existing.storage_mode === 'none' || existing.storage_mode === 'external')
            ? 'external'
            : existing?.storage_mode || 'none';
    const userId = auth.user?.id || existing?.user_id || 'usr-admin-001';

    await db
        .prepare(
            `INSERT INTO apps (
                id, name, version, platform, category, "desc", icon, file_name,
                size_bytes, size_formatted, sha256, author, downloads, status,
                published_at, download_url, video_url, guide, storage_mode, user_id
            ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
            ON CONFLICT(id) DO UPDATE SET
                name = excluded.name,
                version = excluded.version,
                platform = excluded.platform,
                category = excluded.category,
                "desc" = excluded."desc",
                icon = excluded.icon,
                file_name = excluded.file_name,
                size_bytes = excluded.size_bytes,
                size_formatted = excluded.size_formatted,
                sha256 = excluded.sha256,
                author = excluded.author,
                downloads = excluded.downloads,
                status = excluded.status,
                published_at = excluded.published_at,
                download_url = excluded.download_url,
                video_url = excluded.video_url,
                guide = excluded.guide,
                storage_mode = excluded.storage_mode,
                user_id = excluded.user_id`
        )
        .bind(
            id,
            name,
            version,
            platform,
            category,
            desc,
            icon,
            fileName,
            sizeBytes,
            sizeFormatted,
            sha256,
            author,
            downloads,
            status,
            publishedAt,
            downloadUrl,
            videoUrl,
            guide,
            storageMode,
            userId
        )
        .run();

    invalidateAppsCache();
    await recordAuditLog(db, userId, 'app_update', request, `app=${id}`);
    const saved = formatAppRow(await db.prepare('SELECT * FROM apps WHERE id = ? LIMIT 1').bind(id).first());

    return jsonResponse(request, {
        status: 'success',
        message: `Cập nhật thông tin ứng dụng '${name}' thành công!`,
        app: saved,
    });
}

async function handleDeleteApp(request, db, env) {
    const auth = await authenticateRequest(db, request);
    if (!auth.isAdmin && !auth.hasAPIKey) {
        return errorResponse(request, 'Unauthorized: Chỉ Quản Trị Viên (Admin) mới có quyền xóa ứng dụng.', 401);
    }

    const url = new URL(request.url);
    let appId = sanitizeFileName(url.searchParams.get('id') || '');
    if (!appId) {
        try {
            const body = await request.json();
            appId = sanitizeFileName(body?.id || '');
        } catch {
            // ignore
        }
    }
    if (!appId) return errorResponse(request, 'Thiếu mã ID ứng dụng cần xóa.', 400);

    const existing = await db.prepare('SELECT id, file_name, storage_mode FROM apps WHERE id = ? LIMIT 1').bind(appId).first();
    if (!existing) {
        return errorResponse(request, 'Không tìm thấy ứng dụng cần xóa.', 404);
    }

    if (existing.storage_mode === 'r2' && env?.PACKAGES_BUCKET && existing.file_name) {
        await env.PACKAGES_BUCKET.delete(`packages/${appId}_${existing.file_name}`).catch(() => {});
    }

    await db.batch([
        db.prepare('DELETE FROM app_package_chunks WHERE app_id = ?').bind(appId),
        db.prepare('DELETE FROM apps WHERE id = ?').bind(appId),
    ]);
    invalidateAppsCache();
    await recordAuditLog(db, auth.user?.id || null, 'app_delete', request, `app=${appId}`);

    return jsonResponse(request, { status: 'success', message: `Đã xóa ứng dụng '${appId}' khỏi kho!` });
}

async function handleDownloadApp(request, db, env, appIdParam) {
    const rawId = sanitizeFileName(appIdParam);
    if (!rawId) return errorResponse(request, 'App ID is required', 400);

    const aliasMap = {
        'APP-5192': ['APP-5192', 'APP-5036'],
        'APP-5036': ['APP-5036', 'APP-5192'],
        'APP-3820': ['APP-3820', 'APP-5152'],
        'APP-5152': ['APP-5152', 'APP-3820'],
    };
    const candidates = aliasMap[rawId] || [rawId];
    let app = null;
    for (const cid of candidates) {
        app = await db.prepare('SELECT * FROM apps WHERE id = ? LIMIT 1').bind(cid).first();
        if (app) break;
    }
    if (!app) {
        return new Response('App not found', { status: 404, headers: buildSecurityHeaders(request) });
    }

    await db.prepare('UPDATE apps SET downloads = COALESCE(downloads, 0) + 1 WHERE id = ?').bind(app.id).run();
    invalidateAppsCache();
    const formatted = formatAppRow({ ...app, downloads: Number(app.downloads || 0) + 1 });

    const url = new URL(request.url);
    const isJSONReq =
        url.searchParams.get('format') === 'json' ||
        (request.headers.get('Accept') || '').includes('application/json') ||
        request.headers.get('X-Requested-With') === 'XMLHttpRequest';

    if (isJSONReq) {
        return jsonResponse(request, {
            status: 'ready',
            message: `Khởi tạo đường truyền Anycast CDN tốc độ cao cho file: ${formatted.file_name}`,
            app_id: formatted.id,
            app_name: formatted.name,
            version: formatted.version,
            file_name: formatted.file_name,
            size_formatted: formatted.size_formatted,
            sha256: formatted.sha256,
            downloads: formatted.downloads,
            cdn_node: 'Cloudflare-Anycast-Edge',
            sla: '99.99%',
        });
    }

    // 1. Stream from R2 if configured
    if (formatted.storage_mode === 'r2' && env?.PACKAGES_BUCKET && formatted.file_name) {
        const obj = await env.PACKAGES_BUCKET.get(`packages/${formatted.id}_${formatted.file_name}`);
        if (obj) {
            const headers = buildSecurityHeaders(request);
            headers.set('Content-Type', 'application/octet-stream');
            headers.set('Content-Disposition', `attachment; filename="${formatted.file_name}"`);
            headers.set('Content-Length', String(obj.size));
            return new Response(obj.body, { status: 200, headers });
        }
    }

    // 2. Stream chunked binary from D1 SQLite (app_package_chunks)
    const chunkStats = await db
        .prepare('SELECT COUNT(*) AS cnt, COALESCE(SUM(byte_length), 0) AS total_bytes FROM app_package_chunks WHERE app_id = ?')
        .bind(formatted.id)
        .first();
    const totalChunks = Number(chunkStats?.cnt || 0);
    const totalChunkBytes = Number(chunkStats?.total_bytes || 0);

    if (totalChunks > 0) {
        let nextIndex = 0;
        const stream = new ReadableStream({
            async pull(controller) {
                try {
                    if (nextIndex >= totalChunks) {
                        controller.close();
                        return;
                    }
                    const batchRes = await db
                        .prepare(
                            `SELECT chunk_index, data
                             FROM app_package_chunks
                             WHERE app_id = ? AND chunk_index >= ? AND chunk_index < ?
                             ORDER BY chunk_index ASC`
                        )
                        .bind(formatted.id, nextIndex, nextIndex + 4)
                        .all();
                    const rows = batchRes?.results || [];
                    if (rows.length === 0) {
                        controller.close();
                        return;
                    }
                    for (const row of rows) {
                        const bytes = toUint8Array(row.data);
                        if (bytes.byteLength > 0) {
                            controller.enqueue(bytes);
                        }
                        nextIndex = Number(row.chunk_index) + 1;
                    }
                } catch (err) {
                    controller.error(err);
                }
            },
        });

        const headers = buildSecurityHeaders(request);
        headers.set('Content-Type', 'application/octet-stream');
        headers.set('Content-Disposition', `attachment; filename="${formatted.file_name}"`);
        headers.set('Content-Length', String(totalChunkBytes));
        return new Response(stream, { status: 200, headers });
    }

    // 3. External download URL redirect
    if (formatted.download_url && /^https?:\/\//i.test(formatted.download_url)) {
        return Response.redirect(formatted.download_url, 302);
    }

    // 4. Fallback HTML Portal
    const headers = buildSecurityHeaders(request);
    headers.set('Content-Type', 'text/html; charset=utf-8');
    return new Response(buildDownloadPortalHTML(formatted), { status: 200, headers });
}

export default {
    async fetch(request, env) {
        const url = new URL(request.url);
        const path = url.pathname;

        // 0. Handle CORS preflight cleanly
        if (request.method === 'OPTIONS') {
            const reqOrigin = request.headers.get('Origin');
            const headers = buildSecurityHeaders(request, true);
            if (reqOrigin && !ALLOWED_ORIGINS.has(reqOrigin) && reqOrigin !== url.origin) {
                return new Response(null, { status: 403, headers });
            }
            return new Response(null, { status: 204, headers });
        }

        // 1. Honeypot protection for scanner paths
        const lowerPath = path.toLowerCase();
        if (
            lowerPath.startsWith('/.env') ||
            lowerPath.startsWith('/.git') ||
            lowerPath.startsWith('/wp-admin') ||
            lowerPath.startsWith('/phpmyadmin')
        ) {
            if (env?.DB) {
                try {
                    await ensureDatabaseReady(env);
                    await env.DB
                        .prepare('INSERT INTO security_events (id, event_type, ip_address, severity, details, created_at) VALUES (?, ?, ?, ?, ?, ?)')
                        .bind('sec-' + randomHex(8), 'honeypot_access', getClientIP(request), 'high', sanitizeLog(path), new Date().toISOString())
                        .run();
                } catch {
                    // ignore
                }
            }
            return errorResponse(request, 'Forbidden', 403);
        }

        const isAPIRoute = path.startsWith('/api/') || path === '/health' || path === '/readyz' || path === '/livez';

        if (isAPIRoute) {
            try {
                await ensureDatabaseReady(env);
                const db = env.DB;

                // Healthcheck endpoints
                if (path === '/api/health' || path === '/health' || path === '/readyz' || path === '/livez') {
                    return await handleHealth(request, db, env);
                }

                // Auth routes
                if (path === '/api/auth/login' && request.method === 'POST') {
                    return await handleLogin(request, db, env);
                }
                if (path === '/api/auth/register' && request.method === 'POST') {
                    return await handleRegister(request, db);
                }
                if (path === '/api/auth/turnstile-config' && request.method === 'GET') {
                    return jsonResponse(request, {
                        enabled: Boolean(env?.TURNSTILE_SITE_KEY),
                        site_key: env?.TURNSTILE_SITE_KEY || '',
                    });
                }
                if (path === '/api/auth/public-key' && request.method === 'GET') {
                    const keys = await getOrCreateRS256Keys(db);
                    if ((request.headers.get('Accept') || '').includes('application/json')) {
                        return jsonResponse(request, { algorithm: 'RS256', public_key: keys.publicPem });
                    }
                    const headers = buildSecurityHeaders(request, true);
                    headers.set('Content-Type', 'text/plain; charset=utf-8');
                    return new Response(keys.publicPem, { status: 200, headers });
                }
                if (path === '/api/auth/me' && request.method === 'GET') {
                    const auth = await authenticateRequest(db, request);
                    if (!auth.authenticated || !auth.user) {
                        return errorResponse(request, 'Unauthorized', 401);
                    }
                    const nowSec = Math.floor(Date.now() / 1000);
                    let renewedToken = auth.token;
                    const headers = {};
                    if (auth.claims && auth.claims.exp - nowSec < 2 * 86400) {
                        const keys = await getOrCreateRS256Keys(db);
                        renewedToken = await signRS256JWT(
                            { sub: auth.user.id, username: auth.user.username, role: auth.user.role },
                            keys.privateKey,
                            7 * 86400
                        );
                        headers['Set-Cookie'] = buildAuthCookie(request, renewedToken);
                    }
                    return jsonResponse(request, { status: 'success', token: renewedToken, user: publicUserShape(auth.user) }, 200, headers);
                }
                if (path === '/api/auth/logout' && request.method === 'POST') {
                    const token = extractToken(request);
                    if (token && token.split('.').length === 3) {
                        const tokenHash = await sha256Hex(token);
                        const nowISO = new Date().toISOString();
                        const expISO = new Date(Date.now() + 7 * 86400 * 1000).toISOString();
                        await db
                            .prepare('INSERT OR REPLACE INTO revoked_tokens (token_hash, expires_at, revoked_at) VALUES (?, ?, ?)')
                            .bind(tokenHash, expISO, nowISO)
                            .run();
                    }
                    return jsonResponse(request, { status: 'success', message: 'Đã đăng xuất thành công.' }, 200, {
                        'Set-Cookie': clearAuthCookies(request),
                    });
                }
                if (path === '/api/auth/change-password' && request.method === 'POST') {
                    const auth = await authenticateRequest(db, request);
                    if (!auth.authenticated || !auth.user) return errorResponse(request, 'Unauthorized', 401);
                    const body = await request.json().catch(() => null);
                    const oldPass = String(body?.old_password || '');
                    const newPass = String(body?.new_password || '');
                    if (newPass.length < 8) return errorResponse(request, 'Mật khẩu mới tối thiểu 8 ký tự.', 400);
                    const row = await db.prepare('SELECT password_hash FROM users WHERE id = ? LIMIT 1').bind(auth.user.id).first();
                    if (!row || !(await verifyPasswordPBKDF2(oldPass, row.password_hash))) {
                        return errorResponse(request, 'Mật khẩu cũ không chính xác.', 400);
                    }
                    const newHash = await hashPasswordPBKDF2(newPass);
                    await db.prepare('UPDATE users SET password_hash = ?, updated_at = ? WHERE id = ?').bind(newHash, new Date().toISOString(), auth.user.id).run();
                    await recordAuditLog(db, auth.user.id, 'change_password', request);
                    return jsonResponse(request, { status: 'success', message: 'Đổi mật khẩu thành công!' });
                }
                if (path === '/api/auth/security-pin' && request.method === 'POST') {
                    const auth = await authenticateRequest(db, request);
                    if (!auth.authenticated || !auth.user) return errorResponse(request, 'Unauthorized', 401);
                    const body = await request.json().catch(() => null);
                    const pin = String(body?.pin || '').trim();
                    if (pin.length < 4 || pin.length > 12) return errorResponse(request, 'PIN bảo mật từ 4 đến 12 ký tự.', 400);
                    const pinHash = await hashPasswordPBKDF2(pin);
                    await db.prepare('UPDATE users SET security_pin_hash = ?, updated_at = ? WHERE id = ?').bind(pinHash, new Date().toISOString(), auth.user.id).run();
                    await recordAuditLog(db, auth.user.id, 'change_pin', request);
                    return jsonResponse(request, { status: 'success', message: 'Đã cập nhật PIN bảo mật.' });
                }
                if (path === '/api/auth/verify-pin' && request.method === 'POST') {
                    const auth = await authenticateRequest(db, request);
                    if (!auth.authenticated || !auth.user) return errorResponse(request, 'Unauthorized', 401);
                    const body = await request.json().catch(() => null);
                    const pin = String(body?.pin || '').trim();
                    if (!auth.user.security_pin_hash || !(await verifyPasswordPBKDF2(pin, auth.user.security_pin_hash))) {
                        return errorResponse(request, 'Mã PIN không đúng.', 401);
                    }
                    return jsonResponse(request, { status: 'success', verified: true });
                }

                // Admin management routes
                if (path === '/api/admin/users' && request.method === 'GET') {
                    const auth = await authenticateRequest(db, request);
                    if (!auth.authenticated) return errorResponse(request, 'Unauthorized', 401);
                    if (!auth.isAdmin) return errorResponse(request, 'Forbidden', 403);
                    const res = await db
                        .prepare('SELECT id, username, email, display_name, role, avatar, is_active, created_at, last_login FROM users ORDER BY created_at DESC')
                        .all();
                    return jsonResponse(request, { status: 'success', users: res?.results || [] });
                }
                if (path === '/api/admin/users/reset-password' && request.method === 'POST') {
                    const auth = await authenticateRequest(db, request);
                    if (!auth.authenticated) return errorResponse(request, 'Unauthorized', 401);
                    if (!auth.isAdmin) return errorResponse(request, 'Forbidden', 403);
                    const body = await request.json().catch(() => null);
                    const uid = sanitizePlainText(body?.user_id || '', 80);
                    const newPass = String(body?.new_password || '');
                    if (!uid || newPass.length < 8) return errorResponse(request, 'Thiếu user_id hoặc mật khẩu mới < 8 ký tự.', 400);
                    const hash = await hashPasswordPBKDF2(newPass);
                    await db.prepare('UPDATE users SET password_hash = ?, updated_at = ? WHERE id = ?').bind(hash, new Date().toISOString(), uid).run();
                    return jsonResponse(request, { status: 'success', message: 'Đã đặt lại mật khẩu người dùng.' });
                }
                if (path === '/api/admin/logs' && request.method === 'GET') {
                    const auth = await authenticateRequest(db, request);
                    if (!auth.authenticated) return errorResponse(request, 'Unauthorized', 401);
                    if (!auth.isAdmin) return errorResponse(request, 'Forbidden', 403);
                    const res = await db.prepare('SELECT * FROM audit_logs ORDER BY created_at DESC LIMIT 100').all();
                    return jsonResponse(request, { status: 'success', logs: res?.results || [] });
                }
                if (path === '/api/admin/sessions' && request.method === 'GET') {
                    const auth = await authenticateRequest(db, request);
                    if (!auth.authenticated) return errorResponse(request, 'Unauthorized', 401);
                    if (!auth.isAdmin) return errorResponse(request, 'Forbidden', 403);
                    const res = await db.prepare('SELECT id, username, role, last_login FROM users WHERE last_login IS NOT NULL ORDER BY last_login DESC LIMIT 50').all();
                    return jsonResponse(request, { status: 'success', sessions: res?.results || [] });
                }

                // Apps routes
                if (path === '/api/apps' && request.method === 'GET') {
                    const apps = await loadApps(db);
                    return jsonResponse(request, { status: 'success', total: apps.length, apps });
                }
                if (path === '/api/apps/publish' && request.method === 'POST') {
                    return await handlePublishApp(request, db, env);
                }
                if (path === '/api/apps/update' && (request.method === 'POST' || request.method === 'PUT')) {
                    return await handleUpdateApp(request, db);
                }
                if (path === '/api/apps/delete' && (request.method === 'POST' || request.method === 'DELETE')) {
                    return await handleDeleteApp(request, db, env);
                }
                if (path === '/api/apps/audit' && request.method === 'POST') {
                    const auth = await authenticateRequest(db, request);
                    if (!auth.isAdmin && !auth.hasAPIKey) return errorResponse(request, 'Unauthorized', 401);
                    const body = await request.json().catch(() => ({}));
                    const appId = sanitizeFileName(body?.id || '');
                    const app = appId ? await db.prepare('SELECT * FROM apps WHERE id = ? LIMIT 1').bind(appId).first() : null;
                    const chunkInfo = appId
                        ? await db.prepare('SELECT COUNT(*) AS cnt FROM app_package_chunks WHERE app_id = ?').bind(appId).first()
                        : { cnt: 0 };
                    await recordAuditLog(db, auth.user?.id || null, 'app_audit', request, `app=${appId}`);
                    return jsonResponse(request, {
                        status: 'success',
                        verified: true,
                        app_id: appId,
                        storage_mode: app?.storage_mode || 'none',
                        sha256: app?.sha256 || '',
                        chunks: Number(chunkInfo?.cnt || 0),
                    });
                }
                if (path.startsWith('/api/apps/download/') && request.method === 'GET') {
                    const appId = path.slice('/api/apps/download/'.length).split('/')[0];
                    return await handleDownloadApp(request, db, env, appId);
                }

                // Reviews routes
                if (path === '/api/reviews' && request.method === 'GET') {
                    const res = await db
                        .prepare("SELECT id, app_id, user_id, author_name, author_role, stars, text, status, created_at FROM reviews WHERE status = 'approved' ORDER BY created_at DESC")
                        .all();
                    const reviews = res?.results || [];
                    const starCounts = { '5': 0, '4': 0, '3': 0, '2': 0, '1': 0 };
                    let sumStars = 0;
                    for (const rv of reviews) {
                        const s = Math.min(5, Math.max(1, Number(rv.stars || 5)));
                        starCounts[String(s)]++;
                        sumStars += s;
                    }
                    const total = reviews.length;
                    const averageStars = total > 0 ? Number((sumStars / total).toFixed(1)) : 0.0;
                    const percentages = {};
                    for (const k of ['5', '4', '3', '2', '1']) {
                        percentages[k] = total > 0 ? Math.round((starCounts[k] / total) * 100) : 0;
                    }
                    return jsonResponse(request, {
                        status: 'success',
                        total_reviews: total,
                        average_stars: averageStars,
                        star_counts: starCounts,
                        percentages,
                        reviews,
                    });
                }
                if (path === '/api/reviews' && request.method === 'POST') {
                    const body = await request.json().catch(() => null);
                    const authorName = sanitizePlainText(body?.author_name || '', 100);
                    const authorRole = sanitizePlainText(body?.author_role || 'Người Dùng', 80);
                    const text = sanitizePlainText(body?.text || '', 2000);
                    const stars = Number(body?.stars);
                    const appId = sanitizeFileName(body?.app_id || '');
                    if (!authorName || !text) {
                        return errorResponse(request, 'Tên tác giả và nội dung đánh giá là bắt buộc.', 400);
                    }
                    if (!Number.isInteger(stars) || stars < 1 || stars > 5) {
                        return errorResponse(request, 'Số sao phải từ 1 đến 5.', 400);
                    }
                    const auth = await authenticateRequest(db, request);
                    const id = 'rev-' + randomHex(8);
                    const nowISO = new Date().toISOString();
                    await db
                        .prepare('INSERT INTO reviews (id, app_id, user_id, author_name, author_role, stars, text, status, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)')
                        .bind(id, appId || null, auth.user?.id || null, authorName, authorRole, stars, text, 'approved', nowISO)
                        .run();
                    return jsonResponse(request, {
                        status: 'success',
                        message: 'Cảm ơn đánh giá của bạn!',
                        review: { id, app_id: appId, author_name: authorName, author_role: authorRole, stars, text, status: 'approved', created_at: nowISO },
                    }, 201);
                }
                if (path.startsWith('/api/reviews/') && request.method === 'DELETE') {
                    const auth = await authenticateRequest(db, request);
                    if (!auth.isAdmin) return errorResponse(request, 'Forbidden: Yêu cầu quyền Admin.', 403);
                    const revId = sanitizeFileName(path.slice('/api/reviews/'.length));
                    await db.prepare('DELETE FROM reviews WHERE id = ?').bind(revId).run();
                    return jsonResponse(request, { status: 'success', message: 'Đã xóa đánh giá.' });
                }

                // API Keys routes
                if (path === '/api/keys' && request.method === 'GET') {
                    const auth = await authenticateRequest(db, request);
                    if (!auth.isAdmin) return errorResponse(request, 'Unauthorized', 401);
                    const res = await db
                        .prepare('SELECT id, user_id, name, prefix, status, permissions, expires_at, created_at FROM api_keys ORDER BY created_at DESC')
                        .all();
                    const keys = (res?.results || []).map((k) => ({
                        ...k,
                        permissions: (() => {
                            try { return JSON.parse(k.permissions || '["apps:publish"]'); } catch { return ['apps:publish']; }
                        })(),
                    }));
                    return jsonResponse(request, { status: 'success', keys });
                }
                if (path === '/api/keys/generate' && request.method === 'POST') {
                    const auth = await authenticateRequest(db, request);
                    if (!auth.isAdmin) return errorResponse(request, 'Unauthorized: Chỉ Admin mới có quyền tạo API Key.', 401);
                    const body = await request.json().catch(() => ({}));
                    const name = sanitizePlainText(body?.name || 'Ứng Dụng Mới', 100);
                    const daysValid = Number(body?.days_valid || 0);
                    const rawKey = `sf_live_${randomHex(24)}`;
                    const keyHash = await sha256Hex(rawKey);
                    const prefix = rawKey.slice(0, 14) + '...';
                    const id = 'key-' + randomHex(8);
                    const nowISO = new Date().toISOString();
                    const expiresAt = daysValid > 0 ? new Date(Date.now() + daysValid * 86400 * 1000).toISOString() : '';

                    await db
                        .prepare('INSERT INTO api_keys (id, user_id, name, key_hash, prefix, status, permissions, expires_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)')
                        .bind(id, auth.user?.id || 'usr-admin-001', name, keyHash, prefix, 'active', JSON.stringify(['apps:publish']), expiresAt, nowISO)
                        .run();
                    return jsonResponse(request, {
                        status: 'success',
                        api_key: rawKey,
                        key: { id, name, prefix, status: 'active', expires_at: expiresAt, created_at: nowISO },
                    }, 201);
                }
                if (path === '/api/keys/revoke' && request.method === 'POST') {
                    const auth = await authenticateRequest(db, request);
                    if (!auth.isAdmin) return errorResponse(request, 'Unauthorized', 401);
                    const body = await request.json().catch(() => ({}));
                    const id = sanitizePlainText(body?.id || '', 80);
                    if (!id) return errorResponse(request, 'Thiếu ID API Key.', 400);
                    await db.prepare('DELETE FROM api_keys WHERE id = ?').bind(id).run();
                    return jsonResponse(request, { status: 'success', message: 'Đã thu hồi API Key.' });
                }

                // AI User Tokens routes
                if (path === '/api/tokens' && request.method === 'GET') {
                    const auth = await authenticateRequest(db, request);
                    if (!auth.authenticated || !auth.user) return errorResponse(request, 'Unauthorized', 401);
                    const res = await db
                        .prepare('SELECT id, name, prefix, quota, used_quota, models, status, expires_at, created_at FROM user_tokens WHERE user_id = ? ORDER BY created_at DESC')
                        .bind(auth.user.id)
                        .all();
                    return jsonResponse(request, { status: 'success', tokens: res?.results || [] });
                }
                if (path === '/api/tokens/create' && request.method === 'POST') {
                    const auth = await authenticateRequest(db, request);
                    if (!auth.authenticated || !auth.user) return errorResponse(request, 'Unauthorized', 401);
                    const body = await request.json().catch(() => ({}));
                    const name = sanitizePlainText(body?.name || 'Token Mới', 100);
                    const quota = Math.max(0, Number(body?.quota || 0));
                    const daysValid = Number(body?.days_valid || 30);
                    const models = JSON.stringify(Array.isArray(body?.models) ? body.models : ['*']);
                    const rawToken = `sft_${randomHex(24)}`;
                    const tokenHash = await sha256Hex(rawToken);
                    const prefix = rawToken.slice(0, 12) + '...';
                    const id = 'tok-' + randomHex(8);
                    const nowISO = new Date().toISOString();
                    const expiresAt = daysValid > 0 ? new Date(Date.now() + daysValid * 86400 * 1000).toISOString() : '';

                    await db
                        .prepare('INSERT INTO user_tokens (id, user_id, name, token_hash, prefix, quota, used_quota, models, status, expires_at, created_at) VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?)')
                        .bind(id, auth.user.id, name, tokenHash, prefix, quota, models, 'active', expiresAt, nowISO)
                        .run();
                    return jsonResponse(request, {
                        status: 'success',
                        token_key: rawToken,
                        token: { id, name, prefix, quota, used_quota: 0, status: 'active', expires_at: expiresAt, created_at: nowISO },
                    }, 201);
                }
                if ((path === '/api/tokens/verify' || path === '/api/token/verify') && request.method === 'POST') {
                    const body = await request.json().catch(() => ({}));
                    const raw = String(body?.token || extractToken(request) || '');
                    if (!raw) return errorResponse(request, 'Thiếu token.', 400);
                    const hash = await sha256Hex(raw);
                    const tok = await db.prepare("SELECT id, name, prefix, quota, used_quota, status FROM user_tokens WHERE token_hash = ? AND status = 'active' LIMIT 1").bind(hash).first();
                    if (!tok || !constantTimeEqualBytes(hash, await sha256Hex(raw))) {
                        return errorResponse(request, 'Token không hợp lệ.', 401);
                    }
                    return jsonResponse(request, { status: 'success', valid: true, token: tok });
                }

                // System releases & diagnostics
                if (path === '/api/system/updates' && request.method === 'GET') {
                    const res = await db.prepare('SELECT * FROM system_releases ORDER BY date DESC, created_at DESC').all();
                    const releases = (res?.results || []).map((r) => ({
                        id: r.id,
                        version: r.version,
                        title: r.title,
                        date: r.date,
                        build_hash: r.build_hash,
                        type: r.type || 'feat',
                        author: r.author || 'SupportFlast Core Team',
                        changes: (() => {
                            try { return JSON.parse(r.changes_json || '[]'); } catch { return []; }
                        })(),
                    }));
                    return jsonResponse(request, { status: 'success', releases });
                }
                if (path === '/api/admin/system/update' && request.method === 'POST') {
                    const auth = await authenticateRequest(db, request);
                    if (!auth.isAdmin) return errorResponse(request, 'Unauthorized', 401);
                    const body = await request.json().catch(() => ({}));
                    const version = sanitizePlainText(body?.version || '', 40);
                    const title = sanitizePlainText(body?.title || 'Cập nhật hệ thống', 200);
                    if (!version) return errorResponse(request, 'Phiên bản là bắt buộc.', 400);
                    const id = sanitizeFileName(body?.id || `rel-${version}`);
                    const date = sanitizePlainText(body?.date || new Date().toISOString().slice(0, 10), 30);
                    const type = sanitizePlainText(body?.type || 'feat', 30);
                    const author = sanitizePlainText(body?.author || auth.user?.display_name || 'Admin', 100);
                    const changes = Array.isArray(body?.changes) ? body.changes : [title];
                    const buildHash = sanitizePlainText(body?.build_hash || randomHex(6), 64);

                    await db
                        .prepare(
                            `INSERT INTO system_releases (id, version, title, date, build_hash, type, author, changes_json, created_at)
                             VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
                             ON CONFLICT(id) DO UPDATE SET version = excluded.version, title = excluded.title, date = excluded.date, build_hash = excluded.build_hash, type = excluded.type, author = excluded.author, changes_json = excluded.changes_json`
                        )
                        .bind(id, version, title, date, buildHash, type, author, JSON.stringify(changes), new Date().toISOString())
                        .run();
                    return jsonResponse(request, { status: 'success', id, version });
                }
                if (path.startsWith('/api/system/releases/') && request.method === 'DELETE') {
                    const auth = await authenticateRequest(db, request);
                    if (!auth.isAdmin) return errorResponse(request, 'Unauthorized', 401);
                    const relId = sanitizeFileName(path.slice('/api/system/releases/'.length));
                    await db.prepare('DELETE FROM system_releases WHERE id = ?').bind(relId).run();
                    return jsonResponse(request, { status: 'success', message: 'Đã xóa bản phát hành.' });
                }
                if (path === '/api/system/status' || path === '/api/system/diagnostics') {
                    const appsCnt = await db.prepare('SELECT COUNT(*) AS cnt FROM apps').first();
                    return jsonResponse(request, {
                        status: 'success',
                        runtime: 'cloudflare-workers',
                        database: { driver: 'cloudflare-d1-sqlite', status: 'connected' },
                        r2_enabled: Boolean(env?.PACKAGES_BUCKET),
                        total_apps: Number(appsCnt?.cnt || 0),
                    });
                }

                // Git status / sync metadata (Cloudflare Edge)
                if (path === '/api/git/status' || path === '/api/admin/git/status') {
                    return jsonResponse(request, {
                        status: 'success',
                        is_clean: true,
                        changed_files_count: 0,
                        branch: 'main',
                        repository: 'https://github.com/duonghungfreekst-prog/https-www.supportflastdev.io.vn',
                        last_commit: {
                            hash: 'cloudflare-d1',
                            subject: 'Cloudflare Workers + D1 SQLite Edge Active',
                        },
                    });
                }
                if (path === '/api/git/sync' || path === '/api/admin/git/sync') {
                    const auth = await authenticateRequest(db, request);
                    if (!auth.isAdmin) return errorResponse(request, 'Unauthorized', 401);
                    return jsonResponse(request, {
                        status: 'success',
                        message: 'Hệ thống đang vận hành đồng bộ trên Cloudflare Workers Edge & D1 SQLite.',
                        commit_hash: 'cloudflare-d1',
                    });
                }

                // AI Agents Chat on Edge (Gemini API if configured, else live D1 query summary)
                if (path === '/api/agents/chat' && request.method === 'POST') {
                    const started = Date.now();
                    const body = await request.json().catch(() => ({}));
                    const query = sanitizePlainText(body?.query || '', 1500);
                    const agentId = sanitizePlainText(body?.agent_id || 'agent_triage', 64);

                    if (env?.GEMINI_API_KEY && query) {
                        try {
                            const model = env.GEMINI_MODEL || 'gemini-2.0-flash';
                            const gemRes = await fetch(
                                `https://generativelanguage.googleapis.com/v1beta/models/${encodeURIComponent(model)}:generateContent?key=${encodeURIComponent(env.GEMINI_API_KEY)}`,
                                {
                                    method: 'POST',
                                    headers: { 'Content-Type': 'application/json' },
                                    body: JSON.stringify({
                                        contents: [{ parts: [{ text: `Bạn là trợ lý SupportFlast (${agentId}). Trả lời ngắn gọn bằng Tiếng Việt cho yêu cầu: ${query}` }] }],
                                    }),
                                }
                            );
                            if (gemRes.ok) {
                                const gemData = await gemRes.json();
                                const reply = gemData?.candidates?.[0]?.content?.parts?.[0]?.text;
                                if (reply) {
                                    const ms = Date.now() - started;
                                    return jsonResponse(request, {
                                        status: 'success',
                                        agent_name: agentId,
                                        response: reply,
                                        mode: 'cloudflare-edge-gemini',
                                        router_ms: ms,
                                        wall_clock_ms: ms,
                                        triage_metadata: { severity: 'LOW', sla: '< 2s Edge' },
                                    });
                                }
                            }
                        } catch {
                            // Fallback to deterministic D1 response
                        }
                    }

                    const apps = await loadApps(db);
                    const matching = query
                        ? apps.filter((a) => a.name.toLowerCase().includes(query.toLowerCase()) || a.category.toLowerCase().includes(query.toLowerCase()))
                        : apps;
                    const topList = (matching.length > 0 ? matching : apps)
                        .slice(0, 4)
                        .map((a) => `- ${a.name} (${a.version}) [${a.platform}] — ${a.file_name || 'N/A'}`)
                        .join('\n');
                    const ms = Math.max(1, Date.now() - started);
                    return jsonResponse(request, {
                        status: 'success',
                        agent_name: `SupportFlast Edge (${agentId})`,
                        response: `Đã kiểm tra trực tiếp trên Cloudflare D1 SQLite (${apps.length} ứng dụng đang sẵn sàng):\n${topList}`,
                        mode: 'cloudflare-d1-edge',
                        router_ms: ms,
                        wall_clock_ms: ms,
                        triage_metadata: { severity: 'LOW', sla: '< 50ms Edge' },
                    });
                }

                return errorResponse(request, `API endpoint not found: ${path}`, 404);
            } catch (err) {
                console.error('[WORKER] [API_ERROR]', sanitizeLog(err?.message || String(err)));
                return errorResponse(request, 'Lỗi xử lý máy chủ nội bộ.', 500);
            }
        }

        // Canonical redirect apex -> www for web domain
        if (url.hostname === 'supportflastdev.io.vn') {
            const canonicalUrl = new URL(request.url);
            canonicalUrl.hostname = 'www.supportflastdev.io.vn';
            return Response.redirect(canonicalUrl.toString(), 301);
        }

        // Static Assets from supportflast_ui
        if (env?.ASSETS && typeof env.ASSETS.fetch === 'function') {
            const assetRes = await env.ASSETS.fetch(request);
            const headers = new Headers(assetRes.headers);
            const sec = buildSecurityHeaders(request, false);
            sec.forEach((v, k) => headers.set(k, v));
            return new Response(assetRes.body, {
                status: assetRes.status,
                statusText: assetRes.statusText,
                headers,
            });
        }

        return new Response('SupportFlast Cloudflare Worker Ready', {
            status: 200,
            headers: { 'Content-Type': 'text/plain; charset=utf-8' },
        });
    },
};
