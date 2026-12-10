import test from 'node:test';
import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import { DatabaseSync } from 'node:sqlite';

import worker, { invalidateAppsCache } from './worker.mjs';
import { resetCachedRS256Keys } from './crypto_auth.mjs';
import { resetSeedInitState } from './seed_data.mjs';

function createD1Mock(sqliteDb) {
    class D1PreparedStatement {
        constructor(sql, args = []) {
            this.sql = sql;
            this.args = args;
        }
        bind(...params) {
            return new D1PreparedStatement(
                this.sql,
                params.map((p) => {
                    if (p === undefined) return null;
                    if (p instanceof ArrayBuffer) return new Uint8Array(p);
                    return p;
                })
            );
        }
        async first(colName) {
            const stmt = sqliteDb.prepare(this.sql);
            const row = stmt.get(...this.args);
            if (!row) return null;
            return colName ? row[colName] : { ...row };
        }
        async all() {
            const stmt = sqliteDb.prepare(this.sql);
            const rows = stmt.all(...this.args).map((r) => ({ ...r }));
            return { success: true, results: rows };
        }
        async run() {
            const stmt = sqliteDb.prepare(this.sql);
            const info = stmt.run(...this.args);
            return {
                success: true,
                meta: {
                    changes: Number(info.changes || 0),
                    last_row_id: Number(info.lastInsertRowid || 0),
                },
            };
        }
    }

    return {
        prepare(sql) {
            return new D1PreparedStatement(sql);
        },
        async batch(stmts) {
            sqliteDb.exec('BEGIN');
            try {
                const results = [];
                for (const s of stmts) {
                    const info = sqliteDb.prepare(s.sql).run(...s.args);
                    results.push({
                        success: true,
                        results: [],
                        meta: {
                            changes: Number(info.changes || 0),
                            last_row_id: Number(info.lastInsertRowid || 0),
                        },
                    });
                }
                sqliteDb.exec('COMMIT');
                return results;
            } catch (err) {
                sqliteDb.exec('ROLLBACK');
                throw err;
            }
        },
    };
}

function createTestEnv() {
    resetCachedRS256Keys();
    resetSeedInitState();
    invalidateAppsCache();
    const sqliteDb = new DatabaseSync(':memory:');
    const DB = createD1Mock(sqliteDb);
    const ASSETS = {
        async fetch(req) {
            const url = new URL(req.url);
            return new Response(`asset:${url.pathname}`, {
                status: 200,
                headers: { 'Content-Type': 'text/html; charset=utf-8' },
            });
        },
    };
    return { sqliteDb, env: { DB, ASSETS } };
}

async function callWorker(env, path, init = {}) {
    const req = new Request(`https://www.supportflastdev.io.vn${path}`, init);
    return worker.fetch(req, env);
}

test('Healthcheck & Honeypot guard', async () => {
    const { sqliteDb, env } = createTestEnv();
    try {
        const healthRes = await callWorker(env, '/api/health');
        assert.equal(healthRes.status, 200);
        const healthBody = await healthRes.json();
        assert.equal(healthBody.status, 'healthy');
        assert.equal(healthBody.database.driver, 'cloudflare-d1-sqlite');
        assert.equal(healthBody.database.status, 'connected');
        assert.equal(healthRes.headers.get('X-Content-Type-Options'), 'nosniff');
        assert.equal(healthRes.headers.get('X-Frame-Options'), 'DENY');

        const trapRes = await callWorker(env, '/.env');
        assert.equal(trapRes.status, 403);
        const secCount = sqliteDb.prepare("SELECT COUNT(*) AS cnt FROM security_events WHERE event_type = 'honeypot_access'").get();
        assert.equal(secCount.cnt, 1);
    } finally {
        sqliteDb.close();
    }
});

