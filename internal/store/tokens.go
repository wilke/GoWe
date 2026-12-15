package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/me/gowe/internal/tokencrypt"
	"github.com/me/gowe/pkg/model"
)

// ConfigureTokenEncryption sets the at-rest encryption policy for persisted
// provider tokens and submission-time secrets: the submitter's BV-BRC/MG-RAST
// token in submissions.user_token, a service identity's storage credential in
// submissions.storage_token, any HTTP bearer credential or storage credential
// embedded in a task's runtime hints (tasks.runtime_hints), the submission's secrets map
// (submissions.secrets), and the per-task subset of secrets embedded in a
// task's runtime hints (tasks.runtime_hints).
//
//   - cipher != nil:  values are encrypted before persistence and decrypted on
//     read. Rows written in plaintext before encryption was enabled are read
//     transparently and can be upgraded with ReencryptPlaintextTokens.
//   - cipher == nil && refusePlaintext:  the store fails closed — persisting a
//     non-empty token/secret returns an error instead of writing it in the clear.
//   - cipher == nil && !refusePlaintext: legacy behavior — values are stored in
//     plaintext (a single warning is logged on first write).
//
// In-memory Submission/Task values always carry plaintext; encryption is
// confined to the database boundary so the delegated-execution path (local
// executor and the worker API) is unchanged.
func (s *SQLStore) ConfigureTokenEncryption(cipher *tokencrypt.Cipher, refusePlaintext bool) {
	s.cipher = cipher
	s.refusePlaintextTokens = refusePlaintext
}

// submissionTokenAAD, taskHintsAAD, submissionSecretsAAD, and taskSecretsAAD
// build the context strings that bind a ciphertext to the row/column it is
// stored in (AES-GCM AAD, see tokencrypt). They MUST be stable for a given
// row across encrypt and decrypt.
func submissionTokenAAD(id string) string   { return "submission.user_token:" + id }
func taskHintsAAD(id string) string         { return "task.runtime_hints.http_credential:" + id }
func submissionSecretsAAD(id string) string { return "submission.secrets:" + id }
func taskSecretsAAD(id string) string       { return "task.runtime_hints.secrets:" + id }

// submissionStorageTokenAAD and taskStorageCredentialAAD bind the storage
// credential (a service identity's Shock secret) to its submission row and
// to a task's runtime hints. Distinct from the user-token AADs, so neither
// ciphertext can stand in for the other.
func submissionStorageTokenAAD(id string) string { return "submission.storage_token:" + id }
func taskStorageCredentialAAD(id string) string {
	return "task.runtime_hints.storage_credential:" + id
}

