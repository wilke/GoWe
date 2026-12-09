package scheduler

import (
	"context"
	"time"

	"github.com/me/gowe/pkg/model"
)

// secretsRetentionSweepInterval rate-limits sweepSecretsRetention: Tick()
// calls it unconditionally every tick (every few seconds), but
// ListSubmissionsWithSecretsForRetention scans every terminal submission
// still carrying a secret value, which is unnecessary work at tick
// granularity. A minute-old secret is not meaningfully different from a
// one-second-old one for retention purposes.
const secretsRetentionSweepInterval = time.Minute

// defaultStorageTokenKeepTTL is Config.StorageTokenKeepTTL when unset: a
// storage token is never kept forever, also under a "keep" policy.
const defaultStorageTokenKeepTTL = 720 * time.Hour

// sweepSecretsRetention purges secret values for terminal submissions whose
// SecretsRetention policy (see pkg/model.SecretsRetentionPolicy) says they
// are due, and — since children inherit the parent's policy string at
// dispatch time — independently evaluates every child submission that
// itself shows up in the retention list (it is a terminal submission with
// its own non-empty secrets column). Rate-limited to once per minute via
// l.lastSecretsSweep; safe to call every tick.
func (l *Loop) sweepSecretsRetention(ctx context.Context, now time.Time) {
	if !l.lastSecretsSweep.IsZero() && now.Sub(l.lastSecretsSweep) < secretsRetentionSweepInterval {
		return
	}
	l.lastSecretsSweep = now

	subs, err := l.store.ListSubmissionsWithSecretsForRetention(ctx)
	if err != nil {
		l.logger.Error("secrets retention sweep: list submissions", "error", err)
		return
	}

	for _, sub := range subs {
		l.purgeSubmissionSecretsIfDue(ctx, sub, now)
	}
}

// purgeSubmissionSecretsIfDue evaluates sub's retention policy against now
// and purges its secret values when due. Errors are logged, never
// returned: one bad submission (an unparseable policy, a store error) must
// not block the rest of the sweep.
//
// The storage token follows the same policy, except that "keep" keeps it
// only for storageTokenKeepTTL after the submission ended: then the token
// alone is cleared (ClearSubmissionStorageToken, with its host and the
// tasks' copies) while the other secrets stay and the submission is not
// marked purged; a retry or requeue then fails with
// model.StorageCredentialMissing.
func (l *Loop) purgeSubmissionSecretsIfDue(ctx context.Context, sub *model.Submission, now time.Time) {
	policy, err := model.ParseSecretsRetention(sub.SecretsRetention)
	if err != nil {
		l.logger.Warn("secrets retention sweep: invalid policy, skipping",
			"submission_id", sub.ID, "policy", sub.SecretsRetention, "error", err)
		return
	}
	if !secretsPurgeDue(policy, sub, now) {
		if policy.Kind == model.SecretsRetentionKeep && sub.StorageHost != "" &&
			secretsPurgeDue(model.SecretsRetentionPolicy{Kind: model.SecretsRetentionTTL, TTL: l.storageTokenKeepTTL()}, sub, now) {
			l.clearKeptStorageToken(ctx, sub, now)
		}
		return
	}
	if err := l.store.PurgeSubmissionSecrets(ctx, sub.ID, now); err != nil {
		l.logger.Error("secrets retention sweep: purge failed", "submission_id", sub.ID, "error", err)
		return
	}
	// PurgeSubmissionSecrets only clears the submissions row; the per-task
	// subset of secrets delivered to this submission's tasks lives in
	// tasks.runtime_hints and is untouched by it, so a "purged" submission
	// can still have live secret copies at rest on its task rows (#260 H3).
	if _, err := l.store.ScrubTaskSecretsForSubmission(ctx, sub.ID); err != nil {
		l.logger.Error("secrets retention sweep: scrub task secrets failed", "submission_id", sub.ID, "error", err)
	}
	// Never log a name or value — only the submission id and how many
	// names were on it.
	l.logger.Info("secrets retention sweep: purged submission secrets",
		"submission_id", sub.ID, "names", len(sub.SecretNames), "policy", policy.String())
}

// storageTokenKeepTTL is Config.StorageTokenKeepTTL, defaultStorageTokenKeepTTL
// when unset.
func (l *Loop) storageTokenKeepTTL() time.Duration {
	if l.config.StorageTokenKeepTTL > 0 {
		return l.config.StorageTokenKeepTTL
	}
	return defaultStorageTokenKeepTTL
}

// clearKeptStorageToken clears the storage token of a terminal submission
// under a "keep" policy once storageTokenKeepTTL has passed, and the tasks'
// copies of it (the submission is terminal: its tasks hold no other secret
// any more, the terminal scrub removed them). Errors are logged.
func (l *Loop) clearKeptStorageToken(ctx context.Context, sub *model.Submission, now time.Time) {
	cleared, err := l.store.ClearSubmissionStorageToken(ctx, sub.ID, now)
	if err != nil {
		l.logger.Error("secrets retention sweep: clear storage token failed", "submission_id", sub.ID, "error", err)
		return
	}
	if !cleared {
		return
	}
	if _, err := l.store.ScrubTaskSecretsForSubmission(ctx, sub.ID); err != nil {
		l.logger.Error("secrets retention sweep: scrub task credentials failed", "submission_id", sub.ID, "error", err)
	}
	l.logger.Info("secrets retention sweep: cleared the storage token of a submission whose secrets are kept",
		"submission_id", sub.ID, "after", l.storageTokenKeepTTL().String())
}

// secretsPurgeDue reports whether policy says sub's secret values are due
// for purge. sub is already known to be in a terminal state — every result
// from ListSubmissionsWithSecretsForRetention is — so OnTerminal is
// unconditionally true here. TTL is measured from CompletedAt (when the
// submission reached its terminal state); a terminal submission can still
// have a NULL CompletedAt (a pre-#239 row, or any path that terminalizes
// without stamping it), so this falls back to CreatedAt rather than
// retaining the secret forever (model.Submission carries no UpdatedAt to
// prefer instead).
func secretsPurgeDue(policy model.SecretsRetentionPolicy, sub *model.Submission, now time.Time) bool {
	switch policy.Kind {
	case model.SecretsRetentionOnTerminal:
		return true
	case model.SecretsRetentionOnSuccess:
		return sub.State == model.SubmissionStateCompleted
	case model.SecretsRetentionTTL:
		completedAt := sub.CompletedAt
		if completedAt == nil {
			completedAt = &sub.CreatedAt
		}
		return now.Sub(*completedAt) >= policy.TTL
	default: // SecretsRetentionKeep
		return false
	}
}
