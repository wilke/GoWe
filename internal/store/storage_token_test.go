package store

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/internal/tokencrypt"
	"github.com/me/gowe/pkg/model"
)

// The storage credential (a service identity's Shock secret): stored with
// the submission (submissions.storage_token, bound to submissions.storage_host)
// and on the worker tasks that stage through Shock
// (StagerOverrides.StorageCredential / StorageCredentialHost), handled like
// the submitter's token at every site, but read only in the current
// AAD-bound format. These tests run on both backends (testStore).

const (
	storageSecretA = "shocksvc_storage-secret-AAAA"
	storageSecretB = "shocksvc_storage-secret-BBBB"
	storageService = "model-router@service.gowe"
	storageHost    = "shock.example.org"
)

// storageSubmission is a submission by submittedBy carrying storageToken
// (bound to storageHost when set).
func storageSubmission(id, submittedBy, storageToken string) *model.Submission {
	sub := &model.Submission{
		ID:           id,
		WorkflowID:   "wf_1",
		WorkflowName: "wf",
		State:        model.SubmissionStatePending,
		Inputs:       map[string]any{},
		SubmittedBy:  submittedBy,
		AuthProvider: string(model.ProviderService),
		StorageToken: storageToken,
		CreatedAt:    time.Now().UTC().Truncate(time.Second),
	}
	if storageToken != "" {
		sub.StorageHost = storageHost
	}
	return sub
}

// storageTask is a QUEUED worker task of subID carrying only a storage
// credential (for storageHost when set).
func storageTask(id, subID, cred string) *model.Task {
	task := &model.Task{
		ID:           id,
		SubmissionID: subID,
		StepID:       "step",
		State:        model.TaskStateQueued,
		ExecutorType: model.ExecutorTypeWorker,
		Inputs:       map[string]any{},
		Outputs:      map[string]any{},
		ScatterIndex: -1,
		CreatedAt:    time.Now().UTC().Truncate(time.Second),
		RuntimeHints: &model.RuntimeHints{
			OutputDestination: "shock://" + storageHost,
			StagerOverrides:   &model.StagerOverrides{StorageCredential: cred},
		},
	}
	if cred != "" {
		task.RuntimeHints.StagerOverrides.StorageCredentialHost = storageHost
	}
	return task
}

func rawStorageToken(t *testing.T, st *SQLStore, id string) string {
	t.Helper()
	var tok string
	if err := st.db.QueryRowContext(context.Background(),
		`SELECT storage_token FROM submissions WHERE id=?`, id).Scan(&tok); err != nil {
		t.Fatalf("raw query storage token: %v", err)
	}
	return tok
}

// legacyV1Blob seals plaintext in the legacy enc:v1: format (no AAD) under
// testTokenCipher's key: tokencrypt's lenient Decrypt still reads it.
func legacyV1Blob(t *testing.T, plaintext string) string {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i * 7)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, aead.NonceSize())
	blob := "enc:v1:" + base64.StdEncoding.EncodeToString(aead.Seal(nonce, nonce, []byte(plaintext), nil))
	if pt, err := testTokenCipher(t).Decrypt(blob, "any"); err != nil || pt != plaintext {
		t.Fatalf("the v1 test blob does not decrypt leniently: %v", err)
	}
	return blob
}

