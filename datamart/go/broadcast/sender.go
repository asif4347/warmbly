package datamartbroadcast

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog/log"

	"github.com/warmbly/warmbly/internal/errx"
	"github.com/warmbly/warmbly/internal/models"
)

type claimed struct {
	id        uuid.UUID
	contactID *uuid.UUID
	email     string
}

// tick is one second of work: start what is due, then send at most one
// second's worth of email across every broadcast.
func (s *Service) tick(ctx context.Context) error {
	if err := s.launchDue(ctx); err != nil {
		return err
	}
	if err := s.settle(ctx); err != nil {
		return err
	}
	if time.Now().Before(s.holdUntil()) {
		return nil
	}
	rows, err := s.db.Query(ctx, broadcastRow+`
		WHERE b.status = 'sending' AND d.verified_at IS NOT NULL AND d.paused_at IS NULL
		ORDER BY b.started_at LIMIT 50`)
	if err != nil {
		return err
	}
	active, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*Broadcast, error) { return scanBroadcast(r) })
	if err != nil || len(active) == 0 {
		return err
	}
	budget := s.perSecond(ctx)
	for i, b := range active {
		// What one broadcast leaves unused goes to the next.
		share := int(math.Ceil(float64(budget) / float64(len(active)-i)))
		if share <= 0 {
			break
		}
		sent, err := s.sendBatch(ctx, b, share)
		if err != nil {
			return err
		}
		budget -= sent
		if time.Now().Before(s.holdUntil()) {
			break
		}
	}
	return nil
}

func (s *Service) holdUntil() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.holdAll
}

func (s *Service) hold(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := time.Now().Add(d); t.After(s.holdAll) {
		s.holdAll = t
	}
}

// perSecond is our rate, kept under what the SES account allows, and zero
// when the account is close to its daily limit or switched off.
func (s *Service) perSecond(ctx context.Context) int {
	s.mu.Lock()
	acct, age := s.account, time.Since(s.accounts)
	s.mu.Unlock()
	if age > time.Minute {
		fresh, err := s.ses.Account(ctx)
		if err != nil {
			log.Warn().Err(err).Msg("datamart broadcasts: could not read the SES account")
			if age > 15*time.Minute {
				return 0
			}
		} else {
			acct = fresh
			s.mu.Lock()
			s.account, s.accounts = fresh, time.Now()
			s.mu.Unlock()
		}
	}
	if !acct.Enabled || (acct.Max24h > 0 && acct.Sent24h >= acct.Max24h*0.95) {
		return 0
	}
	n := s.cfg.RatePerSecond
	if acct.Rate > 0 {
		n = min(n, max(int(acct.Rate*0.8), 1))
	}
	return n
}

func (s *Service) launchDue(ctx context.Context) error {
	rows, err := s.db.Query(ctx, broadcastRow+` WHERE b.status = 'scheduled' AND b.scheduled_at <= now() ORDER BY b.scheduled_at LIMIT 5`)
	if err != nil {
		return err
	}
	due, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*Broadcast, error) { return scanBroadcast(r) })
	if err != nil {
		return err
	}
	for _, b := range due {
		var xerr *errx.Error
		if !s.Available(b.orgID) {
			xerr = errOff
		} else {
			xerr = s.launch(ctx, b)
		}
		if xerr == nil {
			continue
		}
		if xerr.Code == errx.Internal {
			return xerr
		}
		// Not sendable any more (domain stopped, list empty): back to a draft
		// that says why, rather than retrying every second.
		if _, err := s.db.Exec(ctx, `UPDATE datamart.broadcasts SET status = 'draft', scheduled_at = NULL, status_reason = $2, updated_at = now() WHERE id = $1 AND status = 'scheduled'`,
			b.ID, "Did not start as scheduled: "+xerr.Message); err != nil {
			return err
		}
	}
	return nil
}

// settle closes out sends whose answer never came, and finished broadcasts.
// A send left open by a crash may have gone out, so it is never tried again.
func (s *Service) settle(ctx context.Context) error {
	if _, err := s.db.Exec(ctx, `
		UPDATE datamart.broadcast_recipients SET status = 'unknown', sent_at = COALESCE(sent_at, claimed_at), reason = 'no answer from the email service'
		WHERE status = 'sending' AND claimed_at < $1`, time.Now().Add(-stuckAfter)); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, `
		UPDATE datamart.broadcasts b SET status = 'done', finished_at = now(), updated_at = now()
		WHERE status = 'sending' AND NOT EXISTS (
			SELECT 1 FROM datamart.broadcast_recipients r WHERE r.broadcast_id = b.id AND r.status IN ('queued', 'sending'))`)
	return err
}

