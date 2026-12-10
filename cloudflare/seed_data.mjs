import { hashPasswordPBKDF2, verifyPasswordPBKDF2 } from './crypto_auth.mjs';

const SCHEMA_STATEMENTS = [
    `CREATE TABLE IF NOT EXISTS system_kv (
        key TEXT PRIMARY KEY,
        value TEXT NOT NULL,
        updated_at TEXT
    )`,
    `CREATE TABLE IF NOT EXISTS users (
        id TEXT PRIMARY KEY,
        username TEXT UNIQUE NOT NULL,
        email TEXT UNIQUE NOT NULL,
        password_hash TEXT NOT NULL,
        security_pin_hash TEXT DEFAULT '',
        display_name TEXT,
        role TEXT NOT NULL DEFAULT 'user',
        avatar TEXT,
        is_active INTEGER DEFAULT 1,
        created_at TEXT,
        updated_at TEXT,
        last_login TEXT
    )`,
    `CREATE INDEX IF NOT EXISTS idx_users_username ON users(username)`,
    `CREATE INDEX IF NOT EXISTS idx_users_email ON users(email)`,
    `CREATE INDEX IF NOT EXISTS idx_users_role ON users(role)`,
    `CREATE TABLE IF NOT EXISTS apps (
        id TEXT PRIMARY KEY,
        name TEXT NOT NULL,
        version TEXT NOT NULL,
        platform TEXT,
        category TEXT,
        "desc" TEXT,
        icon TEXT DEFAULT '🚀',
        file_name TEXT,
        size_bytes INTEGER DEFAULT 0,
        size_formatted TEXT,
        sha256 TEXT,
        author TEXT,
        downloads INTEGER DEFAULT 0,
        status TEXT DEFAULT 'published',
        published_at TEXT,
        download_url TEXT,
        video_url TEXT,
        guide TEXT,
        storage_mode TEXT DEFAULT 'none',
        user_id TEXT
    )`,
    `CREATE INDEX IF NOT EXISTS idx_apps_status ON apps(status)`,
    `CREATE INDEX IF NOT EXISTS idx_apps_category ON apps(category)`,
    `CREATE INDEX IF NOT EXISTS idx_apps_platform ON apps(platform)`,
    `CREATE INDEX IF NOT EXISTS idx_apps_published_at ON apps(published_at)`,
    `CREATE TABLE IF NOT EXISTS app_package_chunks (
        app_id TEXT NOT NULL,
        chunk_index INTEGER NOT NULL,
        data BLOB NOT NULL,
        byte_length INTEGER NOT NULL,
        PRIMARY KEY (app_id, chunk_index)
    )`,
    `CREATE TABLE IF NOT EXISTS api_keys (
        id TEXT PRIMARY KEY,
        user_id TEXT,
        name TEXT,
        key_hash TEXT UNIQUE NOT NULL,
        prefix TEXT,
        status TEXT DEFAULT 'active',
        permissions TEXT,
        expires_at TEXT,
        created_at TEXT
    )`,
    `CREATE INDEX IF NOT EXISTS idx_api_keys_key_hash ON api_keys(key_hash)`,
    `CREATE INDEX IF NOT EXISTS idx_api_keys_status ON api_keys(status)`,
    `CREATE TABLE IF NOT EXISTS user_tokens (
        id TEXT PRIMARY KEY,
        user_id TEXT,
        name TEXT,
        token_hash TEXT UNIQUE NOT NULL,
        prefix TEXT,
        quota INTEGER DEFAULT 0,
        used_quota INTEGER DEFAULT 0,
        models TEXT DEFAULT '["*"]',
        status TEXT DEFAULT 'active',
        expires_at TEXT,
        created_at TEXT
    )`,
    `CREATE INDEX IF NOT EXISTS idx_user_tokens_user_id ON user_tokens(user_id)`,
    `CREATE INDEX IF NOT EXISTS idx_user_tokens_token_hash ON user_tokens(token_hash)`,
    `CREATE TABLE IF NOT EXISTS reviews (
        id TEXT PRIMARY KEY,
        app_id TEXT,
        user_id TEXT,
        author_name TEXT NOT NULL,
        author_role TEXT,
        stars INTEGER NOT NULL,
        text TEXT NOT NULL,
        status TEXT DEFAULT 'approved',
        created_at TEXT
    )`,
    `CREATE INDEX IF NOT EXISTS idx_reviews_app_id ON reviews(app_id)`,
    `CREATE INDEX IF NOT EXISTS idx_reviews_created_at ON reviews(created_at)`,
    `CREATE TABLE IF NOT EXISTS system_releases (
        id TEXT PRIMARY KEY,
        version TEXT NOT NULL,
        title TEXT,
        date TEXT,
        build_hash TEXT,
        type TEXT DEFAULT 'feat',
        author TEXT,
        changes_json TEXT,
        created_at TEXT
    )`,
    `CREATE INDEX IF NOT EXISTS idx_system_releases_date ON system_releases(date)`,
    `CREATE TABLE IF NOT EXISTS revoked_tokens (
        token_hash TEXT PRIMARY KEY,
        expires_at TEXT NOT NULL,
        revoked_at TEXT NOT NULL
    )`,
    `CREATE INDEX IF NOT EXISTS idx_revoked_tokens_expires ON revoked_tokens(expires_at)`,
    `CREATE TABLE IF NOT EXISTS login_attempts (
        ip_address TEXT PRIMARY KEY,
        fail_count INTEGER DEFAULT 0,
        locked_until TEXT,
        updated_at TEXT
    )`,
    `CREATE TABLE IF NOT EXISTS audit_logs (
        id TEXT PRIMARY KEY,
        user_id TEXT,
        action TEXT NOT NULL,
        ip_address TEXT,
        user_agent TEXT,
        details TEXT,
        created_at TEXT
    )`,
    `CREATE INDEX IF NOT EXISTS idx_audit_logs_created_at ON audit_logs(created_at)`,
    `CREATE TABLE IF NOT EXISTS security_events (
        id TEXT PRIMARY KEY,
        event_type TEXT NOT NULL,
        ip_address TEXT NOT NULL,
        severity TEXT DEFAULT 'warning',
        details TEXT,
        blocked_until TEXT,
        created_at TEXT
    )`,
    `CREATE INDEX IF NOT EXISTS idx_security_events_created_at ON security_events(created_at)`,
];