func TestStorageToken_EncryptedAtRestAndBoundToItsRow(t *testing.T) {
	st := testStore(t)
	st.ConfigureTokenEncryption(testTokenCipher(t), true)
	ctx := context.Background()

	for id, tok := range map[string]string{"sub_SA": storageSecretA, "sub_SB": storageSecretB} {
		if err := st.CreateSubmission(ctx, storageSubmission(id, storageService, tok)); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	raw := rawStorageToken(t, st, "sub_SA")
	if !tokencrypt.IsEncrypted(raw) || strings.Contains(raw, storageSecretA) {
		t.Fatalf("stored storage token is not encrypted: %q", raw)
	}
	if got := rawSubmissionToken(t, st, "sub_SA"); got != "" {
		t.Errorf("user_token = %q, want empty (a service identity has none)", got)
	}

	got, err := st.GetSubmission(ctx, "sub_SA")
	if err != nil || got == nil || got.StorageToken != storageSecretA || got.StorageHost != storageHost || got.UserToken != "" {
		t.Fatalf("GetSubmission: %+v, %v", got, err)
	}
	// The list path never reads the storage token: only the plain host.
	subs, _, err := st.ListSubmissions(ctx, model.ListOptions{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, s := range subs {
		if s.StorageToken != "" || s.StorageHost != storageHost {
			t.Errorf("list: %s storage token set %v, host %q; want no token and the host", s.ID, s.StorageToken != "", s.StorageHost)
		}
	}

	tests := []struct {
		name   string
		column string // where sub_SA's storage ciphertext is moved
		target string // into which row
	}{
		{"another submission's storage_token", "storage_token", "sub_SB"},
		{"the same submission's user_token", "user_token", "sub_SA"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s2 := testStore(t)
			s2.ConfigureTokenEncryption(testTokenCipher(t), true)
			for id, tok := range map[string]string{"sub_SA": storageSecretA, "sub_SB": storageSecretB} {
				if err := s2.CreateSubmission(ctx, storageSubmission(id, storageService, tok)); err != nil {
					t.Fatalf("create %s: %v", id, err)
				}
			}
			cipherA := rawStorageToken(t, s2, "sub_SA")
			if _, err := s2.db.ExecContext(ctx, `UPDATE submissions SET `+tt.column+`=? WHERE id=?`, cipherA, tt.target); err != nil {
				t.Fatalf("transplant: %v", err)
			}
			if _, err := s2.GetSubmission(ctx, tt.target); err == nil {
				t.Fatal("relocated ciphertext decrypted: the AAD does not bind it to its row and column")
			}
		})
	}
}

// With a key, the storage token reads only in the current AAD-bound format:
// a legacy enc:v1: blob and a plaintext value are errors for GetSubmission
// (and for a task's storage credential), while the row stays in every list.
func TestStorageToken_StrictDecryption(t *testing.T) {
	ctx := context.Background()
	for name, stored := range map[string]string{
		"legacy v1 blob": legacyV1Blob(t, storageSecretA),
		"plaintext":      storageSecretA,
	} {
		t.Run(name, func(t *testing.T) {
			st := testStore(t)
			st.ConfigureTokenEncryption(testTokenCipher(t), true)
			if err := st.CreateSubmission(ctx, storageSubmission("sub_strict", storageService, storageSecretA)); err != nil {
				t.Fatalf("create: %v", err)
			}
			if _, err := st.db.ExecContext(ctx, `UPDATE submissions SET storage_token=? WHERE id=?`, stored, "sub_strict"); err != nil {
				t.Fatalf("plant: %v", err)
			}
			_, err := st.GetSubmission(ctx, "sub_strict")
			if err == nil || !errors.Is(err, tokencrypt.ErrNotCurrentFormat) || !strings.Contains(err.Error(), "storage token") {
				t.Fatalf("GetSubmission err = %v, want a storage token format error", err)
			}
			if strings.Contains(err.Error(), storageSecretA) {
				t.Errorf("error contains the value: %v", err)
			}
			subs, total, err := st.ListSubmissions(ctx, model.ListOptions{})
			if err != nil || total != 1 || len(subs) != 1 || subs[0].ID != "sub_strict" {
				t.Fatalf("list = %d rows (total %d), %v; want the row kept", len(subs), total, err)
			}

			// The same for a task's storage credential.
			task := storageTask("task_strict", "sub_strict", "")
			task.RuntimeHints.StagerOverrides = nil
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatalf("create task: %v", err)
			}
			editRuntimeHints(t, st, "task_strict", func(h map[string]any) {
				h["stager_overrides"] = map[string]any{"storage_credential": stored, "storage_credential_host": storageHost}
			})
			if _, err := st.GetTask(ctx, "task_strict"); err == nil || !errors.Is(err, tokencrypt.ErrNotCurrentFormat) {
				t.Errorf("GetTask err = %v, want a format error", err)
			}
		})
	}

	// The user token keeps reading a v1 blob and plaintext.
	st := testStore(t)
	st.ConfigureTokenEncryption(testTokenCipher(t), true)
	if err := st.CreateSubmission(ctx, tokenSubmission("sub_user", "")); err != nil {
		t.Fatalf("create: %v", err)
	}
	for _, v := range []string{legacyV1Blob(t, "bvbrc|un=u|sig=x"), "bvbrc|un=u|sig=x"} {
		if _, err := st.db.ExecContext(ctx, `UPDATE submissions SET user_token=? WHERE id=?`, v, "sub_user"); err != nil {
			t.Fatal(err)
		}
		if got, err := st.GetSubmission(ctx, "sub_user"); err != nil || got.UserToken != "bvbrc|un=u|sig=x" {
			t.Errorf("user token %q...: %v", v[:7], err)
		}
	}
}

func TestStorageToken_PlaintextPolicy(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name            string
		cipher          bool
		refusePlaintext bool
		wantErr         bool
		wantRaw         string // checked when no cipher and no error
	}{
		{"no key: refused", false, true, true, ""},
		{"no key, --allow-plaintext-tokens: plaintext", false, false, false, storageSecretA},
		{"key: encrypted", true, true, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			if tt.cipher {
				st.ConfigureTokenEncryption(testTokenCipher(t), tt.refusePlaintext)
			} else {
				st.ConfigureTokenEncryption(nil, tt.refusePlaintext)
			}
			err := st.CreateSubmission(ctx, storageSubmission("sub_pol", storageService, storageSecretA))
			if tt.wantErr {
				if err == nil {
					t.Fatal("persisting a storage token without a key: want an error")
				}
				if strings.Contains(err.Error(), storageSecretA) {
					t.Errorf("error contains the storage token: %v", err)
				}
				if !strings.Contains(err.Error(), "storage token") {
					t.Errorf("the refusal does not name the storage token: %v", err)
				}
				// Without a storage token the submission is stored.
				if err := st.CreateSubmission(ctx, storageSubmission("sub_none", storageService, "")); err != nil {
					t.Fatalf("submission without a storage token: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			raw := rawStorageToken(t, st, "sub_pol")
			if tt.cipher {
				if !tokencrypt.IsEncrypted(raw) {
					t.Errorf("raw = %q, want ciphertext", raw)
				}
			} else if raw != tt.wantRaw {
				t.Errorf("raw = %q, want %q", raw, tt.wantRaw)
			}
		})
	}
}

// A storage token is never stored without its host.
func TestStorageToken_RequiresHost(t *testing.T) {
	st := testStore(t)
	st.ConfigureTokenEncryption(testTokenCipher(t), true)
	sub := storageSubmission("sub_nohost", storageService, storageSecretA)
	sub.StorageHost = ""
	err := st.CreateSubmission(context.Background(), sub)
	if err == nil || !strings.Contains(err.Error(), "storage host") || strings.Contains(err.Error(), storageSecretA) {
		t.Fatalf("CreateSubmission without a host: %v", err)
	}
}

func TestStorageCredential_TaskEncryptedAtRestAndBound(t *testing.T) {
	st := testStore(t)
	st.ConfigureTokenEncryption(testTokenCipher(t), true)
	ctx := context.Background()
	if err := st.CreateSubmission(ctx, storageSubmission("sub_svc", storageService, storageSecretA)); err != nil {
		t.Fatalf("create submission: %v", err)
	}
	task := storageTask("task_sc1", "sub_svc", storageSecretA)
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if task.RuntimeHints.StagerOverrides.StorageCredential != storageSecretA {
		t.Fatal("CreateTask mutated the in-memory storage credential")
	}
	raw := rawTaskHints(t, st, "task_sc1")
	if strings.Contains(raw, storageSecretA) || !strings.Contains(raw, "enc:v2:") {
		t.Fatalf("stored runtime_hints do not hold the storage credential encrypted: %q", raw)
	}
	got, err := st.GetTask(ctx, "task_sc1")
	if err != nil || got == nil || got.RuntimeHints.StagerOverrides.StorageCredential != storageSecretA ||
		got.RuntimeHints.StagerOverrides.StorageCredentialHost != storageHost {
		t.Fatalf("GetTask: %+v, %v", got, err)
	}

	// The hints of task_sc1 moved onto another task of the same submission do
	// not decrypt there (AAD task.runtime_hints.storage_credential:<id>).
	other := storageTask("task_sc2", "sub_svc", "")
	other.RuntimeHints.StagerOverrides = nil
	if err := st.CreateTask(ctx, other); err != nil {
		t.Fatalf("create task 2: %v", err)
	}
	if _, err := st.db.ExecContext(ctx, `UPDATE tasks SET runtime_hints=? WHERE id=?`, raw, "task_sc2"); err != nil {
		t.Fatalf("transplant: %v", err)
	}
	if _, err := st.GetTask(ctx, "task_sc2"); err == nil {
		t.Fatal("relocated storage credential decrypted on another task")
	}
}

// insertTask and every task update refuse a storage credential unless the
// task's submission was submitted by a service identity, carries a storage
// token equal to it, and has the task's credential host as its storage host.
func TestStorageCredential_StoreGuard(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name        string
		submittedBy string // "" = no submission row
		subToken    string // the submission's storage token
		cred        string
		credHost    string
		wantErr     error // nil = stored
	}{
		{"service identity", storageService, storageSecretA, storageSecretA, storageHost, nil},
		{"service identity, other letter case", "Model-Router@Service.Gowe", storageSecretA, storageSecretA, storageHost, nil},
		{"user", "alice@bvbrc", storageSecretA, storageSecretA, storageHost, ErrStorageCredentialNotService},
		{"user claiming the realm in the middle", "x@service.gowe.example", storageSecretA, storageSecretA, storageHost, ErrStorageCredentialNotService},
		{"anonymous", "anonymous", storageSecretA, storageSecretA, storageHost, ErrStorageCredentialNotService},
		{"no submission row", "", "", storageSecretA, storageHost, ErrStorageCredentialNotService},
		{"no submission row, no storage credential", "", "", "", "", nil},
		{"user, no storage credential", "alice@bvbrc", "", "", "", nil},
		{"service, submission without a storage token", storageService, "", storageSecretA, storageHost, ErrStorageCredentialNotSubmissions},
		{"service, another host", storageService, storageSecretA, storageSecretA, "other.example.org", ErrStorageCredentialNotSubmissions},
		{"service, no host", storageService, storageSecretA, storageSecretA, "", ErrStorageCredentialNotSubmissions},
		{"service, another secret", storageService, storageSecretA, storageSecretB, storageHost, ErrStorageCredentialNotSubmissions},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			st.ConfigureTokenEncryption(testTokenCipher(t), true)
			if tt.submittedBy != "" {
				if err := st.CreateSubmission(ctx, storageSubmission("sub_g", tt.submittedBy, tt.subToken)); err != nil {
					t.Fatalf("create submission: %v", err)
				}
			}
			task := storageTask("task_g", "sub_g", tt.cred)
			if task.RuntimeHints.StagerOverrides != nil {
				task.RuntimeHints.StagerOverrides.StorageCredentialHost = tt.credHost
			}
			err := st.CreateTask(ctx, task)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("CreateTask err = %v, want %v", err, tt.wantErr)
				}
				for _, secret := range []string{storageSecretA, storageSecretB} {
					if strings.Contains(err.Error(), secret) {
						t.Errorf("error contains a credential: %v", err)
					}
				}
				// The batch insert path refuses it too.
				si := &model.StepInstance{ID: "si_g", SubmissionID: "sub_g", StepID: "step",
					State: model.StepStateDispatched, Outputs: map[string]any{}, CreatedAt: time.Now().UTC()}
				if err := st.CreateTasksAndDispatchStep(ctx, []*model.Task{task}, si); !errors.Is(err, tt.wantErr) {
					t.Errorf("CreateTasksAndDispatchStep err = %v, want %v", err, tt.wantErr)
				}
				// A task stored without it cannot get it by an update.
				saved := task.RuntimeHints.StagerOverrides
				task.RuntimeHints.StagerOverrides = nil
				if err := st.CreateTask(ctx, task); err != nil {
					t.Fatalf("create task without credential: %v", err)
				}
				task.RuntimeHints.StagerOverrides = saved
				if err := st.UpdateTask(ctx, task); !errors.Is(err, tt.wantErr) {
					t.Errorf("UpdateTask err = %v, want %v", err, tt.wantErr)
				}
				got, gerr := st.GetTask(ctx, "task_g")
				if gerr != nil || got == nil || (got.RuntimeHints.StagerOverrides != nil && got.RuntimeHints.StagerOverrides.StorageCredential != "") {
					t.Errorf("stored task after a refused update: %+v, %v", got, gerr)
				}
				return
			}
			if err != nil {
				t.Fatalf("CreateTask: %v", err)
			}
			if err := st.UpdateTask(ctx, task); err != nil {
				t.Fatalf("UpdateTask: %v", err)
			}
		})
	}
}