// claim takes the next people in line, never more than the domain's or the
// workspace's allowance. The lock makes that hold across backend processes.
func (s *Service) claim(ctx context.Context, b *Broadcast, want int) ([]claimed, *Domain, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('datamart-broadcast-org:' || $1::text, 0))`, b.orgID); err != nil {
		return nil, nil, err
	}
	d, err := scanDomain(tx.QueryRow(ctx, `SELECT `+domainColumns+` FROM datamart.broadcast_domains WHERE id = $1`, b.DomainID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	if err := s.quickUsage(ctx, tx, d); err != nil {
		return nil, nil, err
	}
	var month int
	if err := tx.QueryRow(ctx, `
		SELECT count(*)::int FROM datamart.broadcast_recipients
		WHERE organization_id = $1 AND claimed_at >= date_trunc('month', now()) AND status IN ('sending', 'sent', 'unknown')`, b.orgID).Scan(&month); err != nil {
		return nil, nil, err
	}
	n := min(want, d.DailyCap-d.SentToday, s.cfg.OrgMonthly-month)
	if n <= 0 || !d.Verified || d.PausedAt != nil {
		return nil, d, nil
	}
	rows, err := tx.Query(ctx, `
		UPDATE datamart.broadcast_recipients SET status = 'sending', claimed_at = now()
		WHERE id IN (
			SELECT r.id FROM datamart.broadcast_recipients r JOIN datamart.broadcasts b ON b.id = r.broadcast_id
			WHERE r.broadcast_id = $1 AND r.status = 'queued' AND b.status = 'sending'
			ORDER BY r.position LIMIT $2 FOR UPDATE OF r SKIP LOCKED)
		RETURNING id, contact_id, email`, b.ID, n)
	if err != nil {
		return nil, nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (claimed, error) {
		var c claimed
		return c, r.Scan(&c.id, &c.contactID, &c.email)
	})
	if err != nil {
		return nil, nil, err
	}
	return out, d, tx.Commit(ctx)
}

const parallelSends = 5

// sendBatch sends to up to want people and returns how many it took on.
func (s *Service) sendBatch(ctx context.Context, b *Broadcast, want int) (int, error) {
	batch, d, err := s.claim(ctx, b, want)
	if err != nil || len(batch) == 0 {
		return 0, err
	}
	// From here on people are claimed, so a shutdown must not cut a send short
	// of being recorded.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()

	ids := make([]uuid.UUID, 0, len(batch))
	for _, c := range batch {
		if c.contactID != nil {
			ids = append(ids, *c.contactID)
		}
	}
	people, skip, err := s.contactsByID(ctx, b.orgID, ids)
	if err != nil {
		// Nothing was sent yet, so everyone goes back in line.
		for _, c := range batch {
			_ = s.requeue(ctx, c.id)
		}
		return 0, err
	}

	var wg sync.WaitGroup
	slots := make(chan struct{}, parallelSends)
	for _, c := range batch {
		why, person := "contact deleted", models.Contact{}
		if c.contactID != nil {
			if p, ok := people[*c.contactID]; ok {
				person, why = p, skip[*c.contactID]
			}
		}
		if why != "" {
			s.finish(ctx, c.id, "skipped", why, "")
			continue
		}
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			s.sendOne(ctx, b, d.Domain, c, person)
		}()
	}
	wg.Wait()
	return len(batch), nil
}

func (s *Service) sendOne(ctx context.Context, b *Broadcast, domain string, c claimed, person models.Contact) {
	id, serr := s.ses.Send(ctx, s.compose(b, domain, c.id, c.email, person))
	if serr == nil {
		s.finish(ctx, c.id, "sent", "", id)
		return
	}
	l := log.Warn().Err(serr.Err).Str("broadcast_id", b.ID.String()).Str("domain", domain)
	switch serr.Kind {
	case failRejected:
		l.Msg("datamart broadcasts: SES refused one email")
		s.finish(ctx, c.id, "failed", clip(serr.Error(), 300), "")
		s.stopIfFailing(ctx, b)
	case failThrottled:
		s.hold(3 * time.Second)
		_ = s.requeue(ctx, c.id)
	case failQuota:
		l.Msg("datamart broadcasts: SES daily quota reached")
		s.hold(15 * time.Minute)
		_ = s.requeue(ctx, c.id)
	case failBlocked:
		l.Msg("datamart broadcasts: SES will not send for this domain")
		_ = s.requeue(ctx, c.id)
		s.pauseBroadcast(ctx, b.ID, "The email service is not accepting email from "+domain+" right now. The Datamart team can see why.")
	default:
		l.Msg("datamart broadcasts: no answer from SES")
		s.finish(ctx, c.id, "unknown", "no answer from the email service", "")
	}
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func (s *Service) requeue(ctx context.Context, id uuid.UUID) error {
	_, err := s.db.Exec(ctx, `UPDATE datamart.broadcast_recipients SET status = 'queued', claimed_at = NULL WHERE id = $1 AND status = 'sending'`, id)
	return err
}

// finish records a result. It tries a few times: a lost "sent" would only be
// closed later as unknown, never resent.
func (s *Service) finish(ctx context.Context, id uuid.UUID, status, reason, messageID string) {
	var err error
	for i := range 3 {
		_, err = s.db.Exec(ctx, `
			UPDATE datamart.broadcast_recipients
			SET status = $2, reason = $3, ses_message_id = $4,
			    sent_at = CASE WHEN $2 IN ('sent', 'unknown') THEN now() END,
			    claimed_at = CASE WHEN $2 IN ('sent', 'unknown') THEN claimed_at END
			WHERE id = $1 AND status = 'sending'`, id, status, reason, messageID)
		if err == nil {
			return
		}
		time.Sleep(time.Duration(i+1) * 200 * time.Millisecond)
	}
	log.Error().Err(err).Str("recipient_id", id.String()).Str("status", status).Msg("datamart broadcasts: could not record a send")
}

func (s *Service) pauseBroadcast(ctx context.Context, id uuid.UUID, reason string) {
	if _, err := s.db.Exec(ctx, `UPDATE datamart.broadcasts SET status = 'paused', status_reason = $2, updated_at = now() WHERE id = $1 AND status = 'sending'`, id, reason); err != nil {
		log.Error().Err(err).Msg("datamart broadcasts: could not pause a broadcast")
	}
}

// stopIfFailing pauses a broadcast SES keeps refusing: the email itself is the
// problem, and going on would only burn through the list.
func (s *Service) stopIfFailing(ctx context.Context, b *Broadcast) {
	var failed, sent int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status = 'failed'), count(*) FILTER (WHERE status = 'sent') FROM datamart.broadcast_recipients WHERE broadcast_id = $1`, b.ID).Scan(&failed, &sent); err != nil {
		return
	}
	if failed >= 20 && failed > sent/20 {
		s.pauseBroadcast(ctx, b.ID, "The email service refused several of these emails in a row, so sending was paused. Check the content and try again.")
	}
}

