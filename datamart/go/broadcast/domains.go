package datamartbroadcast

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/rs/zerolog/log"

	"github.com/warmbly/warmbly/internal/errx"
)

const maxDomainsPerOrg = 10

// Domain is one sending domain with its records and what it may send today.
type Domain struct {
	ID          uuid.UUID  `json:"id"`
	OrgID       uuid.UUID  `json:"-"`
	Domain      string     `json:"domain"`
	OwnershipOK bool       `json:"ownership_ok"`
	DKIMOK      bool       `json:"dkim_ok"`
	MailFromOK  bool       `json:"mail_from_ok"`
	DMARCOK     bool       `json:"dmarc_ok"`
	Verified    bool       `json:"verified"`
	VerifiedAt  *time.Time `json:"verified_at"`
	CheckedAt   *time.Time `json:"last_checked_at"`
	PausedAt    *time.Time `json:"paused_at"`
	PauseReason string     `json:"pause_reason"`
	CanResume   bool       `json:"can_resume"`
	RootDomain  bool       `json:"root_domain"`
	Records     []Record   `json:"records"`
	Health      Health     `json:"health"`
	DailyCap    int        `json:"daily_cap"`
	SentToday   int        `json:"sent_today"`
	CreatedAt   time.Time  `json:"created_at"`

	verifyToken string
	dkimTokens  []string
	pauseCount  int
	healthSince time.Time
	best        int
}

const domainColumns = `id, organization_id, domain, verify_token, dkim_tokens, ownership_ok, dkim_ok, mail_from_ok, dmarc_ok,
	verified_at, last_checked_at, paused_at, pause_reason, pause_count, health_since, created_at`

func scanDomain(row pgx.Row) (*Domain, error) {
	var d Domain
	if err := row.Scan(&d.ID, &d.OrgID, &d.Domain, &d.verifyToken, &d.dkimTokens, &d.OwnershipOK, &d.DKIMOK, &d.MailFromOK, &d.DMARCOK,
		&d.VerifiedAt, &d.CheckedAt, &d.PausedAt, &d.PauseReason, &d.pauseCount, &d.healthSince, &d.CreatedAt); err != nil {
		return nil, err
	}
	d.Verified = d.VerifiedAt != nil
	d.RootDomain = isRootDomain(d.Domain)
	d.CanResume = d.PausedAt != nil && d.pauseCount < 2
	return &d, nil
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// usage fills in what the domain sent and may still send. Usage counts by
// domain name, so removing and re-adding a domain does not reset it. A day is
// 24 hours back from now, never a calendar day, so midnight is not a loophole.
func (s *Service) usage(ctx context.Context, q querier, d *Domain) error {
	err := q.QueryRow(ctx, `
		WITH used AS (
			SELECT floor(extract(epoch FROM now() - claimed_at) / 86400)::int AS day, count(*)::int AS n
			FROM datamart.broadcast_recipients
			WHERE domain = $1 AND claimed_at > now() - interval '30 days' AND status IN ('sending', 'sent', 'unknown')
			GROUP BY 1
		)
		SELECT COALESCE((SELECT n FROM used WHERE day = 0), 0), COALESCE((SELECT max(n) FROM used WHERE day > 0), 0)`,
		d.Domain).Scan(&d.SentToday, &d.best)
	if err != nil {
		return err
	}
	err = q.QueryRow(ctx, `
		SELECT count(*)::int, count(bounced_at)::int, count(complained_at)::int
		FROM datamart.broadcast_recipients
		WHERE domain = $1 AND status = 'sent' AND claimed_at > GREATEST(now() - interval '7 days', $2)`,
		d.Domain, d.healthSince).Scan(&d.Health.Sent, &d.Health.Bounced, &d.Health.Complained)
	if err != nil {
		return err
	}
	d.DailyCap = dailyCap(s.cfg.RampStart, s.cfg.DomainDaily, d.best, d.Health)
	return nil
}

// quickUsage is usage for the sender's inner loop: today's count is exact, and
// the month of history behind the ramp is read again only every half minute.
func (s *Service) quickUsage(ctx context.Context, q querier, d *Domain) error {
	s.mu.Lock()
	h, ok := s.history[d.Domain]
	s.mu.Unlock()
	if !ok || time.Since(h.at) > 30*time.Second {
		if err := s.usage(ctx, q, d); err != nil {
			return err
		}
		s.mu.Lock()
		s.history[d.Domain] = history{at: time.Now(), dailyCap: d.DailyCap}
		s.mu.Unlock()
		return nil
	}
	d.DailyCap = h.dailyCap
	return q.QueryRow(ctx, `
		SELECT count(*)::int FROM datamart.broadcast_recipients
		WHERE domain = $1 AND claimed_at > now() - interval '24 hours' AND status IN ('sending', 'sent', 'unknown')`, d.Domain).Scan(&d.SentToday)
}

func (s *Service) ListDomains(ctx context.Context, orgID uuid.UUID) ([]Domain, *errx.Error) {
	if !s.Available(orgID) {
		return nil, errOff
	}
	rows, err := s.db.Query(ctx, `SELECT `+domainColumns+` FROM datamart.broadcast_domains WHERE organization_id = $1 ORDER BY created_at`, orgID)
	if err != nil {
		return nil, internal(err)
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*Domain, error) { return scanDomain(r) })
	if err != nil {
		return nil, internal(err)
	}
	out := make([]Domain, 0, len(list))
	for _, d := range list {
		if err := s.usage(ctx, s.db, d); err != nil {
			return nil, internal(err)
		}
		d.Records = s.cfg.records(d)
		out = append(out, *d)
	}
	return out, nil
}