// ReencryptPlaintextTokens never upgrades a storage token or a task's
// storage credential written in plaintext (no key, --allow-plaintext-tokens):
// once a key is configured (the store "reopened" with one) it clears them,
// the submission's host and the copies on all its tasks, records the time,
// and logs one WARN per submission with its id, never the value. The
// submission and its tasks are readable again; with no storage token left,
// the scheduler fails its Shock tasks with model.StorageCredentialMissing.
func TestReencryptPlaintextTokens_StorageTokenCleared(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()

	st.ConfigureTokenEncryption(nil, false)
	if err := st.CreateSubmission(ctx, storageSubmission("sub_smig", storageService, storageSecretA)); err != nil {
		t.Fatalf("create submission: %v", err)
	}
	for _, id := range []string{"task_smig1", "task_smig2"} {
		if err := st.CreateTask(ctx, storageTask(id, "sub_smig", storageSecretA)); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	// A submission of the same identity without a storage token is untouched.
	if err := st.CreateSubmission(ctx, storageSubmission("sub_smig_none", storageService, "")); err != nil {
		t.Fatalf("create submission without a storage token: %v", err)
	}
	if raw := rawStorageToken(t, st, "sub_smig"); raw != storageSecretA {
		t.Fatalf("setup: storage token not stored in plaintext: %q", raw)
	}

	var logs bytes.Buffer
	st.logger = slog.New(slog.NewTextHandler(&logs, nil))
	st.ConfigureTokenEncryption(testTokenCipher(t), true)
	nSub, nTask, err := st.ReencryptPlaintextTokens(ctx)
	if err != nil {
		t.Fatalf("reencrypt: %v", err)
	}
	if nSub != 0 || nTask != 0 {
		t.Errorf("rewritten (%d,%d), want (0,0): a cleared credential is not a re-encryption", nSub, nTask)
	}
	if raw := rawStorageToken(t, st, "sub_smig"); raw != "" {
		t.Errorf("raw storage_token after reencrypt = %q, want cleared", raw)
	}
	sub, err := st.GetSubmission(ctx, "sub_smig")
	if err != nil {
		t.Fatalf("GetSubmission after the clear: %v", err)
	}
	if sub.StorageToken != "" || sub.StorageHost != "" || sub.StorageTokenPurgedAt == nil {
		t.Errorf("submission after the clear: token set %v, host %q, purged at %v",
			sub.StorageToken != "", sub.StorageHost, sub.StorageTokenPurgedAt)
	}
	for _, id := range []string{"task_smig1", "task_smig2"} {
		// "storage_credential" also matches "storage_credential_host".
		if raw := rawTaskHints(t, st, id); strings.Contains(raw, "storage_credential") || strings.Contains(raw, storageSecretA) {
			t.Errorf("task %s keeps its storage credential or host: %s", id, raw)
		}
		task, err := st.GetTask(ctx, id)
		if err != nil {
			t.Fatalf("GetTask %s after the clear: %v", id, err)
		}
		if so := task.RuntimeHints.StagerOverrides; so != nil && (so.StorageCredential != "" || so.StorageCredentialHost != "") {
			t.Errorf("task %s after the clear: %+v", id, so)
		}
	}
	if other, err := st.GetSubmission(ctx, "sub_smig_none"); err != nil {
		t.Errorf("submission without a storage token: %v", err)
	} else if other.StorageTokenPurgedAt != nil {
		t.Errorf("submission without a storage token: purged at %v", other.StorageTokenPurgedAt)
	}

	out := logs.String()
	if strings.Contains(out, storageSecretA) {
		t.Errorf("the log contains the storage token: %s", out)
	}
	var warns int
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, "id=sub_smig") {
			warns++
		}
	}
	if warns != 1 {
		t.Errorf("%d WARN lines for sub_smig, want one per submission: %s", warns, out)
	}

	// A second run finds nothing left to clear.
	logs.Reset()
	if _, _, err := st.ReencryptPlaintextTokens(ctx); err != nil {
		t.Fatalf("second reencrypt: %v", err)
	}
	if strings.Contains(logs.String(), "level=WARN") {
		t.Errorf("second run warned again: %s", logs.String())
	}
}

