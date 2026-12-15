package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/internal/tokencrypt"
	"github.com/me/gowe/pkg/model"
)

func testSession(id, token string) *model.Session {
	now := time.Now().UTC().Truncate(time.Second)
	return &model.Session{
		ID:        id,
		UserID:    "alice",
		Username:  "alice",
		Role:      string(model.RoleUser),
		Token:     token,
		TokenExp:  now.Add(time.Hour),
		CreatedAt: now,
		ExpiresAt: now.Add(time.Hour),
	}
}

// countSessionRows counts the sessions rows whose key is key.
func countSessionRows(t *testing.T, st *SQLStore, key string) int {
	t.Helper()
	var n int
	if err := st.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM sessions WHERE id=?`, key).Scan(&n); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	return n
}

// The sessions table holds neither the session id nor the provider token:
// the row is keyed by a hash of the id and the token is encrypted, bound to
// that row. Callers still pass and get the id.
func TestSession_KeyHashedTokenEncrypted(t *testing.T) {
	st := testStore(t)
	st.ConfigureTokenEncryption(testTokenCipher(t), true)
	ctx := context.Background()

	const id = "sess_0123456789abcdef"
	const token = "un=alice|tokenid=t1|SIG=deadbeef"
	if err := st.CreateSession(ctx, testSession(id, token)); err != nil {
		t.Fatalf("create session: %v", err)
	}

	if n := countSessionRows(t, st, id); n != 0 {
		t.Errorf("a row is keyed by the session id itself (%d)", n)
	}
	key := sessionKey(id)
	if n := countSessionRows(t, st, key); n != 1 {
		t.Fatalf("rows keyed by the hash = %d, want 1", n)
	}
	var raw string
	if err := st.db.QueryRowContext(ctx, `SELECT token FROM sessions WHERE id=?`, key).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if !tokencrypt.IsEncrypted(raw) || strings.Contains(raw, "deadbeef") {
		t.Errorf("stored token is not encrypted: %q", raw)
	}

	got, err := st.GetSession(ctx, id)
	if err != nil || got == nil {
		t.Fatalf("get session: %v, %v", got, err)
	}
	if got.ID != id || got.Token != token || got.Username != "alice" {
		t.Errorf("session = %+v, want id %q and the plaintext token", got, id)
	}

	// The ciphertext is bound to its row: moved to another row it does not
	// decrypt.
	const other = "sess_fedcba9876543210"
	if err := st.CreateSession(ctx, testSession(other, "un=bob|SIG=x")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `UPDATE sessions SET token=? WHERE id=?`, raw, sessionKey(other)); err != nil {
		t.Fatal(err)
	}
	if s, err := st.GetSession(ctx, other); err == nil {
		t.Errorf("a token moved to another session row was accepted: %+v", s)
	}

	if err := st.DeleteSession(ctx, id); err != nil {
		t.Fatal(err)
	}
	if n := countSessionRows(t, st, key); n != 0 {
		t.Errorf("delete left %d rows", n)
	}
}

// Without a key and without --allow-plaintext-tokens a session token is
// refused, as a submission's is; with --allow-plaintext-tokens it is kept.
func TestSession_TokenPolicyWithoutKey(t *testing.T) {
	ctx := context.Background()

	st := testStore(t)
	st.ConfigureTokenEncryption(nil, true)
	if err := st.CreateSession(ctx, testSession("sess_refused", "tok")); err == nil {
		t.Error("a session token was stored in plaintext without a key")
	}

	st = testStore(t)
	st.ConfigureTokenEncryption(nil, false)
	if err := st.CreateSession(ctx, testSession("sess_plain", "tok")); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if got, err := st.GetSession(ctx, "sess_plain"); err != nil || got == nil || got.Token != "tok" {
		t.Errorf("get session = %+v, %v", got, err)
	}
}

// Migrate deletes the sessions stored in the earlier form (keyed by the
// session id, token in plaintext) and keeps the current ones.
func TestMigrate_DeletesEarlierFormSessions(t *testing.T) {
	st := testStore(t)
	st.ConfigureTokenEncryption(testTokenCipher(t), true)
	ctx := context.Background()

	if _, err := st.db.ExecContext(ctx,
		`INSERT INTO sessions (id, user_id, username, role, token, token_exp, created_at, expires_at)
		 VALUES ('sess_earlier', 'alice', 'alice', 'user', 'plain-token', 0, 0, 0)`); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSession(ctx, testSession("sess_current", "tok")); err != nil {
		t.Fatal(err)
	}

	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if n := countSessionRows(t, st, "sess_earlier"); n != 0 {
		t.Errorf("the earlier-form session is still stored")
	}
	if got, err := st.GetSession(ctx, "sess_current"); err != nil || got == nil {
		t.Errorf("the current session was lost: %v, %v", got, err)
	}
}
