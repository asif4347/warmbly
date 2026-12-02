package repository

// Datamart Warmup: every new self-serve account waits for an operator's
// approval before it can sign in (Asif, 3 Dec 2026). Copied into
// internal/repository/ by datamart/rebrand.py; not part of Warmbly.
//
// The hold reuses the admin ban, so the admin panel's existing Users list and
// Unban button are the review queue and the approval: a held account carries
// BanScopeLogin (refused at every sign-in path) plus DatamartAwaitingApprovalBit,
// which only changes the wording the person sees. Unbanning clears both.

import (
	"context"

	"github.com/google/uuid"
)

// DatamartAwaitingApprovalBit marks a ban as "awaiting approval" rather than a
// suspension. Warmbly's own BanScope bits are the low ones (login 1,
// org create 2, send 4); this one sits far above them.
const DatamartAwaitingApprovalBit uint32 = 1 << 30

// DatamartAwaitingApprovalReason is the user_bans reason the admin panel shows,
// and what the server's approval mailer looks for.
const DatamartAwaitingApprovalReason = "Awaiting approval"

// DatamartHoldForApproval blocks sign-in for a brand new account until an
// operator unbans it. The ban is recorded as made by the first platform admin,
// because user_bans.banned_by is required. A no-op for an account that is
// already banned.
func (r *userRepository) DatamartHoldForApproval(ctx context.Context, userID uuid.UUID) error {
	tx, err := r.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	tag, err := tx.Exec(ctx, `
		UPDATE users
		SET banned_at = NOW(), ban_scope = ban_scope | 1 | $2, updated_at = NOW()
		WHERE id = $1 AND banned_at IS NULL`, userID, DatamartAwaitingApprovalBit)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return nil
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO user_bans (user_id, banned_by, reason, banned_at)
		SELECT $1, a.id, $2, NOW()
		FROM users a
		WHERE a.admin_permissions <> 0 AND a.id <> $1
		ORDER BY a.admin_granted_at NULLS LAST, a.created_at
		LIMIT 1`, userID, DatamartAwaitingApprovalReason)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}