// The raw start-up scrub of terminal task rows removes the storage
// credential and its host, and keeps a non-terminal task's.
func TestScrubTerminalTaskCredentialsRaw_StorageCredential(t *testing.T) {
	st := testStore(t)
	st.ConfigureTokenEncryption(testTokenCipher(t), true)
	ctx := context.Background()
	if err := st.CreateSubmission(ctx, storageSubmission("sub_raw", storageService, storageSecretA)); err != nil {
		t.Fatalf("create submission: %v", err)
	}
	done := storageTask("task_raw_done", "sub_raw", storageSecretA)
	done.State = model.TaskStateSuccess
	failed := storageTask("task_raw_failed", "sub_raw", storageSecretA)
	failed.State = model.TaskStateFailed
	live := storageTask("task_raw_live", "sub_raw", storageSecretA)
	for _, task := range []*model.Task{done, failed, live} {
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatalf("create %s: %v", task.ID, err)
		}
	}
	n, err := st.ScrubTerminalTaskCredentialsRaw(ctx)
	if err != nil || n != 2 {
		t.Fatalf("ScrubTerminalTaskCredentialsRaw = %d, %v; want 2", n, err)
	}
	for _, id := range []string{"task_raw_done", "task_raw_failed"} {
		// "storage_credential" also matches "storage_credential_host".
		if raw := rawTaskHints(t, st, id); strings.Contains(raw, "storage_credential") {
			t.Errorf("terminal task %s keeps its storage credential or host: %s", id, raw)
		}
		got, err := st.GetTask(ctx, id)
		if err != nil || (got.RuntimeHints.StagerOverrides != nil &&
			(got.RuntimeHints.StagerOverrides.StorageCredential != "" || got.RuntimeHints.StagerOverrides.StorageCredentialHost != "")) {
			t.Errorf("terminal task %s after the scrub: %+v %v", id, got, err)
		}
	}
	got, err := st.GetTask(ctx, "task_raw_live")
	if err != nil || got.RuntimeHints.StagerOverrides.StorageCredential != storageSecretA || got.RuntimeHints.StagerOverrides.StorageCredentialHost != storageHost {
		t.Errorf("non-terminal task lost its credential: %+v %v", got, err)
	}
	if n, err := st.ScrubTerminalTaskCredentialsRaw(ctx); err != nil || n != 0 {
		t.Errorf("second pass = %d, %v; want 0", n, err)
	}
}