func (s *Service) domain(ctx context.Context, q querier, orgID, id uuid.UUID) (*Domain, *errx.Error) {
	d, err := scanDomain(q.QueryRow(ctx, `SELECT `+domainColumns+` FROM datamart.broadcast_domains WHERE id = $1 AND organization_id = $2`, id, orgID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound("domain")
	}
	if err != nil {
		return nil, internal(err)
	}
	if err := s.usage(ctx, q, d); err != nil {
		return nil, internal(err)
	}
	d.Records = s.cfg.records(d)
	return d, nil
}

// AddDomain claims a domain for the workspace and returns the records to add.
// Nothing can be sent until this workspace's own ownership record is seen, so
// a claim on somebody else's domain never becomes usable.
func (s *Service) AddDomain(ctx context.Context, orgID, userID uuid.UUID, raw string) (*Domain, *errx.Error) {
	if !s.Available(orgID) {
		return nil, errOff
	}
	name, xerr := s.cfg.cleanDomain(raw)
	if xerr != nil {
		return nil, xerr
	}
	// A claim nobody finished must not hold a domain for ever.
	if _, err := s.db.Exec(ctx, `
		DELETE FROM datamart.broadcast_domains
		WHERE domain = $1 AND organization_id <> $2 AND verified_at IS NULL AND NOT ownership_ok AND created_at < $3`,
		name, orgID, time.Now().Add(-pendingMaxAge)); err != nil {
		return nil, internal(err)
	}
	var count int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM datamart.broadcast_domains WHERE organization_id = $1`, orgID).Scan(&count); err != nil {
		return nil, internal(err)
	}
	if count >= maxDomainsPerOrg {
		return nil, conflict("This workspace already has 10 broadcast domains. Remove one first.")
	}
	token := make([]byte, 16)
	if _, err := rand.Read(token); err != nil {
		return nil, internal(err)
	}
	var id uuid.UUID
	err := s.db.QueryRow(ctx, `
		INSERT INTO datamart.broadcast_domains (organization_id, domain, verify_token, created_by) VALUES ($1, $2, $3, $4)
		ON CONFLICT (domain) DO NOTHING RETURNING id`, orgID, name, hex.EncodeToString(token), userID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, conflict("That domain is already added. If it is not in your list, another workspace is using it: ask the Datamart team.")
	}
	if err != nil {
		return nil, internal(err)
	}
	tokens, err := s.registerDomain(ctx, orgID, name)
	if err != nil {
		if _, derr := s.db.Exec(ctx, `DELETE FROM datamart.broadcast_domains WHERE id = $1`, id); derr != nil {
			log.Error().Err(derr).Msg("datamart broadcasts: could not undo a domain claim")
		}
		if errors.Is(err, errForeignIdentity) {
			return nil, conflict("That domain cannot be used here. Ask the Datamart team for help.")
		}
		log.Error().Err(err).Str("domain", name).Msg("datamart broadcasts: SES would not add the domain")
		return nil, errx.New(errx.ServiceUnavailable, "The email service could not add that domain right now. Please try again in a few minutes.")
	}
	if _, err := s.db.Exec(ctx, `UPDATE datamart.broadcast_domains SET dkim_tokens = $2 WHERE id = $1`, id, tokens); err != nil {
		return nil, internal(err)
	}
	return s.domain(ctx, s.db, orgID, id)
}

func (s *Service) registerDomain(ctx context.Context, orgID uuid.UUID, name string) ([]string, error) {
	if err := s.ses.EnsureTenant(ctx, orgID); err != nil {
		return nil, err
	}
	return s.ses.AddDomain(ctx, orgID, name)
}

// CheckDomain looks at DNS and SES again and stores what it finds.
func (s *Service) CheckDomain(ctx context.Context, orgID, id uuid.UUID) (*Domain, *errx.Error) {
	if !s.Available(orgID) {
		return nil, errOff
	}
	d, xerr := s.domain(ctx, s.db, orgID, id)
	if xerr != nil {
		return nil, xerr
	}
	if err := s.refresh(ctx, d); err != nil {
		log.Warn().Err(err).Str("domain", d.Domain).Msg("datamart broadcasts: domain check failed")
		return nil, errx.New(errx.ServiceUnavailable, "The check could not finish. Please try again in a minute.")
	}
	return s.domain(ctx, s.db, orgID, id)
}

func (s *Service) refresh(ctx context.Context, d *Domain) error {
	state, err := s.ses.DomainState(ctx, d.Domain)
	if err != nil {
		return err
	}
	own, dmarc := true, true
	if !s.cfg.Local() {
		own, dmarc = hasOwnership(ctx, s.txt, d.Domain, d.verifyToken), hasDMARC(ctx, s.txt, d.Domain)
	}
	// Ownership is proven once. Losing it later is only a tidied-up DNS zone;
	// losing DKIM is what stops mail, and that is read from SES every time.
	own = own || d.OwnershipOK
	// All records are needed to start. After that only a lost DKIM stops mail,
	// so one failed DNS lookup never halts a broadcast half way.
	all := own && state.Verified && (d.Verified || (state.MailFrom && dmarc))
	_, err = s.db.Exec(ctx, `
		UPDATE datamart.broadcast_domains
		SET ownership_ok = $2, dkim_ok = $3, mail_from_ok = $4, dmarc_ok = $5, last_checked_at = now(),
		    verified_at = CASE WHEN $6 THEN COALESCE(verified_at, now()) ELSE NULL END
		WHERE id = $1`, d.ID, own, state.Verified, state.MailFrom, dmarc, all)
	return err
}

// checkDueDomains polls claims that are still being set up, and rechecks
// working domains a few times a day.
func (s *Service) checkDueDomains(ctx context.Context) error {
	rows, err := s.db.Query(ctx, `
		SELECT `+domainColumns+` FROM datamart.broadcast_domains
		WHERE (verified_at IS NULL AND (created_at > $1 OR ownership_ok))
		   OR (verified_at IS NOT NULL AND (last_checked_at IS NULL OR last_checked_at < $2))
		ORDER BY last_checked_at NULLS FIRST LIMIT 20`, time.Now().Add(-pendingMaxAge), time.Now().Add(-recheckAfter))
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*Domain, error) { return scanDomain(r) })
	if err != nil {
		return err
	}
	for _, d := range list {
		if err := s.refresh(ctx, d); err != nil {
			log.Warn().Err(err).Str("domain", d.Domain).Msg("datamart broadcasts: domain check failed")
		}
	}
	return nil
}

// ResumeDomain lifts an automatic stop. The first one the workspace may lift
// itself after fixing the list; from the second, an operator has to look.
func (s *Service) ResumeDomain(ctx context.Context, orgID, id uuid.UUID) (*Domain, *errx.Error) {
	if !s.Available(orgID) {
		return nil, errOff
	}
	d, xerr := s.domain(ctx, s.db, orgID, id)
	if xerr != nil {
		return nil, xerr
	}
	if d.PausedAt == nil {
		return d, nil
	}
	if !d.CanResume {
		return nil, errx.New(errx.Forbidden, "This domain has been stopped more than once. Ask the Datamart team to review the list before it sends again.")
	}
	if _, err := s.db.Exec(ctx, `
		UPDATE datamart.broadcast_domains SET paused_at = NULL, pause_reason = '', health_since = now() WHERE id = $1`, id); err != nil {
		return nil, internal(err)
	}
	return s.domain(ctx, s.db, orgID, id)
}

func (s *Service) pauseDomain(ctx context.Context, domain, reason string) error {
	_, err := s.db.Exec(ctx, `
		UPDATE datamart.broadcast_domains SET paused_at = now(), pause_reason = $2, pause_count = pause_count + 1
		WHERE domain = $1 AND paused_at IS NULL`, domain, reason)
	if err == nil {
		log.Warn().Str("domain", domain).Str("reason", reason).Msg("datamart broadcasts: domain stopped")
	}
	return err
}

// stopIfUnhealthy pauses a domain whose bounces or spam reports crossed a line.
func (s *Service) stopIfUnhealthy(ctx context.Context, domain string) error {
	d, err := scanDomain(s.db.QueryRow(ctx, `SELECT `+domainColumns+` FROM datamart.broadcast_domains WHERE domain = $1`, domain))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if d.PausedAt != nil {
		return nil
	}
	if err := s.usage(ctx, s.db, d); err != nil {
		return err
	}
	if reason := d.Health.stopReason(); reason != "" {
		return s.pauseDomain(ctx, domain, reason)
	}
	return nil
}

func (s *Service) RemoveDomain(ctx context.Context, orgID, id uuid.UUID) *errx.Error {
	if !s.Available(orgID) {
		return errOff
	}
	d, xerr := s.domain(ctx, s.db, orgID, id)
	if xerr != nil {
		return xerr
	}
	if d.PausedAt != nil {
		return conflict("A stopped domain cannot be removed. Resume it first, or ask the Datamart team.")
	}
	var busy bool
	if err := s.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM datamart.broadcasts WHERE domain_id = $1 AND status IN ('scheduled', 'sending', 'paused'))`, id).Scan(&busy); err != nil {
		return internal(err)
	}
	if busy {
		return conflict("A broadcast is still using this domain. Cancel it or let it finish first.")
	}
	if err := s.ses.RemoveDomain(ctx, d.Domain); err != nil {
		log.Error().Err(err).Str("domain", d.Domain).Msg("datamart broadcasts: SES would not remove the domain")
		return errx.New(errx.ServiceUnavailable, "The email service could not remove that domain right now. Please try again in a few minutes.")
	}
	if _, err := s.db.Exec(ctx, `DELETE FROM datamart.broadcast_domains WHERE id = $1`, id); err != nil {
		return internal(err)
	}
	return nil
}