export const DEFAULT_OFFICIAL_APPS = [
    {
        id: 'APP-4964',
        name: 'DMH Tools Enterprise Suite',
        version: 'v1.2.0',
        platform: 'Windows 10 / 11 (x64)',
        category: 'Tiện Ích Hệ Thống, Bản Quyền & Y Tế',
        desc: 'Bộ công cụ toàn diện: Kích hoạt & Quản lý Bản Quyền Windows/Office (Online, OEM BIOS, CID), 41 Fixes lỗi Windows chuyên sâu (Driver, Spooler, LAN 0x11b, SFC/DISM), Sao lưu & trích xuất Driver PnP DriverStore, Cứu hộ Máy in LAN và Trợ lý Gọi Bệnh Nhân TTS, Nội soi AI 4K.',
        icon: '🛠️',
        file_name: 'DMH_Tools_Setup_1.2.0_Slim.exe',
        size_bytes: 160940485,
        size_formatted: '153.5 MB',
        sha256: '30c90587ea2980832aba40b9fecc07f8f9f5be3a0fcb3190602437078347310a',
        author: 'Dương Mạnh Hùng (DMH Tech)',
        downloads: 1280,
        status: 'published',
        published_at: '2026-10-09 09:00:00',
        download_url: '/api/apps/download/APP-4964',
        video_url: 'https://www.youtube.com/watch?v=dQw4w9WgXcQ',
        guide: 'Cẩm nang hướng dẫn chuyên sâu 15 chương thực chiến DMH Tools Enterprise Suite.',
        storage_mode: 'none',
        user_id: 'usr-admin-001',
    },
    {
        id: 'APP-7290',
        name: 'AI Equalizer Pro & Audio Processor',
        version: 'v2.2.0',
        platform: 'Android 8.0+ & Web Audio HUD',
        category: 'Âm Thanh & Đa Phương Tiện',
        desc: 'Hệ thống Equalizer AI v2.2 Maximum Enhanced: Tự động kích hoạt lọc 100% âm thanh toàn máy (YouTube, TikTok, Spotify, Chrome, Game), cấp quyền 1-chạm không cần PC, thuật toán chống vỡ tiếng Anti-Clipping, phổ sóng FFT Spectrum Neon thời gian thực, lưu cấu hình vĩnh viễn và chạy ngầm siêu ổn định.',
        icon: '🎛️',
        file_name: 'APP-7290_AIEqualizerPro_v2.2.0_FullPackage.zip',
        size_bytes: 11398169,
        size_formatted: '10.9 MB',
        sha256: 'e9acfa8fbae9a64a59601db3980284aa1156fd6fcf5938c609c6a00bb8c332f6',
        author: 'Dương Mạnh Hùng (DMH Tech & Antigravity)',
        downloads: 968,
        status: 'published',
        published_at: '2026-10-14 08:00:00',
        download_url: '/api/apps/download/APP-7290',
        video_url: 'https://www.youtube.com/watch?v=dQw4w9WgXcQ',
        guide: 'Hướng dẫn cấu hình âm thanh vòm 3D, tự động lọc âm toàn hệ thống Android và trải nghiệm Web Audio HUD.',
        storage_mode: 'none',
        user_id: 'usr-admin-001',
    },
    {
        id: 'APP-3820',
        name: 'Smart Alarm Clock Pro & Daily Assistant',
        version: 'v1.2.0',
        platform: 'Windows 10/11 & Android',
        category: 'Năng Suất & Tiện Ích Hàng Ngày',
        desc: 'Đồng hồ báo thức thông minh kết hợp trợ lý AI nhắc lịch, đồng bộ chuông báo tùy biến, dự báo thời tiết và nhắc nhở nhiệm vụ thông minh không làm phiền.',
        icon: '⏰',
        file_name: 'SmartAlarmClock_Setup_1.2.0.exe',
        size_bytes: 16148070,
        size_formatted: '15.4 MB',
        sha256: 'ef2d127de37b942baad06145e54b0c619a1f22327b2ebbcfbec78f5564afe39d',
        author: 'SupportFlast Core Team',
        downloads: 432,
        status: 'published',
        published_at: '2026-10-01 14:00:00',
        download_url: '/api/apps/download/APP-3820',
        video_url: '',
        guide: 'Hướng dẫn cài đặt chuông báo và đồng bộ lịch trình.',
        storage_mode: 'none',
        user_id: 'usr-admin-001',
    },
    {
        id: 'APP-5192',
        name: 'Balance Notify & USB Bridge Suite',
        version: 'v1.0.5',
        platform: 'Windows (x64) & Android',
        category: 'Cầu Nối Thiết Bị & Quản Trị Hệ Thống',
        desc: 'Công cụ cầu nối phần cứng USB tốc độ cao, giám sát trạng thái truyền dữ liệu thời gian thực và thông báo số dư biến động tài khoản tức thì bảo mật hai lớp.',
        icon: '⚡',
        file_name: 'BalanceNotify_USBBridge_1.0.5.zip',
        size_bytes: 8598323,
        size_formatted: '8.2 MB',
        sha256: '5e884898da28047151d0e56f8dc6292773603d0d6aabbdd62a11ef721d1542d8',
        author: 'SupportFlast Engineering',
        downloads: 618,
        status: 'published',
        published_at: '2026-10-02 09:15:00',
        download_url: '/api/apps/download/APP-5192',
        video_url: '',
        guide: 'Hướng dẫn kết nối phần cứng USB và cấu hình webhook thông báo an toàn.',
        storage_mode: 'none',
        user_id: 'usr-admin-001',
    },
];