func TestScrubTaskSecretsForSubmission_StorageCredential(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.CreateSubmission(ctx, storageSubmission("sub_scr", storageService, storageSecretA)); err != nil {
		t.Fatalf("create submission: %v", err)
	}
	if err := st.CreateTask(ctx, storageTask("task_scr", "sub_scr", storageSecretA)); err != nil {
		t.Fatalf("create task: %v", err)
	}
	n, err := st.ScrubTaskSecretsForSubmission(ctx, "sub_scr")
	if err != nil || n != 1 {
		t.Fatalf("ScrubTaskSecretsForSubmission = %d, %v; want 1", n, err)
	}
	got, err := st.GetTask(ctx, "task_scr")
	if err != nil || (got.RuntimeHints.StagerOverrides != nil &&
		(got.RuntimeHints.StagerOverrides.StorageCredential != "" || got.RuntimeHints.StagerOverrides.StorageCredentialHost != "")) {
		t.Fatalf("storage credential not scrubbed: %+v %v", got, err)
	}
}

// The retention sweep lists a terminal submission whose only secret is its
// storage token (StorageHost tells it), and PurgeSubmissionSecrets clears it
// with its host and records that it had one.
func TestPurgeSubmissionSecrets_StorageToken(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	done := storageSubmission("sub_pdone", storageService, storageSecretA)
	done.State = model.SubmissionStateCompleted
	live := storageSubmission("sub_plive", storageService, storageSecretB)
	plain := storageSubmission("sub_pplain", storageService, "")
	plain.State = model.SubmissionStateCompleted
	for _, s := range []*model.Submission{done, live, plain} {
		if err := st.CreateSubmission(ctx, s); err != nil {
			t.Fatalf("create %s: %v", s.ID, err)
		}
	}
	listed := func() map[string]bool {
		subs, err := st.ListSubmissionsWithSecretsForRetention(ctx)
		if err != nil {
			t.Fatalf("list for retention: %v", err)
		}
		m := map[string]bool{}
		for _, s := range subs {
			m[s.ID] = true
			if s.StorageToken != "" {
				t.Errorf("retention list returns a storage token for %s", s.ID)
			}
			if s.ID == "sub_pdone" && s.StorageHost != storageHost {
				t.Errorf("retention list: storage host %q, want %q", s.StorageHost, storageHost)
			}
		}
		return m
	}
	if got := listed(); !got["sub_pdone"] || got["sub_plive"] || got["sub_pplain"] {
		t.Fatalf("retention list = %v, want only sub_pdone", got)
	}
	now := time.Now().UTC()
	if err := st.PurgeSubmissionSecrets(ctx, "sub_pdone", now); err != nil {
		t.Fatalf("purge: %v", err)
	}
	sub, err := st.GetSubmission(ctx, "sub_pdone")
	if err != nil || sub.StorageToken != "" || sub.StorageHost != "" || sub.SecretsPurgedAt == nil || sub.StorageTokenPurgedAt == nil {
		t.Fatalf("after purge: %+v %v", sub, err)
	}
	if raw := rawStorageToken(t, st, "sub_pdone"); raw != "" {
		t.Errorf("raw storage_token after purge = %q", raw)
	}
	if got := listed(); got["sub_pdone"] {
		t.Error("a purged submission is still listed for retention")
	}

	// A submission that never had one: no storage-token record.
	if err := st.PurgeSubmissionSecrets(ctx, "sub_pplain", now); err != nil {
		t.Fatalf("purge plain: %v", err)
	}
	if sub, err := st.GetSubmission(ctx, "sub_pplain"); err != nil || sub.StorageTokenPurgedAt != nil {
		t.Errorf("plain submission after purge: storage token purged at %v, %v", sub.StorageTokenPurgedAt, err)
	}
}

