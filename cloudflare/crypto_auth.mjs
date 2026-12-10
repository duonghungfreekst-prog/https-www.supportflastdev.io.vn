/**
 * Security, Asymmetric JWT (RS256), PBKDF2 Password Hashing,
 * Constant-Time Comparisons & Input/Magic-Bytes Validation for Cloudflare Workers.
 */

const textEncoder = new TextEncoder();
const textDecoder = new TextDecoder();

export const ALLOWED_PACKAGE_EXTS = new Set([
    '.exe', '.zip', '.msix', '.dmg', '.deb', '.apk',
    '.appx', '.msi', '.pkg', '.tar', '.gz', '.rpm',
]);

let cachedRS256Keys = null;

export function resetCachedRS256Keys() {
    cachedRS256Keys = null;
}

function bytesToBase64(bytes) {
    let binary = '';
    const chunkSize = 0x8000;
    for (let i = 0; i < bytes.length; i += chunkSize) {
        binary += String.fromCharCode(...bytes.subarray(i, i + chunkSize));
    }
    return btoa(binary);
}

function base64ToBytes(b64) {
    const binary = atob(b64);
    const out = new Uint8Array(binary.length);
    for (let i = 0; i < binary.length; i++) {
        out[i] = binary.charCodeAt(i);
    }
    return out;
}

export function base64UrlEncodeBytes(bytes) {
    return bytesToBase64(bytes).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/g, '');
}

export function base64UrlEncodeJSON(obj) {
    return base64UrlEncodeBytes(textEncoder.encode(JSON.stringify(obj)));
}

export function base64UrlDecodeBytes(str) {
    const padded = str.replace(/-/g, '+').replace(/_/g, '/') + '==='.slice((str.length + 3) % 4);
    return base64ToBytes(padded);
}

export function bytesToHex(bytes) {
    let hex = '';
    for (let i = 0; i < bytes.length; i++) {
        hex += bytes[i].toString(16).padStart(2, '0');
    }
    return hex;
}

export function randomHex(byteLen = 16) {
    const buf = new Uint8Array(byteLen);
    crypto.getRandomValues(buf);
    return bytesToHex(buf);
}

export function toUint8Array(raw) {
    if (!raw) return new Uint8Array(0);
    if (raw instanceof Uint8Array) return raw;
    if (raw instanceof ArrayBuffer) return new Uint8Array(raw);
    if (ArrayBuffer.isView(raw)) return new Uint8Array(raw.buffer, raw.byteOffset, raw.byteLength);
    if (Array.isArray(raw)) return new Uint8Array(raw);
    if (typeof raw === 'string') return textEncoder.encode(raw);
    return new Uint8Array(0);
}

export async function sha256Hex(input) {
    const data = typeof input === 'string' ? textEncoder.encode(input) : toUint8Array(input);
    const digest = await crypto.subtle.digest('SHA-256', data);
    return bytesToHex(new Uint8Array(digest));
}

export function constantTimeEqualBytes(a, b) {
    const left = toUint8Array(a);
    const right = toUint8Array(b);
    if (left.length !== right.length) {
        return false;
    }
    if (typeof crypto.subtle.timingSafeEqual === 'function') {
        return crypto.subtle.timingSafeEqual(left, right);
    }
    let diff = 0;
    for (let i = 0; i < left.length; i++) {
        diff |= left[i] ^ right[i];
    }
    return diff === 0;
}

export async function hashPasswordPBKDF2(password) {
    const iterations = 100000;
    const salt = new Uint8Array(16);
    crypto.getRandomValues(salt);
    const keyMaterial = await crypto.subtle.importKey(
        'raw',
        textEncoder.encode(password),
        'PBKDF2',
        false,
        ['deriveBits']
    );
    const derived = await crypto.subtle.deriveBits(
        { name: 'PBKDF2', hash: 'SHA-256', salt, iterations },
        keyMaterial,
        256
    );
    return `pbkdf2_sha256$${iterations}$${bytesToHex(salt)}$${bytesToHex(new Uint8Array(derived))}`;
}

function hexToBytes(hex) {
    if (!hex || hex.length % 2 !== 0) return new Uint8Array(0);
    const out = new Uint8Array(hex.length / 2);
    for (let i = 0; i < out.length; i++) {
        out[i] = parseInt(hex.slice(i * 2, i * 2 + 2), 16);
    }
    return out;
}