export const DEFAULT_SYSTEM_RELEASES = [
    {
        id: 'rel-eq-2.2.0',
        version: 'v2.2.0',
        title: 'AI Equalizer Pro v2.2: Tự Động Lọc Toàn Bộ Âm Thanh & Chống Vỡ Tiếng Anti-Clipping',
        date: '2026-10-14',
        type: 'feat',
        author: 'Dương Mạnh Hùng (DMH Tech & Antigravity)',
        build_hash: 'e9acfa8fbae9a64a59601db3980284aa1156fd6fcf5938c609c6a00bb8c332f6',
        changes: [
            '[feat] Tự động kích hoạt lọc âm thanh toàn bộ ứng dụng điện thoại (YouTube, TikTok, Spotify, Game...) ngay khi mở app',
            '[feat] Cấp quyền 1-chạm trực tiếp trên màn hình điện thoại (In-app Permission), loại bỏ hoàn toàn việc cắm cáp USB hay chạy lệnh ADB',
            '[feat] Tích hợp thuật toán Anti-Clipping Auto Headroom Protection, triệt tiêu hoàn toàn hiện tượng vỡ tiếng/rè âm khi boost cực đại',
            '[feat] Bổ sung biểu đồ phổ sóng âm thanh thời gian thực (Real-time FFT Spectrum Visualizer) 28 cột màu Gradient Neon',
            '[feat] Lưu trữ và khôi phục vĩnh viễn 100% thiết lập người dùng qua SharedPreferences Persistence kèm Highlight Preset',
            '[perf] Smart WakeLock tự động gia hạn khi phát nhạc và cơ chế tự hồi sinh Foreground Service chống tắt ngầm',
        ],
    },
    {
        id: 'rel-dmh-1.2.0',
        version: 'v1.2.0',
        title: 'DMH Tools v1.2.0: Tự Động Kích Hoạt Bộ Cài & Cập Nhật Trực Quan',
        date: '2026-10-09',
        type: 'feat',
        author: 'Dương Mạnh Hùng (DMH Tech)',
        build_hash: '30c90587ea2980832aba40b9fecc07f8f9f5be3a0fcb3190602437078347310a',
        changes: [
            '[fix] Tự động kích hoạt bộ cài đặt độc lập (Detached Script Launcher + UAC RunAs), khắc phục triệt để lỗi không tự chạy cài mà phải cài bằng tay',
            '[feat] Tự động khởi chạy bộ cài sau khi tải hoàn tất (Zero-touch OTA 1-chạm)',
            '[fix] Ứng dụng tự động đóng êm ái và giải phóng toàn bộ tài nguyên trước khi bộ cài NSIS ghi đè',
            '[feat] Nâng cấp động cơ đối chiếu và giám định BHYT Biểu 01/02 chuyên sâu với tốc độ xử lý song song vượt trội',
            '[feat] Tái cấu trúc bố cục dồn gọn trực quan, tối ưu không gian hiển thị trên màn hình độ phân giải đa dạng',
            '[perf] Tối ưu hóa giải phóng bộ nhớ RAM và đóng gói bản cài đặt Slim 153.5MB siêu nhẹ',
        ],
    },
    {
        id: 'rel-dmh-1.1.4',
        version: 'v1.1.4',
        title: 'DMH Tools v1.1.4: Nâng Cấp Toàn Diện & Tối Ưu Hóa Giao Diện',
        date: '2026-10-08',
        type: 'fix',
        author: 'Dương Mạnh Hùng (DMH Tech)',
        build_hash: 'dmh-1.1.4-stable',
        changes: [
            '[feat] Phát hành chính thức bản cập nhật v1.1.4 tối ưu hóa hiệu năng',
            '[fix] Khắc phục triệt để lỗi bố cục hiển thị khu vực Triển Khai & Cài Đặt (PcToolsTab)',
            '[feat] Hoàn thiện giao diện đối chiếu BHYT chuyên sâu và tải OTA ngầm 1-chạm',
        ],
    },
    {
        id: 'rel-dmh-1.1.3',
        version: 'v1.1.3',
        title: 'DMH Tools v1.1.3: Sửa Lỗi compare_server ENOENT và Tách Cột CCT Biểu 01 BHYT',
        date: '2026-10-07',
        type: 'fix',
        author: 'Dương Mạnh Hùng (DMH Tech)',
        build_hash: 'dmh-1.1.3-stable',
        changes: [
            '[fix] Khắc phục triệt để lỗi spawn compare_server.exe ENOENT khiến máy chủ Python bị sập ngầm',
            '[feat] Phân tách chuẩn xác 2 cột Bệnh nhân cùng chi trả (CCT - T_BNCCT) và Bệnh nhân tự trả (TT - T_BNTT) theo Biểu 01 BHYT',
            '[feat] Tự động khớp 100% các cột chuẩn Biểu 01 giữa Cổng Giám Định BHYT và HIS Nội bộ bệnh viện',
            '[perf] Tối ưu hóa hiệu năng đối chiếu song song và đóng gói sẵn tệp thực thi trong bản cài đặt 153MB',
        ],
    },
    {
        id: 'rel-2.6.0',
        version: 'v2.6.0',
        title: 'Nâng Cấp Hạ Tầng Cloudflare Edge Workers & D1 SQLite',
        date: '2026-10-03',
        type: 'feat',
        author: 'SupportFlast Core Team',
        build_hash: 'cf-d1-edge-2.6.0',
        changes: [
            '[feat] Vận hành toàn diện trên Cloudflare Workers Edge & cơ sở dữ liệu Cloudflare D1 SQLite',
            '[feat] Đại tu giao diện Cyber Glassmorphism với HUD Telemetry, Tech Tree Timeline và Bento Rating Center',
            '[security] Triển khai JWT bất đối xứng RS256, PBKDF2-SHA256, Brute-Force Lockout và Honeypot Guard',
            '[perf] Tải và phân phối gói cài đặt trực tiếp qua Cloudflare Anycast Edge độ trễ thấp',
        ],
    },
];