// sessionKey is the primary key of the sessions row of session id id (the
// session cookie): the hex SHA-256 of id, so the database never holds a
// usable cookie. sessionTokenAAD binds a session's stored provider token to
// that row.
func sessionKey(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

func sessionTokenAAD(key string) string { return "session.token:" + key }

// encryptToken prepares a token for persistence per the configured policy,
// binding aad as the storage context so the ciphertext cannot be relocated to
// another row.
func (s *SQLStore) encryptToken(token, aad string) (string, error) {
	return s.encryptSecret(token, aad, "provider token")
}

// encryptStorageToken is encryptToken for the storage credential
// (submissions.storage_token, a task's StagerOverrides.StorageCredential):
// same policy, and a refusal names the storage token.
func (s *SQLStore) encryptStorageToken(token, aad string) (string, error) {
	return s.encryptSecret(token, aad, "storage token (storage_token)")
}

// encryptSecret is encryptToken; what names the value in a refusal.
func (s *SQLStore) encryptSecret(token, aad, what string) (string, error) {
	if token == "" {
		return "", nil
	}
	if s.cipher != nil {
		return s.cipher.Encrypt(token, aad)
	}
	if s.refusePlaintextTokens {
		return "", fmt.Errorf("refusing to persist the %s in plaintext: no encryption key configured (set %s, or start the server with --allow-plaintext-tokens to override)", what, tokencrypt.EnvKeyVar)
	}
	s.plaintextWarnOnce.Do(func() {
		s.logger.Warn("persisting provider tokens in plaintext at rest; set " + tokencrypt.EnvKeyVar + " to encrypt them")
	})
	return token, nil
}

// decryptToken reverses encryptToken for a value read from the database.
// Without a cipher, a plaintext value passes through, but a value that is
// marked as encrypted is an error (the key is missing/misconfigured) rather
// than something to hand downstream as if it were a real token.
func (s *SQLStore) decryptToken(stored, aad string) (string, error) {
	if stored == "" {
		return "", nil
	}
	if s.cipher != nil {
		return s.cipher.Decrypt(stored, aad)
	}
	if tokencrypt.IsEncrypted(stored) {
		return "", fmt.Errorf("stored token is encrypted but no key is configured (set %s)", tokencrypt.EnvKeyVar)
	}
	return stored, nil
}

// decryptStorageToken is decryptToken for the storage credential fields
// (submissionStorageTokenAAD, taskStorageCredentialAAD), which never had a
// legacy form: with a key only the current AAD-bound format decrypts
// (tokencrypt.DecryptStrict: a legacy enc:v1: blob and a plaintext value are
// errors); without a key a value carrying any encryption marker is an error
// and plaintext (--allow-plaintext-tokens) passes through. Errors never
// contain the value.
func (s *SQLStore) decryptStorageToken(stored, aad string) (string, error) {
	if stored == "" {
		return "", nil
	}
	if s.cipher != nil {
		return s.cipher.DecryptStrict(stored, aad)
	}
	if tokencrypt.HasMarkerPrefix(stored) {
		return "", fmt.Errorf("stored storage token is encrypted but no key is configured (set %s)", tokencrypt.EnvKeyVar)
	}
	return stored, nil
}

// encryptSecretsMap marshals a secrets map (name -> value) to JSON and
// encrypts it under aad per the configured token policy, following the same
// fail-closed/plaintext-warning rules as encryptToken. A nil/empty map
// encrypts to "" (the caller stores that as SQL NULL).
func (s *SQLStore) encryptSecretsMap(m map[string]string, aad string) (string, error) {
	if len(m) == 0 {
		return "", nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("marshal secrets: %w", err)
	}
	return s.encryptToken(string(b), aad)
}

// decryptSecretsMap reverses encryptSecretsMap. An empty stored value decodes
// to a nil map, no error.
func (s *SQLStore) decryptSecretsMap(stored, aad string) (map[string]string, error) {
	if stored == "" {
		return nil, nil
	}
	pt, err := s.decryptToken(stored, aad)
	if err != nil {
		return nil, err
	}
	if pt == "" {
		return nil, nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(pt), &m); err != nil {
		return nil, fmt.Errorf("corrupt secrets JSON: %w", err)
	}
	return m, nil
}

// marshalRuntimeHints marshals task runtime hints for persistence, encrypting
// an embedded HTTP bearer token and/or the task's delivered secrets subset
// when required by policy. id is the task ID, used to derive both AADs.
func (s *SQLStore) marshalRuntimeHints(h *model.RuntimeHints, id string) (string, error) {
	stored, err := s.runtimeHintsForStorage(h, id)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(stored)
	if err != nil {
		return "", fmt.Errorf("marshal runtime_hints: %w", err)
	}
	return s.dialect.jsonDoc(string(b)), nil
}

// runtimeHintsForStorage returns a value equivalent to h but with any embedded
// HTTP bearer token encrypted, and h.Secrets (if non-empty) replaced by the
// single-entry map {"__enc__": "<encrypted-or-passthrough JSON blob>"} — see
// revealRuntimeHints for the read-side counterpart. The input is never
// mutated, so callers keep operating on the live, plaintext values in memory.
// Returns h unchanged when there is nothing to protect.
func (s *SQLStore) runtimeHintsForStorage(h *model.RuntimeHints, id string) (*model.RuntimeHints, error) {
	if h == nil {
		return h, nil
	}
	hasCred := h.StagerOverrides != nil && h.StagerOverrides.HTTPCredential != nil && h.StagerOverrides.HTTPCredential.Token != ""
	hasStorage := h.StagerOverrides != nil && h.StagerOverrides.StorageCredential != ""
	hasSecrets := len(h.Secrets) > 0
	if !hasCred && !hasStorage && !hasSecrets {
		return h, nil
	}

	// Copy only along the paths we mutate; everything else is shared.
	hc := *h

	if hasCred || hasStorage {
		so := *h.StagerOverrides
		if hasCred {
			enc, err := s.encryptToken(h.StagerOverrides.HTTPCredential.Token, taskHintsAAD(id))
			if err != nil {
				return nil, err
			}
			cred := *h.StagerOverrides.HTTPCredential
			cred.Token = enc
			so.HTTPCredential = &cred
		}
		if hasStorage {
			enc, err := s.encryptStorageToken(h.StagerOverrides.StorageCredential, taskStorageCredentialAAD(id))
			if err != nil {
				return nil, err
			}
			so.StorageCredential = enc
		}
		hc.StagerOverrides = &so
	}

	if hasSecrets {
		enc, err := s.encryptSecretsMap(h.Secrets, taskSecretsAAD(id))
		if err != nil {
			return nil, err
		}
		hc.Secrets = map[string]string{"__enc__": enc}
	}

	return &hc, nil
}

// revealRuntimeHints decrypts an embedded HTTP bearer token and/or the
// task's secrets subset in freshly-scanned task runtime hints, in place.
// Safe because each read produces a fresh object. id is the task ID, used to
// derive both AADs.
func (s *SQLStore) revealRuntimeHints(h *model.RuntimeHints, id string) error {
	if h == nil {
		return nil
	}
	if h.StagerOverrides != nil && h.StagerOverrides.HTTPCredential != nil && h.StagerOverrides.HTTPCredential.Token != "" {
		pt, err := s.decryptToken(h.StagerOverrides.HTTPCredential.Token, taskHintsAAD(id))
		if err != nil {
			return err
		}
		h.StagerOverrides.HTTPCredential.Token = pt
	}
	if h.StagerOverrides != nil && h.StagerOverrides.StorageCredential != "" {
		pt, err := s.decryptStorageToken(h.StagerOverrides.StorageCredential, taskStorageCredentialAAD(id))
		if err != nil {
			return fmt.Errorf("task storage credential: %w", err)
		}
		h.StagerOverrides.StorageCredential = pt
	}
	if enc, ok := h.Secrets["__enc__"]; ok {
		m, err := s.decryptSecretsMap(enc, taskSecretsAAD(id))
		if err != nil {
			return err
		}
		h.Secrets = m
	}
	return nil
}

// ReencryptPlaintextTokens upgrades provider tokens and submission-time
// secrets that were written in plaintext (before encryption was enabled) to
// ciphertext, across submissions.user_token, submissions.secrets, and
// tasks.runtime_hints (the embedded HTTP bearer token and the embedded
// secrets subset). The storage credential (submissions.storage_token, a
// task's embedded storage credential) is never upgraded: only its current
// AAD-bound format is ever read, so a value in another form (plaintext
// written before a key was configured) is cleared from the submission and
// from all its tasks, logged with a WARN by submission id. It is a no-op
// when no cipher is configured. Per-row
// failures are logged (never the secret value) and skipped so one bad row
// does not abort startup. Returns the number of submission and task rows
// rewritten (a row counts once even if it needed more than one field
// upgraded).
func (s *SQLStore) ReencryptPlaintextTokens(ctx context.Context) (subs int, tasks int, err error) {
	if s.cipher == nil {
		return 0, 0, nil
	}

	type update struct{ id, val string }

	// --- submissions.user_token ---
	// Collect first, then write: with a single writer connection we must finish
	// iterating before issuing UPDATEs.
	var subTokenUpdates []update
	rows, err := s.db.QueryContext(ctx, `SELECT id, user_token FROM submissions WHERE user_token != ''`)
	if err != nil {
		return 0, 0, fmt.Errorf("scan submissions: %w", err)
	}
	for rows.Next() {
		var id, tok string
		if err := rows.Scan(&id, &tok); err != nil {
			rows.Close()
			return subs, tasks, fmt.Errorf("scan submission token: %w", err)
		}
		// Already in the current AAD-bound format: nothing to do.
		if tokencrypt.IsEncrypted(tok) && !tokencrypt.NeedsAADUpgrade(tok) {
			continue
		}
		aad := submissionTokenAAD(id)
		// Normalize plaintext or legacy v1 to v2. Decrypt passes plaintext
		// through and decrypts v1 with no AAD; Encrypt re-binds it to this row.
		pt, decErr := s.cipher.Decrypt(tok, aad)
		if decErr != nil {
			s.logger.Error("re-encrypt submission token", "id", id, "error", decErr)
			continue
		}
		enc, encErr := s.cipher.Encrypt(pt, aad)
		if encErr != nil {
			s.logger.Error("re-encrypt submission token", "id", id, "error", encErr)
			continue
		}
		subTokenUpdates = append(subTokenUpdates, update{id, enc})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return subs, tasks, err
	}
	subRewritten := make(map[string]bool, len(subTokenUpdates))
	for _, u := range subTokenUpdates {
		if _, err := s.db.ExecContext(ctx, `UPDATE submissions SET user_token=? WHERE id=?`, u.val, u.id); err != nil {
			s.logger.Error("update submission token", "id", u.id, "error", err)
			continue
		}
		subRewritten[u.id] = true
	}

	// --- submissions.storage_token --- never upgraded: it is read only in
	// the current AAD-bound format (decryptStorageToken), so a legacy v1 or
	// plaintext value is not turned into one. Its submission is collected in
	// staleStorage and the credential cleared at the end (with the tasks'
	// copies), so the submission stays readable.
	var staleStorage []string
	staleSeen := map[string]bool{}
	markStale := func(subID string) {
		if !staleSeen[subID] {
			staleSeen[subID] = true
			staleStorage = append(staleStorage, subID)
		}
	}
	strows, err := s.db.QueryContext(ctx, `SELECT id, storage_token FROM submissions WHERE storage_token != ''`)
	if err != nil {
		return subs, tasks, fmt.Errorf("scan submission storage tokens: %w", err)
	}
	for strows.Next() {
		var id, tok string
		if err := strows.Scan(&id, &tok); err != nil {
			strows.Close()
			return subs, tasks, fmt.Errorf("scan submission storage token: %w", err)
		}
		if tokencrypt.IsEncrypted(tok) && !tokencrypt.NeedsAADUpgrade(tok) {
			continue
		}
		markStale(id)
	}
	strows.Close()
	if err := strows.Err(); err != nil {
		return subs, tasks, err
	}

	// --- submissions.secrets ---
	var subSecretsUpdates []update
	srows, err := s.db.QueryContext(ctx, `SELECT id, secrets FROM submissions WHERE secrets IS NOT NULL AND secrets != ''`)
	if err != nil {
		return subs, tasks, fmt.Errorf("scan submission secrets: %w", err)
	}
	for srows.Next() {
		var id, val string
		if err := srows.Scan(&id, &val); err != nil {
			srows.Close()
			return subs, tasks, fmt.Errorf("scan submission secrets: %w", err)
		}
		if tokencrypt.IsEncrypted(val) && !tokencrypt.NeedsAADUpgrade(val) {
			continue
		}
		aad := submissionSecretsAAD(id)
		pt, decErr := s.cipher.Decrypt(val, aad)
		if decErr != nil {
			s.logger.Error("re-encrypt submission secrets", "id", id, "error", decErr)
			continue
		}
		enc, encErr := s.cipher.Encrypt(pt, aad)
		if encErr != nil {
			s.logger.Error("re-encrypt submission secrets", "id", id, "error", encErr)
			continue
		}
		subSecretsUpdates = append(subSecretsUpdates, update{id, enc})
	}
	srows.Close()
	if err := srows.Err(); err != nil {
		return subs, tasks, err
	}
	for _, u := range subSecretsUpdates {
		if _, err := s.db.ExecContext(ctx, `UPDATE submissions SET secrets=? WHERE id=?`, u.val, u.id); err != nil {
			s.logger.Error("update submission secrets", "id", u.id, "error", err)
			continue
		}
		subRewritten[u.id] = true
	}
	subs = len(subRewritten)

	// --- tasks.runtime_hints (embedded bearer token and/or secrets) ---
	var taskUpdates []update
	trows, err := s.db.QueryContext(ctx, `SELECT id, submission_id, runtime_hints FROM tasks WHERE runtime_hints LIKE '%http_credential%' OR runtime_hints LIKE '%storage_credential%' OR runtime_hints LIKE '%__enc__%'`)
	if err != nil {
		return subs, tasks, fmt.Errorf("scan tasks: %w", err)
	}
	for trows.Next() {
		var id, subID, hintsJSON string
		if err := trows.Scan(&id, &subID, &hintsJSON); err != nil {
			trows.Close()
			return subs, tasks, fmt.Errorf("scan task hints: %w", err)
		}
		var h model.RuntimeHints
		if err := json.Unmarshal([]byte(hintsJSON), &h); err != nil {
			continue
		}
		changed := false

		if h.StagerOverrides != nil && h.StagerOverrides.HTTPCredential != nil {
			tok := h.StagerOverrides.HTTPCredential.Token
			if tok != "" && !(tokencrypt.IsEncrypted(tok) && !tokencrypt.NeedsAADUpgrade(tok)) {
				aad := taskHintsAAD(id)
				pt, decErr := s.cipher.Decrypt(tok, aad)
				if decErr != nil {
					s.logger.Error("re-encrypt task token", "id", id, "error", decErr)
				} else {
					enc, encErr := s.cipher.Encrypt(pt, aad)
					if encErr != nil {
						s.logger.Error("re-encrypt task token", "id", id, "error", encErr)
					} else {
						h.StagerOverrides.HTTPCredential.Token = enc
						changed = true
					}
				}
			}
		}

		// The task's storage credential is never upgraded either: its
		// submission's storage credential is cleared (see
		// submissions.storage_token above).
		if h.StagerOverrides != nil {
			tok := h.StagerOverrides.StorageCredential
			if tok != "" && !(tokencrypt.IsEncrypted(tok) && !tokencrypt.NeedsAADUpgrade(tok)) {
				markStale(subID)
			}
		}

		if enc, ok := h.Secrets["__enc__"]; ok && enc != "" && !(tokencrypt.IsEncrypted(enc) && !tokencrypt.NeedsAADUpgrade(enc)) {
			aad := taskSecretsAAD(id)
			pt, decErr := s.cipher.Decrypt(enc, aad)
			if decErr != nil {
				s.logger.Error("re-encrypt task secrets", "id", id, "error", decErr)
			} else {
				reenc, encErr := s.cipher.Encrypt(pt, aad)
				if encErr != nil {
					s.logger.Error("re-encrypt task secrets", "id", id, "error", encErr)
				} else {
					h.Secrets["__enc__"] = reenc
					changed = true
				}
			}
		}

		if !changed {
			continue
		}
		nb, mErr := json.Marshal(&h)
		if mErr != nil {
			s.logger.Error("marshal re-encrypted task hints", "id", id, "error", mErr)
			continue
		}
		taskUpdates = append(taskUpdates, update{id, string(nb)})
	}
	trows.Close()
	if err := trows.Err(); err != nil {
		return subs, tasks, err
	}
	for _, u := range taskUpdates {
		if _, err := s.db.ExecContext(ctx, `UPDATE tasks SET runtime_hints=? WHERE id=?`, u.val, u.id); err != nil {
			s.logger.Error("update task runtime_hints", "id", u.id, "error", err)
			continue
		}
		tasks++
	}

	// --- clear the storage credentials not in the current format ---
	// After the task rewrites above, so none of them puts a copy back. The
	// submission's storage token and host are cleared and the time recorded
	// as ClearSubmissionStorageToken does (kept if it had no token left),
	// and every task of the submission loses its copy (raw JSON edit, no
	// decryption). Its Shock tasks then fail before dispatch with
	// model.StorageCredentialMissing. Cleared rows are not counted.
	d := s.dialect
	clearedAt := formatTime(time.Now().UTC())
	for _, subID := range staleStorage {
		if _, err := s.db.ExecContext(ctx,
			`UPDATE submissions SET storage_token_purged_at = CASE WHEN storage_token != '' THEN ? ELSE storage_token_purged_at END,
			 storage_token='', storage_host=''
			 WHERE id=?`, clearedAt, subID); err != nil {
			s.logger.Error("clear submission storage token", "id", subID, "error", err)
			continue
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE tasks
SET runtime_hints = `+d.jsonRemove("runtime_hints", "stager_overrides.storage_credential", "stager_overrides.storage_credential_host")+`
WHERE submission_id = ?
  AND `+d.jsonValid("runtime_hints")+`
  AND (`+d.jsonHasKey("runtime_hints", "stager_overrides.storage_credential")+`
       OR `+d.jsonHasKey("runtime_hints", "stager_overrides.storage_credential_host")+`)`, subID); err != nil {
			s.logger.Error("clear task storage credentials", "submission_id", subID, "error", err)
			continue
		}
		s.logger.Warn("storage token not in the current encrypted format (stored before a token key was configured): cleared; a Shock task of this submission fails, submit it again",
			"id", subID)
	}

	return subs, tasks, nil
}

// ScrubTerminalTaskCredentialsRaw clears the delegated credential, the
// storage credential and the delivered secrets from every terminal task
// row's runtime_hints, working on
// the raw stored JSON with json_remove and no decryption (F11). Rows whose
// ciphertext was written under a previous key, or that cannot be decrypted at
// all, are cleared identically because the ciphertext is just a JSON string
// here. Rows whose runtime_hints is not valid JSON are skipped (json_remove
// would error on them). It is idempotent and returns the number of rows
// changed; callers log the error and carry on (it must never block startup).
func (s *SQLStore) ScrubTerminalTaskCredentialsRaw(ctx context.Context) (int, error) {
	d := s.dialect
	res, err := s.db.ExecContext(ctx, `UPDATE tasks
SET runtime_hints = `+d.jsonRemove("runtime_hints", "stager_overrides.http_credential", "stager_overrides.storage_credential",
		"stager_overrides.storage_credential_host", "secrets")+`
WHERE state IN ('SUCCESS','FAILED','SKIPPED')
  AND `+d.jsonValid("runtime_hints")+`
  AND (`+d.jsonHasKey("runtime_hints", "stager_overrides.http_credential")+`
       OR `+d.jsonHasKey("runtime_hints", "stager_overrides.storage_credential")+`
       OR `+d.jsonHasKey("runtime_hints", "stager_overrides.storage_credential_host")+`
       OR `+d.jsonHasKey("runtime_hints", "secrets")+`)`)
	if err != nil {
		return 0, fmt.Errorf("scrub terminal task credentials: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("scrub terminal task credentials: rows affected: %w", err)
	}
	return int(n), nil
}

// ClearUnblessedInjectRaw removes the token-injection request from NON-terminal
// task rows that carry inject_bvbrc_token without a token_blessing_id — rows
// queued by a pre-policy server. Those tasks then run without the token in
// their environment instead of being handed to a worker that would inject it
// without a blessing. Raw JSON edit, no decryption, idempotent; rows whose
// runtime_hints is not valid JSON are skipped. Returns the rows changed.
func (s *SQLStore) ClearUnblessedInjectRaw(ctx context.Context) (int, error) {
	d := s.dialect
	res, err := s.db.ExecContext(ctx, `UPDATE tasks
SET runtime_hints = `+d.jsonRemove("runtime_hints", "inject_bvbrc_token")+`
WHERE state NOT IN ('SUCCESS','FAILED','SKIPPED')
  AND `+d.jsonValid("runtime_hints")+`
  AND `+d.jsonIsTrue("runtime_hints", "inject_bvbrc_token")+`
  AND COALESCE(`+d.jsonText("runtime_hints", "token_blessing_id")+`, '') = ''`)
	if err != nil {
		return 0, fmt.Errorf("clear unblessed token requests: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("clear unblessed token requests: rows affected: %w", err)
	}
	return int(n), nil
}
