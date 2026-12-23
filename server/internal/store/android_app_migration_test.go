package store

import (
	"database/sql"
	"testing"

	"github.com/50521136/aegis-dns/server/migrations"
)

func TestAndroidAppBonusMigrationBackfillsOnlyActualLegacyGrants(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, statement := range []string{
		`CREATE TABLE users (id TEXT PRIMARY KEY)`,
		`CREATE TABLE audit_log (id INTEGER PRIMARY KEY, ts INTEGER NOT NULL, user_id TEXT NOT NULL, action TEXT NOT NULL, detail TEXT NOT NULL, ip TEXT NOT NULL)`,
		`INSERT INTO users (id) VALUES ('granted'),('never_granted'),('other_audit')`,
		`INSERT INTO audit_log (ts,user_id,action,detail,ip) VALUES (1700000123,'granted','android_app_first_install_bonus','30','')`,
		`INSERT INTO audit_log (ts,user_id,action,detail,ip) VALUES (1700000456,'other_audit','admin_android_app_release','1.2.1','')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	migration, err := migrations.FS.ReadFile("0029_android_app_manual_claim.sql")
	if err != nil {
		t.Fatalf("load manual-claim migration: %v", err)
	}
	if _, err := db.Exec(string(migration)); err != nil {
		t.Fatalf("apply manual-claim migration: %v", err)
	}
	for _, want := range []struct {
		id string
		at int64
	}{{"granted", 1700000123}, {"never_granted", 0}, {"other_audit", 0}} {
		var got int64
		if err := db.QueryRow(`SELECT android_app_bonus_claimed_at FROM users WHERE id=?`, want.id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want.at {
			t.Errorf("%s claim time=%d, want %d", want.id, got, want.at)
		}
	}
}
