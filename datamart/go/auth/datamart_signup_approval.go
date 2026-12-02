package auth

// Datamart Warmup: every new self-serve account waits for an operator's
// approval (Asif, 3 Dec 2026). Copied into internal/app/auth/ by
// datamart/rebrand.py; not part of Warmbly. Switched on by
// DATAMART_SIGNUP_APPROVAL=true alongside DISABLE_REGISTRATION=false.
//
// A self-serve signup still gets its own workspace and trial; the account is
// then held (see DatamartHoldForApproval in datamart/go/repository) and the person is told it
// is under review. Invited signups join an existing workspace and are never
// held: whoever invited them already vouched for them.

import (
	"context"
	"os"
	"strings"

	"github.com/google/uuid"
	"github.com/warmbly/warmbly/internal/errx"
	"github.com/warmbly/warmbly/internal/models"
	"github.com/warmbly/warmbly/internal/observability/errs"
	"github.com/warmbly/warmbly/internal/repository"
)

// errDatamartAwaitingApproval is what a held account sees, at signup and at
// every sign-in until it is approved. The web shows it as a panel, not a toast.
var errDatamartAwaitingApproval = errx.NewWithIdentifier(errx.Forbidden, "awaiting_approval",
	"Thanks for signing up. Every new workspace on Datamart Warmup is reviewed before it can be used. "+
		"We will email you as soon as yours is approved, usually within a day.")

func datamartSignupApprovalOn() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("DATAMART_SIGNUP_APPROVAL")), "true")
}

// datamartAwaitingApproval reports whether a ban scope is an approval hold
// rather than a suspension.
func datamartAwaitingApproval(scope uint32) bool {
	return scope&repository.DatamartAwaitingApprovalBit != 0
}

type datamartApprovalHolder interface {
	DatamartHoldForApproval(ctx context.Context, userID uuid.UUID) error
}

// datamartHoldForApproval holds a fresh self-serve account. A failure is
// reported and the signup goes ahead unheld: a lost hold is visible in the
// admin panel, while a failed signup would lose the person.
func (s *authService) datamartHoldForApproval(ctx context.Context, u *models.User) {
	if u == nil || !datamartSignupApprovalOn() {
		return
	}
	holder, ok := s.userRepository.(datamartApprovalHolder)
	if !ok {
		return
	}
	if err := holder.DatamartHoldForApproval(ctx, u.ID); err != nil {
		errs.CaptureException(err)
	}
}

// datamartSignupHeld answers the signup itself: a held account gets the
// review message instead of a session.
func (s *authService) datamartSignupHeld(ctx context.Context, u *models.User) *errx.Error {
	if u == nil || !datamartSignupApprovalOn() {
		return nil
	}
	scope, err := s.userRepository.GetBanState(ctx, u.ID)
	if err != nil {
		return nil
	}
	if datamartAwaitingApproval(scope) {
		return errDatamartAwaitingApproval
	}
	return nil
}
