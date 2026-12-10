package database

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestActiveDriver_DefaultSQLiteAndInit(t *testing.T) {
	t.Setenv("DB_DRIVER", "")
	_ = CloseDB()

	dbPath := filepath.Join(t.TempDir(), "test_sqlite_init.db")
	db, err := InitDB(dbPath)
	if err != nil {
		t.Fatalf("InitDB SQLite thất bại: %v", err)
	}
	defer CloseDB()

	drv := ActiveDriver()
	if drv != "sqlite" {
		t.Fatalf("Kỳ vọng ActiveDriver là 'sqlite', thực tế: '%s'", drv)
	}

	aliasDrv := GetActiveDriver()
	if aliasDrv != "sqlite" {
		t.Fatalf("Kỳ vọng GetActiveDriver là 'sqlite', thực tế: '%s'", aliasDrv)
	}

	var usersCount, appsCount int
	if err := db.QueryRow("SELECT COUNT(*) FROM users").Scan(&usersCount); err != nil {
		t.Fatalf("Truy vấn bảng users thất bại: %v", err)
	}
	if usersCount == 0 {
		t.Fatalf("Kỳ vọng tài khoản admin mặc định được tự tạo trong users")
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM apps").Scan(&appsCount); err != nil {
		t.Fatalf("Truy vấn bảng apps thất bại: %v", err)
	}
	if err := CheckpointWAL(); err != nil {
		t.Fatalf("CheckpointWAL thất bại: %v", err)
	}
}

func TestGetInitialAdminPassword(t *testing.T) {
	pw := GetInitialAdminPassword()
	if len(pw) < 8 {
		t.Fatalf("Mật khẩu admin khởi tạo quá ngắn: '%s'", pw)
	}
}

func TestSchemaDDL_PostgresCompatibility(t *testing.T) {
	if !strings.Contains(SchemaDDL, "CREATE TABLE IF NOT EXISTS users") {
		t.Fatal("SchemaDDL thiếu bảng users")
	}
	if !strings.Contains(SchemaDDL, "CREATE TABLE IF NOT EXISTS apps") {
		t.Fatal("SchemaDDL thiếu bảng apps")
	}
	if !strings.Contains(SchemaDDL, "CREATE TABLE IF NOT EXISTS api_keys") {
		t.Fatal("SchemaDDL thiếu bảng api_keys")
	}
	if !strings.Contains(SchemaDDL, "CREATE TABLE IF NOT EXISTS audit_logs") {
		t.Fatal("SchemaDDL thiếu bảng audit_logs")
	}
}

func TestRebindPostgres(t *testing.T) {
	// Kiểm tra rebind dấu '?' sang '$1', '$2'
	query := "SELECT * FROM users WHERE username = ? AND role = ?"
	rebound := RebindPostgres(query)
	expected := "SELECT * FROM users WHERE username = $1 AND role = $2"
	if rebound != expected {
		t.Fatalf("RebindPostgres sai: kỳ vọng '%s', thực tế '%s'", expected, rebound)
	}

	// Kiểm tra INSERT IGNORE INTO -> INSERT INTO ... ON CONFLICT DO NOTHING
	insertQ := "INSERT IGNORE INTO users (id, username) VALUES (?, ?)"
	reboundInsert := RebindPostgres(insertQ)
	if !strings.Contains(reboundInsert, "INSERT INTO users") || !strings.Contains(reboundInsert, "ON CONFLICT DO NOTHING") {
		t.Fatalf("RebindPostgres cho INSERT IGNORE không đúng: '%s'", reboundInsert)
	}
}