// ClearSubmissionStorageToken clears only the storage token and its host and
// records it; the secrets and secrets_purged_at stay.
func TestClearSubmissionStorageToken(t *testing.T) {
	st := testStore(t)
	st.ConfigureTokenEncryption(testTokenCipher(t), true)
	ctx := context.Background()
	sub := storageSubmission("sub_clr", storageService, storageSecretA)
	sub.State = model.SubmissionStateCompleted
	sub.Secrets = map[string]string{"API_KEY": "kept-secret"}
	sub.SecretNames = []string{"API_KEY"}
	if err := st.CreateSubmission(ctx, sub); err != nil {
		t.Fatalf("create: %v", err)
	}
	now := time.Now().UTC()
	cleared, err := st.ClearSubmissionStorageToken(ctx, "sub_clr", now)
	if err != nil || !cleared {
		t.Fatalf("ClearSubmissionStorageToken = %v, %v", cleared, err)
	}
	got, err := st.GetSubmission(ctx, "sub_clr")
	if err != nil {
		t.Fatal(err)
	}
	if got.StorageToken != "" || got.StorageHost != "" || got.StorageTokenPurgedAt == nil {
		t.Errorf("storage token not cleared: host %q, purged at %v", got.StorageHost, got.StorageTokenPurgedAt)
	}
	if got.SecretsPurgedAt != nil || got.SecretsState() != "present" || got.Secrets["API_KEY"] != "kept-secret" {
		t.Errorf("the secrets were touched: state %s, purged at %v", got.SecretsState(), got.SecretsPurgedAt)
	}
	if cleared, err := st.ClearSubmissionStorageToken(ctx, "sub_clr", now); err != nil || cleared {
		t.Errorf("second clear = %v, %v; want false, nil", cleared, err)
	}
	if _, err := st.ClearSubmissionStorageToken(ctx, "sub_missing", now); err == nil {
		t.Error("clearing an unknown submission succeeded")
	}

	// A submission that is not terminal (re-activated since the retention
	// list was read) keeps its token: no clear, no error.
	running := storageSubmission("sub_clr_run", storageService, storageSecretB)
	running.State = model.SubmissionStateRunning
	if err := st.CreateSubmission(ctx, running); err != nil {
		t.Fatalf("create running: %v", err)
	}
	if cleared, err := st.ClearSubmissionStorageToken(ctx, "sub_clr_run", now); err != nil || cleared {
		t.Errorf("clear of a RUNNING submission = %v, %v; want false, nil", cleared, err)
	}
	got, err = st.GetSubmission(ctx, "sub_clr_run")
	if err != nil {
		t.Fatal(err)
	}
	if got.StorageToken != storageSecretB || got.StorageHost != storageHost || got.StorageTokenPurgedAt != nil {
		t.Errorf("RUNNING submission after the clear: token kept %v, host %q, purged at %v",
			got.StorageToken == storageSecretB, got.StorageHost, got.StorageTokenPurgedAt)
	}
}