export async function verifyPasswordPBKDF2(password, storedHash) {
    if (typeof storedHash !== 'string' || !storedHash.startsWith('pbkdf2_sha256$')) {
        return false;
    }
    const parts = storedHash.split('$');
    if (parts.length !== 4) return false;
    const iterations = parseInt(parts[1], 10);
    if (!Number.isFinite(iterations) || iterations < 10000) return false;
    const salt = hexToBytes(parts[2]);
    const expected = hexToBytes(parts[3]);
    if (salt.length === 0 || expected.length === 0) return false;

    const keyMaterial = await crypto.subtle.importKey(
        'raw',
        textEncoder.encode(password),
        'PBKDF2',
        false,
        ['deriveBits']
    );
    const derived = await crypto.subtle.deriveBits(
        { name: 'PBKDF2', hash: 'SHA-256', salt, iterations },
        keyMaterial,
        expected.length * 8
    );
    return constantTimeEqualBytes(new Uint8Array(derived), expected);
}

function formatSpkiPem(spkiBuffer) {
    const b64 = bytesToBase64(new Uint8Array(spkiBuffer));
    const lines = b64.match(/.{1,64}/g) || [];
    return `-----BEGIN PUBLIC KEY-----\n${lines.join('\n')}\n-----END PUBLIC KEY-----\n`;
}

export async function getOrCreateRS256Keys(db) {
    if (cachedRS256Keys) {
        return cachedRS256Keys;
    }

    const readKeysFromDB = async () => {
        const rows = await db
            .prepare("SELECT key, value FROM system_kv WHERE key IN ('jwt_rs256_private_jwk', 'jwt_rs256_public_jwk', 'jwt_rs256_public_pem')")
            .all();
        const map = {};
        for (const r of rows?.results || []) {
            map[r.key] = r.value;
        }
        if (map.jwt_rs256_private_jwk && map.jwt_rs256_public_jwk && map.jwt_rs256_public_pem) {
            const privateKey = await crypto.subtle.importKey(
                'jwk',
                JSON.parse(map.jwt_rs256_private_jwk),
                { name: 'RSASSA-PKCS1-v1_5', hash: 'SHA-256' },
                false,
                ['sign']
            );
            const publicKey = await crypto.subtle.importKey(
                'jwk',
                JSON.parse(map.jwt_rs256_public_jwk),
                { name: 'RSASSA-PKCS1-v1_5', hash: 'SHA-256' },
                false,
                ['verify']
            );
            return { privateKey, publicKey, publicPem: map.jwt_rs256_public_pem };
        }
        return null;
    };

    const existing = await readKeysFromDB();
    if (existing) {
        cachedRS256Keys = existing;
        return existing;
    }

    const generated = await crypto.subtle.generateKey(
        {
            name: 'RSASSA-PKCS1-v1_5',
            modulusLength: 2048,
            publicExponent: new Uint8Array([1, 0, 1]),
            hash: 'SHA-256',
        },
        true,
        ['sign', 'verify']
    );

    const privJwk = await crypto.subtle.exportKey('jwk', generated.privateKey);
    const pubJwk = await crypto.subtle.exportKey('jwk', generated.publicKey);
    const spki = await crypto.subtle.exportKey('spki', generated.publicKey);
    const pubPem = formatSpkiPem(spki);
    const now = new Date().toISOString();

    await db.batch([
        db.prepare('INSERT OR IGNORE INTO system_kv (key, value, updated_at) VALUES (?, ?, ?)').bind('jwt_rs256_private_jwk', JSON.stringify(privJwk), now),
        db.prepare('INSERT OR IGNORE INTO system_kv (key, value, updated_at) VALUES (?, ?, ?)').bind('jwt_rs256_public_jwk', JSON.stringify(pubJwk), now),
        db.prepare('INSERT OR IGNORE INTO system_kv (key, value, updated_at) VALUES (?, ?, ?)').bind('jwt_rs256_public_pem', pubPem, now),
    ]);

    const confirmed = await readKeysFromDB();
    cachedRS256Keys = confirmed || {
        privateKey: generated.privateKey,
        publicKey: generated.publicKey,
        publicPem: pubPem,
    };
    return cachedRS256Keys;
}

