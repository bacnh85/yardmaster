package store

import (
	"path/filepath"
	"testing"
	"time"
)

func TestAdminSessionPersistence(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	live := AdminSession{
		TokenHash: "hash-live",
		AuthType:  "oidc",
		Subject:   "sub-123",
		Email:     "alice@example.com",
		Name:      "Alice",
		ExpiresAt: time.Now().Add(time.Hour).Truncate(time.Second),
	}
	if err := st.SaveAdminSession(live); err != nil {
		t.Fatal(err)
	}
	got, ok, err := st.LoadAdminSession("hash-live")
	if err != nil || !ok {
		t.Fatalf("LoadAdminSession = (%+v, %v, %v), want ok", got, ok, err)
	}
	if got.AuthType != "oidc" || got.Email != "alice@example.com" || got.Name != "Alice" || got.Subject != "sub-123" {
		t.Fatalf("loaded session mismatch: %+v", got)
	}

	expired := AdminSession{
		TokenHash: "hash-expired",
		AuthType:  "password",
		ExpiresAt: time.Now().Add(-time.Minute),
	}
	if err := st.SaveAdminSession(expired); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.LoadAdminSession("hash-expired"); err != nil || ok {
		t.Fatalf("expired session load = (%v, %v), want (false, nil)", ok, err)
	}

	// Prune removes expired sessions while preserving live ones.
	expired2 := AdminSession{
		TokenHash: "hash-expired-2",
		AuthType:  "password",
		ExpiresAt: time.Now().Add(-time.Second),
	}
	if err := st.SaveAdminSession(expired2); err != nil {
		t.Fatal(err)
	}
	if err := st.PruneAdminSessions(time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.LoadAdminSession("hash-live"); err != nil || !ok {
		t.Fatalf("live session lost after prune: ok=%v err=%v", ok, err)
	}

	if err := st.DeleteAdminSession("hash-live"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.LoadAdminSession("hash-live"); err != nil || ok {
		t.Fatalf("deleted session still loaded: ok=%v err=%v", ok, err)
	}

	// DeleteAdminSessionsByType removes only matching auth_type rows.
	if err := st.SaveAdminSession(AdminSession{
		TokenHash: "hash-pw-1", AuthType: "password", ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveAdminSession(AdminSession{
		TokenHash: "hash-oidc-1", AuthType: "oidc", ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteAdminSessionsByType("password"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := st.LoadAdminSession("hash-pw-1"); ok {
		t.Fatal("password session survived DeleteAdminSessionsByType")
	}
	if _, ok, _ := st.LoadAdminSession("hash-oidc-1"); !ok {
		t.Fatal("oidc session deleted by DeleteAdminSessionsByType(password)")
	}
}