test('Auth: Brute-force lockout, RS256 JWT login, /me, public-key & logout revocation', async () => {
    const { sqliteDb, env } = createTestEnv();
    try {
        for (let i = 0; i < 4; i++) {
            const badRes = await callWorker(env, '/api/auth/login', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json', 'CF-Connecting-IP': '203.0.113.10' },
                body: JSON.stringify({ username: 'admin', password: 'WrongPassword!' }),
            });
            assert.equal(badRes.status, 401);
        }

        const lockRes = await callWorker(env, '/api/auth/login', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json', 'CF-Connecting-IP': '203.0.113.10' },
            body: JSON.stringify({ username: 'admin', password: 'WrongPassword!' }),
        });
        assert.equal(lockRes.status, 429);

        const loginRes = await callWorker(env, '/api/auth/login', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json', 'CF-Connecting-IP': '203.0.113.20' },
            body: JSON.stringify({ username: 'admin', password: 'Admin@2026!SupportFlast' }),
        });
        assert.equal(loginRes.status, 200);
        const loginData = await loginRes.json();
        assert.equal(loginData.status, 'success');
        assert.equal(loginData.user.role, 'admin');
        assert.ok(loginData.token && loginData.token.split('.').length === 3);

        const headerObj = JSON.parse(Buffer.from(loginData.token.split('.')[0], 'base64url').toString('utf8'));
        assert.equal(headerObj.alg, 'RS256');

        const meRes = await callWorker(env, '/api/auth/me', {
            headers: { Authorization: `Bearer ${loginData.token}` },
        });
        assert.equal(meRes.status, 200);
        const meData = await meRes.json();
        assert.equal(meData.user.username, 'admin');

        const pkRes = await callWorker(env, '/api/auth/public-key');
        assert.equal(pkRes.status, 200);
        const pkPem = await pkRes.text();
        assert.ok(pkPem.includes('BEGIN PUBLIC KEY'));

        const logoutRes = await callWorker(env, '/api/auth/logout', {
            method: 'POST',
            headers: { Authorization: `Bearer ${loginData.token}` },
        });
        assert.equal(logoutRes.status, 200);

        const afterLogoutMe = await callWorker(env, '/api/auth/me', {
            headers: { Authorization: `Bearer ${loginData.token}` },
        });
        assert.equal(afterLogoutMe.status, 401);
    } finally {
        sqliteDb.close();
    }
});