export async function signRS256JWT(payload, privateKey, ttlSeconds = 7 * 86400) {
    const nowSec = Math.floor(Date.now() / 1000);
    const claims = {
        ...payload,
        iat: nowSec,
        exp: nowSec + ttlSeconds,
        jti: randomHex(12),
    };
    const headerPart = base64UrlEncodeJSON({ alg: 'RS256', typ: 'JWT' });
    const payloadPart = base64UrlEncodeJSON(claims);
    const signingInput = `${headerPart}.${payloadPart}`;
    const sigBuf = await crypto.subtle.sign(
        'RSASSA-PKCS1-v1_5',
        privateKey,
        textEncoder.encode(signingInput)
    );
    return `${signingInput}.${base64UrlEncodeBytes(new Uint8Array(sigBuf))}`;
}

export async function verifyRS256JWT(token, publicKey) {
    if (typeof token !== 'string') return null;
    const parts = token.split('.');
    if (parts.length !== 3) return null;
    try {
        const header = JSON.parse(textDecoder.decode(base64UrlDecodeBytes(parts[0])));
        if (!header || header.alg !== 'RS256') return null;

        const sigBytes = base64UrlDecodeBytes(parts[2]);
        const valid = await crypto.subtle.verify(
            'RSASSA-PKCS1-v1_5',
            publicKey,
            sigBytes,
            textEncoder.encode(`${parts[0]}.${parts[1]}`)
        );
        if (!valid) return null;

        const claims = JSON.parse(textDecoder.decode(base64UrlDecodeBytes(parts[1])));
        const nowSec = Math.floor(Date.now() / 1000);
        if (typeof claims.exp !== 'number' || claims.exp <= nowSec) {
            return null;
        }
        return claims;
    } catch {
        return null;
    }
}

export function sanitizeLog(str) {
    return String(str ?? '').replace(/[\r\n\x00]/g, '');
}

export function sanitizePlainText(str, maxLen = 4000) {
    return String(str ?? '')
        .replace(/\x00/g, '')
        .replace(/<script\b[^>]*>[\s\S]*?<\/script>/gi, '')
        .trim()
        .slice(0, maxLen);
}

export function sanitizeFileName(name) {
    const normalized = String(name ?? '').replace(/\\/g, '/').split('/').pop() || '';
    const cleaned = normalized.replace(/\.\./g, '').replace(/[\x00-\x1f\r\n"<>|?*]/g, '').trim();
    return cleaned === '.' ? '' : cleaned;
}

export function hasPrefix(bytes, seq) {
    if (bytes.length < seq.length) return false;
    for (let i = 0; i < seq.length; i++) {
        if (bytes[i] !== seq[i]) return false;
    }
    return true;
}

export function isValidPackageMagicBytes(ext, first512) {
    const data = toUint8Array(first512);
    if (data.length < 4) return false;

    const sampleLen = Math.min(data.length, 256);
    const lowerSample = textDecoder.decode(data.subarray(0, sampleLen)).toLowerCase();
    if (
        lowerSample.includes('<?php') ||
        lowerSample.includes('<script') ||
        lowerSample.startsWith('#!/bin/') ||
        lowerSample.startsWith('#!/usr/bin/') ||
        lowerSample.includes('eval(')
    ) {
        return false;
    }

    switch (ext) {
        case '.zip':
        case '.msix':
        case '.apk':
        case '.appx':
            return (
                hasPrefix(data, [0x50, 0x4b, 0x03, 0x04]) ||
                hasPrefix(data, [0x50, 0x4b, 0x05, 0x06]) ||
                hasPrefix(data, [0x50, 0x4b, 0x07, 0x08])
            );
        case '.exe':
            return hasPrefix(data, [0x4d, 0x5a]);
        case '.msi':
            return hasPrefix(data, [0xd0, 0xcf, 0x11, 0xe0]) || hasPrefix(data, [0x4d, 0x5a]);
        case '.gz':
            return hasPrefix(data, [0x1f, 0x8b]);
        case '.tar':
            return true;
        case '.deb':
            return hasPrefix(data, [0x21, 0x3c, 0x61, 0x72, 0x63, 0x68, 0x3e, 0x0a]);
        case '.rpm':
            return hasPrefix(data, [0xed, 0xab, 0xee, 0xdb]);
        case '.dmg':
        case '.pkg':
            return (
                hasPrefix(data, [0x78, 0x61, 0x72, 0x21]) ||
                hasPrefix(data, [0x1f, 0x8b]) ||
                hasPrefix(data, [0x50, 0x4b, 0x03, 0x04]) ||
                hasPrefix(data, [0x48, 0x2b]) ||
                hasPrefix(data, [0x6b, 0x6f, 0x6c, 0x79])
            );
        default:
            return false;
    }
}