// SendTest sends the draft to the person writing it, filled in with the first
// matching contact's details so the personalisation can be checked.
func (s *Service) SendTest(ctx context.Context, orgID, id uuid.UUID, to string) *errx.Error {
	if !s.Available(orgID) {
		return errOff
	}
	b, xerr := s.get(ctx, s.db, orgID, id)
	if xerr != nil {
		return xerr
	}
	draft := *b
	if draft.FooterAddress == "" {
		draft.FooterAddress = "Your postal address"
	}
	if len(draft.SegmentIDs) == 0 {
		draft.SegmentIDs = []uuid.UUID{uuid.Nil}
	}
	d, xerr := s.ready(ctx, &draft)
	if xerr != nil {
		return xerr
	}
	person := models.Contact{FirstName: "Sam", LastName: "Taylor", Email: to, Company: "Example Co", CustomFields: map[string]string{}}
	if list, args, err := s.audienceSQL(ctx, b); err == nil {
		var cid uuid.UUID
		if s.db.QueryRow(ctx, `SELECT x.id FROM (`+list+`) x WHERE skip = '' ORDER BY sort_key DESC NULLS LAST LIMIT 1`, args...).Scan(&cid) == nil {
			if people, _, err := s.contactsByID(ctx, orgID, []uuid.UUID{cid}); err == nil {
				if p, ok := people[cid]; ok {
					person = p
				}
			}
		}
	}
	person.ID = uuid.Nil // a test's unsubscribe link says it is a test and does nothing
	m := s.compose(&draft, d.Domain, uuid.Nil, to, person)
	m.Subject = "[Test] " + m.Subject
	if _, serr := s.ses.Send(ctx, m); serr != nil {
		log.Warn().Err(serr.Err).Msg("datamart broadcasts: test email failed")
		return errx.New(errx.ServiceUnavailable, "The test email could not be sent. Please try again in a minute.")
	}
	return nil
}