let initPromise = null;
let initializedDBRef = null;

export function resetSeedInitState() {
    initPromise = null;
    initializedDBRef = null;
}

export async function ensureDatabaseReady(env) {
    const db = env?.DB;
    if (!db) {
        throw new Error('D1 binding "DB" is not configured');
    }
    if (initPromise && initializedDBRef === db) {
        return initPromise;
    }

    initializedDBRef = db;
    initPromise = (async () => {
        try {
            await db.batch(SCHEMA_STATEMENTS.map((sql) => db.prepare(sql)));

            const now = new Date().toISOString();
            const envAdminPass = typeof env.ADMIN_PASSWORD === 'string' ? env.ADMIN_PASSWORD.trim() : '';
            const initialPass = envAdminPass || 'Admin@2026!SupportFlast';

            const existingAdmin = await db
                .prepare("SELECT id, password_hash FROM users WHERE id = 'usr-admin-001' OR LOWER(username) = 'admin' LIMIT 1")
                .first();

            if (!existingAdmin) {
                const hash = await hashPasswordPBKDF2(initialPass);
                await db
                    .prepare(
                        `INSERT INTO users (id, username, email, password_hash, display_name, role, avatar, is_active, created_at, updated_at, last_login)
                         VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)`
                    )
                    .bind(
                        'usr-admin-001',
                        'admin',
                        'admin@supportflastdev.io.vn',
                        hash,
                        'Quản Trị Viên Hệ Thống',
                        'admin',
                        '/avatars/admin.png',
                        now,
                        now,
                        now
                    )
                    .run();
            } else if (envAdminPass) {
                const matches = await verifyPasswordPBKDF2(envAdminPass, existingAdmin.password_hash);
                if (!matches) {
                    const hash = await hashPasswordPBKDF2(envAdminPass);
                    await db
                        .prepare("UPDATE users SET password_hash = ?, role = 'admin', updated_at = ? WHERE id = ?")
                        .bind(hash, now, existingAdmin.id)
                        .run();
                }
            }

            const appCountRow = await db.prepare('SELECT COUNT(*) AS cnt FROM apps').first();
            if ((appCountRow?.cnt || 0) === 0) {
                await db.batch(
                    DEFAULT_OFFICIAL_APPS.map((a) =>
                        db
                            .prepare(
                                `INSERT OR IGNORE INTO apps (
                                    id, name, version, platform, category, "desc", icon, file_name,
                                    size_bytes, size_formatted, sha256, author, downloads, status,
                                    published_at, download_url, video_url, guide, storage_mode, user_id
                                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
                            )
                            .bind(
                                a.id,
                                a.name,
                                a.version,
                                a.platform,
                                a.category,
                                a.desc,
                                a.icon,
                                a.file_name,
                                a.size_bytes,
                                a.size_formatted,
                                a.sha256,
                                a.author,
                                a.downloads,
                                a.status,
                                a.published_at,
                                a.download_url,
                                a.video_url,
                                a.guide,
                                a.storage_mode,
                                a.user_id
                            )
                    )
                );
            }

            const relCountRow = await db.prepare('SELECT COUNT(*) AS cnt FROM system_releases').first();
            if ((relCountRow?.cnt || 0) === 0) {
                await db.batch(
                    DEFAULT_SYSTEM_RELEASES.map((rel) =>
                        db
                            .prepare(
                                `INSERT OR IGNORE INTO system_releases (
                                    id, version, title, date, build_hash, type, author, changes_json, created_at
                                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`
                            )
                            .bind(
                                rel.id,
                                rel.version,
                                rel.title,
                                rel.date,
                                rel.build_hash || rel.id,
                                rel.type || 'feat',
                                rel.author || 'SupportFlast Core Team',
                                JSON.stringify(rel.changes || []),
                                now
                            )
                    )
                );
            }
        } catch (err) {
            initPromise = null;
            initializedDBRef = null;
            throw err;
        }
    })();

    return initPromise;
}