test('Apps: Multipart 1.3MB .apk upload -> D1 chunks -> Byte-for-Byte download -> Magic Bytes block -> Update & Delete', async () => {
    const { sqliteDb, env } = createTestEnv();
    try {
        const loginRes = await callWorker(env, '/api/auth/login', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ username: 'admin', password: 'Admin@2026!SupportFlast' }),
        });
        const { token } = await loginRes.json();

        // Build deterministic 1.3MB synthetic APK (ZIP magic header PK\x03\x04)
        const totalSize = 1363148;
        const apkBytes = new Uint8Array(totalSize);
        apkBytes.set([0x50, 0x4b, 0x03, 0x04], 0);
        for (let i = 4; i < totalSize; i++) {
            apkBytes[i] = (i * 31 + 7) & 0xff;
        }
        const expectedSha = crypto.createHash('sha256').update(apkBytes).digest('hex');

        const form = new FormData();
        form.append('id', 'APP-APK-TEST');
        form.append('name', 'Thông Báo Số Dư');
        form.append('version', 'v1.0.0');
        form.append('platform', 'Android');
        form.append('author', 'mh');
        form.append('package', new Blob([apkBytes], { type: 'application/vnd.android.package-archive' }), 'thong-bao-so-du.apk');

        const pubRes = await callWorker(env, '/api/apps/publish', {
            method: 'POST',
            headers: { Authorization: `Bearer ${token}` },
            body: form,
        });
        assert.equal(pubRes.status, 201);
        const pubData = await pubRes.json();
        assert.equal(pubData.status, 'success');
        assert.equal(pubData.app.storage_mode, 'd1');
        assert.equal(pubData.app.size_bytes, totalSize);
        assert.equal(pubData.app.sha256, expectedSha);

        // Verify downloaded binary matches byte-for-byte
        const dlRes = await callWorker(env, '/api/apps/download/APP-APK-TEST');
        assert.equal(dlRes.status, 200);
        assert.equal(Number(dlRes.headers.get('Content-Length')), totalSize);
        assert.ok((dlRes.headers.get('Content-Disposition') || '').includes('thong-bao-so-du.apk'));
        const dlBuf = new Uint8Array(await dlRes.arrayBuffer());
        assert.equal(dlBuf.byteLength, totalSize);
        const dlSha = crypto.createHash('sha256').update(dlBuf).digest('hex');
        assert.equal(dlSha, expectedSha);

        // Block fake .apk containing PHP script
        const fakeForm = new FormData();
        fakeForm.append('name', 'Fake App');
        fakeForm.append('version', 'v1.0.0');
        fakeForm.append('package', new Blob([Buffer.from('<?php system($_GET["c"]); ?>')], { type: 'application/octet-stream' }), 'evil.apk');
        const badUpload = await callWorker(env, '/api/apps/publish', {
            method: 'POST',
            headers: { Authorization: `Bearer ${token}` },
            body: fakeForm,
        });
        assert.equal(badUpload.status, 400);

        // Update metadata without wiping D1 package chunks
        const updRes = await callWorker(env, '/api/apps/update', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${token}` },
            body: JSON.stringify({
                id: 'APP-APK-TEST',
                name: 'Thông Báo Số Dư Pro',
                version: 'v1.0.1',
                icon: '💳',
            }),
        });
        assert.equal(updRes.status, 200);
        const updData = await updRes.json();
        assert.equal(updData.app.name, 'Thông Báo Số Dư Pro');
        assert.equal(updData.app.storage_mode, 'd1');

        // Delete removes both app metadata and chunks
        const delRes = await callWorker(env, '/api/apps/delete?id=APP-APK-TEST', {
            method: 'DELETE',
            headers: { Authorization: `Bearer ${token}` },
        });
        assert.equal(delRes.status, 200);
        const remainingChunks = sqliteDb.prepare("SELECT COUNT(*) AS cnt FROM app_package_chunks WHERE app_id = 'APP-APK-TEST'").get();
        assert.equal(remainingChunks.cnt, 0);
    } finally {
        sqliteDb.close();
    }
});

test('Reviews & API Keys lifecycle', async () => {
    const { sqliteDb, env } = createTestEnv();
    try {
        const loginRes = await callWorker(env, '/api/auth/login', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ username: 'admin', password: 'Admin@2026!SupportFlast' }),
        });
        const { token } = await loginRes.json();

        // Create & list & delete review
        const revPost = await callWorker(env, '/api/reviews', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
                author_name: 'Người dùng thử',
                author_role: 'Developer',
                stars: 5,
                text: 'Ứng dụng chạy mượt trên Cloudflare!<script>alert(1)</script>',
            }),
        });
        assert.equal(revPost.status, 201);
        const revData = await revPost.json();
        assert.ok(!revData.review.text.includes('<script>'));

        const revGet = await callWorker(env, '/api/reviews');
        assert.equal(revGet.status, 200);
        const revList = await revGet.json();
        assert.equal(revList.total_reviews, 1);
        assert.equal(revList.average_stars, 5);

        const revDel = await callWorker(env, `/api/reviews/${revData.review.id}`, {
            method: 'DELETE',
            headers: { Authorization: `Bearer ${token}` },
        });
        assert.equal(revDel.status, 200);

        // Generate API Key, publish app via API Key, then revoke key
        const genRes = await callWorker(env, '/api/keys/generate', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${token}` },
            body: JSON.stringify({ name: 'CI Pipeline', days_valid: 30 }),
        });
        assert.equal(genRes.status, 201);
        const genData = await genRes.json();
        assert.ok(genData.api_key.startsWith('sf_live_'));

        const apiPubRes = await callWorker(env, '/api/apps/publish', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json', 'X-API-Key': genData.api_key },
            body: JSON.stringify({
                id: 'APP-CLI-01',
                name: 'CLI Tool',
                version: 'v1.0.0',
                download_url: 'https://example.com/cli.zip',
            }),
        });
        assert.equal(apiPubRes.status, 201);

        const revkRes = await callWorker(env, '/api/keys/revoke', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${token}` },
            body: JSON.stringify({ id: genData.key.id }),
        });
        assert.equal(revkRes.status, 200);

        const rejectedPub = await callWorker(env, '/api/apps/publish', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json', 'X-API-Key': genData.api_key },
            body: JSON.stringify({ name: 'After Revoke', version: 'v1.0.0' }),
        });
        assert.equal(rejectedPub.status, 401);
    } finally {
        sqliteDb.close();
    }
});
