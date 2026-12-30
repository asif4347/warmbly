package datamartbroadcast

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/warmbly/warmbly/internal/errx"
	"github.com/warmbly/warmbly/internal/models"
	"github.com/warmbly/warmbly/internal/pkg/displayname"
	"github.com/warmbly/warmbly/internal/pkg/mailhtml"
	"github.com/warmbly/warmbly/internal/repository"
	"github.com/warmbly/warmbly/internal/tasks"
)

const (
	maxBodyBytes = 500 << 10
	maxAudience  = 500000

	// We told AWS that addresses are checked before a list is emailed. A few
	// always stay inconclusive, and a handful of people is not a list.
	checkedFrom       = 50
	maxUncheckedShare = 0.2

	orderNewest   = "newest"
	orderField    = "field"
	statusDraft   = "draft"
	statusSending = "sending"
)

// Stats is what happened to a broadcast's recipients.
type Stats struct {
	Total        int `json:"total"`
	Queued       int `json:"queued"`
	Sent         int `json:"sent"`
	Delivered    int `json:"delivered"`
	Opened       int `json:"opened"`
	Clicked      int `json:"clicked"`
	Bounced      int `json:"bounced"`
	Complained   int `json:"complained"`
	Unsubscribed int `json:"unsubscribed"`
	Skipped      int `json:"skipped"`
	Failed       int `json:"failed"`
}

type Broadcast struct {
	ID               uuid.UUID   `json:"id"`
	Name             string      `json:"name"`
	DomainID         *uuid.UUID  `json:"domain_id"`
	Domain           string      `json:"domain"`
	FromName         string      `json:"from_name"`
	FromLocal        string      `json:"from_local"`
	ReplyTo          string      `json:"reply_to"`
	Subject          string      `json:"subject"`
	Preheader        string      `json:"preheader"`
	BodyHTML         string      `json:"body_html"`
	BodyCode         bool        `json:"body_code"`
	FooterAddress    string      `json:"footer_address"`
	TrackClicks      bool        `json:"track_clicks"`
	SegmentIDs       []uuid.UUID `json:"segment_ids"`
	SendOrder        string      `json:"send_order"`
	OrderField       string      `json:"order_field"`
	Status           string      `json:"status"`
	StatusReason     string      `json:"status_reason"`
	PermissionSource string      `json:"permission_source"`
	ScheduledAt      *time.Time  `json:"scheduled_at"`
	StartedAt        *time.Time  `json:"started_at"`
	FinishedAt       *time.Time  `json:"finished_at"`
	CreatedAt        time.Time   `json:"created_at"`
	UpdatedAt        time.Time   `json:"updated_at"`
	Stats            Stats       `json:"stats"`

	orgID     uuid.UUID
	createdBy *uuid.UUID
}

// Write is a partial edit of a draft: a nil field is left as it is.
type Write struct {
	Name          *string      `json:"name"`
	DomainID      *uuid.UUID   `json:"domain_id"`
	FromName      *string      `json:"from_name"`
	FromLocal     *string      `json:"from_local"`
	ReplyTo       *string      `json:"reply_to"`
	Subject       *string      `json:"subject"`
	Preheader     *string      `json:"preheader"`
	BodyHTML      *string      `json:"body_html"`
	BodyCode      *bool        `json:"body_code"`
	FooterAddress *string      `json:"footer_address"`
	TrackClicks   *bool        `json:"track_clicks"`
	SegmentIDs    *[]uuid.UUID `json:"segment_ids"`
	SendOrder     *string      `json:"send_order"`
	OrderField    *string      `json:"order_field"`
}

// Start is the launch request. Permission is the person's own statement that
// this list asked for marketing email, with where it came from.
type Start struct {
	Permission  bool       `json:"permission"`
	Source      string     `json:"source"`
	ScheduledAt *time.Time `json:"scheduled_at"`
}

// broadcastRow reads a broadcast without counting its recipients, which the
// sender does every second; broadcastSelect adds the counts people look at.
const (
	broadcastCols = `
	SELECT b.id, b.organization_id, b.name, b.domain_id, COALESCE(d.domain, ''), b.from_name, b.from_local, b.reply_to, b.subject, b.preheader,
	       b.body_html, b.body_code, b.footer_address, b.track_clicks, b.segment_ids, b.send_order, b.order_field, b.status, b.status_reason,
	       b.permission_source, b.scheduled_at, b.started_at, b.finished_at, b.created_by, b.created_at, b.updated_at,`
	broadcastFrom = `
	FROM datamart.broadcasts b
	LEFT JOIN datamart.broadcast_domains d ON d.id = b.domain_id`

	broadcastRow    = broadcastCols + ` 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0` + broadcastFrom
	broadcastSelect = broadcastCols + `
	       r.total, r.queued, r.sent, r.delivered, r.opened, r.clicked, r.bounced, r.complained, r.unsubscribed, r.skipped, r.failed` + broadcastFrom + `
	CROSS JOIN LATERAL (
	    SELECT count(*)::int AS total,
	           (count(*) FILTER (WHERE status IN ('queued', 'sending')))::int AS queued,
	           (count(*) FILTER (WHERE status IN ('sent', 'unknown')))::int AS sent,
	           count(delivered_at)::int AS delivered, count(opened_at)::int AS opened, count(clicked_at)::int AS clicked,
	           count(bounced_at)::int AS bounced, count(complained_at)::int AS complained, count(unsubscribed_at)::int AS unsubscribed,
	           (count(*) FILTER (WHERE status = 'skipped'))::int AS skipped,
	           (count(*) FILTER (WHERE status = 'failed'))::int AS failed
	    FROM datamart.broadcast_recipients WHERE broadcast_id = b.id
	) r`
)

func scanBroadcast(row pgx.Row) (*Broadcast, error) {
	var b Broadcast
	err := row.Scan(&b.ID, &b.orgID, &b.Name, &b.DomainID, &b.Domain, &b.FromName, &b.FromLocal, &b.ReplyTo, &b.Subject, &b.Preheader,
		&b.BodyHTML, &b.BodyCode, &b.FooterAddress, &b.TrackClicks, &b.SegmentIDs, &b.SendOrder, &b.OrderField, &b.Status, &b.StatusReason,
		&b.PermissionSource, &b.ScheduledAt, &b.StartedAt, &b.FinishedAt, &b.createdBy, &b.CreatedAt, &b.UpdatedAt,
		&b.Stats.Total, &b.Stats.Queued, &b.Stats.Sent, &b.Stats.Delivered, &b.Stats.Opened, &b.Stats.Clicked,
		&b.Stats.Bounced, &b.Stats.Complained, &b.Stats.Unsubscribed, &b.Stats.Skipped, &b.Stats.Failed)
	if err != nil {
		return nil, err
	}
	if b.SegmentIDs == nil {
		b.SegmentIDs = []uuid.UUID{}
	}
	return &b, nil
}

func (s *Service) List(ctx context.Context, orgID uuid.UUID) ([]Broadcast, *errx.Error) {
	if !s.Available(orgID) {
		return nil, errOff
	}
	rows, err := s.db.Query(ctx, broadcastSelect+` WHERE b.organization_id = $1 ORDER BY b.created_at DESC LIMIT 200`, orgID)
	if err != nil {
		return nil, internal(err)
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*Broadcast, error) { return scanBroadcast(r) })
	if err != nil {
		return nil, internal(err)
	}
	out := make([]Broadcast, 0, len(list))
	for _, b := range list {
		b.BodyHTML = ""
		out = append(out, *b)
	}
	return out, nil
}

func (s *Service) Get(ctx context.Context, orgID, id uuid.UUID) (*Broadcast, *errx.Error) {
	if !s.Available(orgID) {
		return nil, errOff
	}
	return s.get(ctx, s.db, orgID, id)
}

func (s *Service) get(ctx context.Context, q querier, orgID, id uuid.UUID) (*Broadcast, *errx.Error) {
	b, err := scanBroadcast(q.QueryRow(ctx, broadcastSelect+` WHERE b.id = $1 AND b.organization_id = $2`, id, orgID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound("broadcast")
	}
	if err != nil {
		return nil, internal(err)
	}
	return b, nil
}

// Create starts a draft from the workspace's last broadcast: the sender and
// the postal address are the same every time.
func (s *Service) Create(ctx context.Context, orgID, userID uuid.UUID, name string) (*Broadcast, *errx.Error) {
	if !s.Available(orgID) {
		return nil, errOff
	}
	name = oneLine(name)
	if name == "" || len(name) > 120 {
		return nil, bad("Give the broadcast a name of up to 120 characters.")
	}
	var id uuid.UUID
	err := s.db.QueryRow(ctx, `
		WITH last AS (
			SELECT domain_id, from_name, from_local, reply_to, footer_address FROM datamart.broadcasts
			WHERE organization_id = $1 ORDER BY created_at DESC LIMIT 1
		)
		INSERT INTO datamart.broadcasts (organization_id, name, created_by, domain_id, from_name, from_local, reply_to, footer_address)
		SELECT $1, $2, $3,
		       COALESCE((SELECT domain_id FROM last), (SELECT id FROM datamart.broadcast_domains WHERE organization_id = $1 ORDER BY verified_at NULLS LAST LIMIT 1)),
		       COALESCE((SELECT from_name FROM last), ''), COALESCE((SELECT from_local FROM last), 'hello'),
		       COALESCE((SELECT reply_to FROM last), ''), COALESCE((SELECT footer_address FROM last), '')
		RETURNING id`, orgID, name, userID).Scan(&id)
	if err != nil {
		return nil, internal(err)
	}
	return s.get(ctx, s.db, orgID, id)
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

var localPart = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9._+-]{0,62}[a-z0-9])?$`)

func (s *Service) Update(ctx context.Context, orgID, id uuid.UUID, w *Write) (*Broadcast, *errx.Error) {
	if !s.Available(orgID) {
		return nil, errOff
	}
	b, xerr := s.get(ctx, s.db, orgID, id)
	if xerr != nil {
		return nil, xerr
	}
	if b.Status != statusDraft {
		return nil, conflict("Only a draft can be edited.")
	}
	if xerr := s.apply(ctx, orgID, b, w); xerr != nil {
		return nil, xerr
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE datamart.broadcasts SET name = $3, domain_id = $4, from_name = $5, from_local = $6, reply_to = $7, subject = $8, preheader = $9,
		       body_html = $10, body_code = $11, footer_address = $12, track_clicks = $13, segment_ids = $14, send_order = $15, order_field = $16, updated_at = now()
		WHERE id = $1 AND organization_id = $2 AND status = 'draft'`,
		id, orgID, b.Name, b.DomainID, b.FromName, b.FromLocal, b.ReplyTo, b.Subject, b.Preheader,
		b.BodyHTML, b.BodyCode, b.FooterAddress, b.TrackClicks, b.SegmentIDs, b.SendOrder, b.OrderField)
	if err != nil {
		return nil, internal(err)
	}
	if tag.RowsAffected() == 0 {
		return nil, conflict("Only a draft can be edited.")
	}
	return s.get(ctx, s.db, orgID, id)
}

// apply checks each changed field on its own, so a draft can be saved half
// written; Start is where the whole thing has to hold together.
func (s *Service) apply(ctx context.Context, orgID uuid.UUID, b *Broadcast, w *Write) *errx.Error {
	if w.Name != nil {
		if b.Name = oneLine(*w.Name); b.Name == "" || len(b.Name) > 120 {
			return bad("Give the broadcast a name of up to 120 characters.")
		}
	}
	if w.DomainID != nil {
		if _, xerr := s.domain(ctx, s.db, orgID, *w.DomainID); xerr != nil {
			return xerr
		}
		b.DomainID = w.DomainID
	}
	if w.FromName != nil {
		name := oneLine(*w.FromName)
		if name != "" {
			clean, xerr := displayname.Validate("From name", name, displayname.Person, true)
			if xerr != nil {
				return xerr
			}
			name = clean
		}
		b.FromName = name
	}
	if w.FromLocal != nil {
		if b.FromLocal = strings.ToLower(strings.TrimSpace(*w.FromLocal)); !localPart.MatchString(b.FromLocal) || strings.Contains(b.FromLocal, "..") {
			return bad("The part before the @ can use letters, numbers, dots, dashes and underscores.")
		}
	}
	if w.ReplyTo != nil {
		b.ReplyTo = strings.TrimSpace(*w.ReplyTo)
		if b.ReplyTo != "" {
			a, err := mail.ParseAddress(b.ReplyTo)
			if err != nil || a.Name != "" || a.Address != b.ReplyTo {
				return bad("Enter one email address for replies.")
			}
		}
	}
	if w.Subject != nil {
		if b.Subject = oneLine(*w.Subject); len(b.Subject) > 500 {
			return bad("The subject is too long.")
		}
	}
	if w.Preheader != nil {
		if b.Preheader = oneLine(*w.Preheader); len(b.Preheader) > 300 {
			return bad("The preview text is too long.")
		}
	}
	if w.BodyHTML != nil {
		if b.BodyHTML = *w.BodyHTML; len(b.BodyHTML) > maxBodyBytes {
			return bad("The email is too large. Keep it under 500 KB.")
		}
	}
	if w.BodyCode != nil {
		b.BodyCode = *w.BodyCode
	}
	if w.FooterAddress != nil {
		if b.FooterAddress = oneLine(*w.FooterAddress); len(b.FooterAddress) > 300 {
			return bad("The postal address is too long.")
		}
	}
	if w.TrackClicks != nil {
		b.TrackClicks = *w.TrackClicks
	}
	if w.SegmentIDs != nil {
		if len(*w.SegmentIDs) > 20 {
			return bad("Pick up to 20 segments.")
		}
		var n int
		if err := s.db.QueryRow(ctx, `SELECT count(*) FROM segments WHERE organization_id = $1 AND id = ANY($2)`, orgID, *w.SegmentIDs).Scan(&n); err != nil {
			return internal(err)
		}
		if n != len(*w.SegmentIDs) {
			return bad("One of those segments no longer exists.")
		}
		b.SegmentIDs = *w.SegmentIDs
	}
	if w.SendOrder != nil {
		if *w.SendOrder != orderNewest && *w.SendOrder != orderField {
			return bad("Unknown sending order.")
		}
		b.SendOrder = *w.SendOrder
	}
	if w.OrderField != nil {
		if b.OrderField = strings.TrimSpace(*w.OrderField); len(b.OrderField) > 100 {
			return bad("That field name is too long.")
		}
	}
	return nil
}

func (s *Service) Delete(ctx context.Context, orgID, id uuid.UUID) *errx.Error {
	if !s.Available(orgID) {
		return errOff
	}
	// A broadcast that reached people is a record, and its rows are what the
	// ramp and the stop rules count, so only an unsent one can go.
	tag, err := s.db.Exec(ctx, `
		DELETE FROM datamart.broadcasts b WHERE id = $1 AND organization_id = $2 AND status IN ('draft', 'cancelled')
		  AND NOT EXISTS (SELECT 1 FROM datamart.broadcast_recipients r WHERE r.broadcast_id = b.id AND r.claimed_at IS NOT NULL)`, id, orgID)
	if err != nil {
		return internal(err)
	}
	if tag.RowsAffected() == 0 {
		if _, xerr := s.get(ctx, s.db, orgID, id); xerr != nil {
			return xerr
		}
		return conflict("A broadcast that has started sending stays as a record.")
	}
	return nil
}

// Audience is who a broadcast would reach, before anything is sent.
type Audience struct {
	Matched      int    `json:"matched"`
	WillSend     int    `json:"will_send"`
	Unsubscribed int    `json:"unsubscribed"`
	Suppressed   int    `json:"suppressed"`
	Invalid      int    `json:"invalid"`
	Unchecked    int    `json:"unchecked"`
	NoDate       int    `json:"no_date"`
	NeedsCheck   bool   `json:"needs_check"`
	Days         int    `json:"days"`
	FirstDay     int    `json:"first_day"`
	Example      string `json:"example_date"`
}

// skipReason is the one definition of who never gets a broadcast, used when
// the audience is counted, when it is queued, and again right before sending.
const skipReason = `CASE
	WHEN c.subscribed IS NOT TRUE THEN 'unsubscribed'
	WHEN recipient_suppressed(c.organization_id, c.email) THEN 'suppressed'
	WHEN c.verification_status = 'invalid' THEN 'invalid'
	ELSE '' END`

// orderDate reads a date out of a contact's custom field as sortable text.
// ISO dates and US month/day/year are understood; anything else is no date.
func orderDate(arg int) string {
	v := fmt.Sprintf("trim(c.custom_fields->>$%d)", arg)
	return `CASE
		WHEN ` + v + ` ~ '^\d{4}-\d{1,2}-\d{1,2}' THEN
			split_part(` + v + `, '-', 1) || '-' || lpad(split_part(` + v + `, '-', 2), 2, '0') || '-' || lpad(substring(split_part(` + v + `, '-', 3) FROM '^\d+'), 2, '0')
		WHEN ` + v + ` ~ '^\d{1,2}/\d{1,2}/\d{4}' THEN
			substring(split_part(` + v + `, '/', 3) FROM '^\d{4}') || '-' || lpad(split_part(` + v + `, '/', 1), 2, '0') || '-' || lpad(split_part(` + v + `, '/', 2), 2, '0')
		END`
}

// audienceSQL is the list itself, one row per address, in sending order.
func (s *Service) audienceSQL(ctx context.Context, b *Broadcast) (string, []any, error) {
	clause, args, err := repository.DatamartSegmentClause(ctx, s.db, b.orgID, b.SegmentIDs)
	if err != nil {
		return "", nil, err
	}
	key := "to_char(c.created_at, 'YYYY-MM-DD HH24:MI:SS')"
	if b.SendOrder == orderField {
		args = append(args, b.OrderField)
		key = orderDate(len(args))
	}
	return `SELECT DISTINCT ON (lower(c.email)) c.id, lower(c.email) AS email, ` + key + ` AS sort_key, ` + skipReason + ` AS skip,
		c.verification_status = 'unknown' AS unchecked
		FROM contacts c WHERE c.organization_id = $1 AND c.email LIKE '%_@_%' AND (` + clause + `)
		ORDER BY lower(c.email), c.subscribed ASC NULLS FIRST, c.created_at DESC`, args, nil
}

func (s *Service) Audience(ctx context.Context, orgID, id uuid.UUID) (*Audience, *errx.Error) {
	if !s.Available(orgID) {
		return nil, errOff
	}
	b, xerr := s.get(ctx, s.db, orgID, id)
	if xerr != nil {
		return nil, xerr
	}
	a := &Audience{}
	if len(b.SegmentIDs) == 0 {
		return a, nil
	}
	list, args, err := s.audienceSQL(ctx, b)
	if err != nil {
		return nil, internal(err)
	}
	err = s.db.QueryRow(ctx, `
		SELECT count(*)::int, (count(*) FILTER (WHERE skip = ''))::int, (count(*) FILTER (WHERE skip = 'unsubscribed'))::int,
		       (count(*) FILTER (WHERE skip = 'suppressed'))::int, (count(*) FILTER (WHERE skip = 'invalid'))::int,
		       (count(*) FILTER (WHERE skip = '' AND unchecked))::int, (count(*) FILTER (WHERE skip = '' AND sort_key IS NULL))::int,
		       COALESCE(max(sort_key) FILTER (WHERE skip = ''), '')
		FROM (`+list+`) x`, args...).Scan(&a.Matched, &a.WillSend, &a.Unsubscribed, &a.Suppressed, &a.Invalid, &a.Unchecked, &a.NoDate, &a.Example)
	if err != nil {
		return nil, internal(err)
	}
	a.NeedsCheck = needsCheck(a.Unchecked, a.WillSend)
	start, best, used := s.cfg.RampStart, 0, 0
	if b.DomainID != nil {
		if d, xerr := s.domain(ctx, s.db, orgID, *b.DomainID); xerr == nil {
			best, used = d.best, d.SentToday
		}
	}
	a.Days = daysToSend(a.WillSend, start, s.cfg.DomainDaily, best, used)
	a.FirstDay = min(a.WillSend, max(dailyCap(start, s.cfg.DomainDaily, best, Health{})-used, 0))
	return a, nil
}

func needsCheck(unchecked, people int) bool {
	return people >= checkedFrom && float64(unchecked) > float64(people)*maxUncheckedShare
}

// ready says what is still missing before a broadcast can go out.
func (s *Service) ready(ctx context.Context, b *Broadcast) (*Domain, *errx.Error) {
	switch {
	case b.DomainID == nil:
		return nil, bad("Pick the domain to send from.")
	case b.FromName == "":
		return nil, bad("Add the name people will see this email from.")
	case b.ReplyTo == "":
		return nil, bad("Add the address replies should go to.")
	case b.Subject == "":
		return nil, bad("Add a subject.")
	case strings.TrimSpace(mailhtml.ToPlainText(b.BodyHTML)) == "":
		return nil, bad("Write the email first.")
	case b.FooterAddress == "":
		return nil, bad("Add your business's postal address. The law requires it in marketing emails.")
	case len(b.SegmentIDs) == 0:
		return nil, bad("Pick at least one segment to send to.")
	case b.SendOrder == orderField && b.OrderField == "":
		return nil, bad("Pick the field that holds each contact's last purchase or sign-up date.")
	}
	for _, t := range []string{b.Subject, b.Preheader, b.BodyHTML} {
		if err := tasks.TemplateError(t); err != nil {
			return nil, errx.InvalidTemplate(err)
		}
	}
	d, xerr := s.domain(ctx, s.db, b.orgID, *b.DomainID)
	if xerr != nil {
		return nil, xerr
	}
	if !d.Verified {
		return nil, conflict(d.Domain + " is not verified yet. Finish its DNS records first.")
	}
	if d.PausedAt != nil {
		return nil, conflict(d.Domain + " is stopped: " + d.PauseReason)
	}
	if !s.links.Enabled() {
		return nil, errx.New(errx.ServiceUnavailable, "Unsubscribe links cannot be made on this server, so broadcasts cannot be sent.")
	}
	return d, nil
}

// StartNow launches or schedules a draft.
func (s *Service) StartNow(ctx context.Context, orgID, userID, id uuid.UUID, in *Start) (*Broadcast, *errx.Error) {
	if !s.Available(orgID) {
		return nil, errOff
	}
	b, xerr := s.get(ctx, s.db, orgID, id)
	if xerr != nil {
		return nil, xerr
	}
	if b.Status != statusDraft {
		return nil, conflict("This broadcast has already been started.")
	}
	source := oneLine(in.Source)
	if !in.Permission || len(source) < 5 {
		return nil, bad("Confirm that everyone on this list agreed to get marketing emails from you, and say where the list came from.")
	}
	if len(source) > 500 {
		return nil, bad("Keep the description of where the list came from under 500 characters.")
	}
	if _, xerr := s.ready(ctx, b); xerr != nil {
		return nil, xerr
	}
	if in.ScheduledAt != nil && in.ScheduledAt.After(time.Now().Add(time.Minute)) {
		if in.ScheduledAt.After(time.Now().AddDate(0, 3, 0)) {
			return nil, bad("Schedule a broadcast up to three months ahead.")
		}
		tag, err := s.db.Exec(ctx, `
			UPDATE datamart.broadcasts SET status = 'scheduled', status_reason = '', scheduled_at = $3, permission_source = $4, permission_by = $5, permission_at = now(), updated_at = now()
			WHERE id = $1 AND organization_id = $2 AND status = 'draft'`, id, orgID, *in.ScheduledAt, source, userID)
		if err != nil {
			return nil, internal(err)
		}
		if tag.RowsAffected() == 0 {
			return nil, conflict("This broadcast has already been started.")
		}
		return s.get(ctx, s.db, orgID, id)
	}
	if _, err := s.db.Exec(ctx, `UPDATE datamart.broadcasts SET permission_source = $3, permission_by = $4, permission_at = now(), scheduled_at = NULL WHERE id = $1 AND organization_id = $2 AND status = 'draft'`,
		id, orgID, source, userID); err != nil {
		return nil, internal(err)
	}
	if xerr := s.launch(ctx, b); xerr != nil {
		return nil, xerr
	}
	return s.get(ctx, s.db, orgID, id)
}

// launch freezes the audience into the queue and starts sending. The list is
// read at this moment, so a scheduled broadcast reaches whoever is in the
// segment when it is due.
func (s *Service) launch(ctx context.Context, b *Broadcast) *errx.Error {
	d, xerr := s.ready(ctx, b)
	if xerr != nil {
		return xerr
	}
	list, args, err := s.audienceSQL(ctx, b)
	if err != nil {
		return internal(err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return internal(err)
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `
		UPDATE datamart.broadcasts SET status = 'sending', status_reason = '', started_at = now(), updated_at = now()
		WHERE id = $1 AND status IN ('draft', 'scheduled')`, b.ID)
	if err != nil {
		return internal(err)
	}
	if tag.RowsAffected() == 0 {
		return conflict("This broadcast has already been started.")
	}
	var people, unchecked int
	if err := tx.QueryRow(ctx, `SELECT count(*)::int, (count(*) FILTER (WHERE unchecked))::int FROM (`+list+`) x WHERE skip = ''`, args...).Scan(&people, &unchecked); err != nil {
		return internal(err)
	}
	if needsCheck(unchecked, people) {
		return conflict(fmt.Sprintf("%d of these %d addresses have not been checked. Dead addresses would stop your domain, so the list has to be checked before it is sent. Ask the Datamart team if you need help.", unchecked, people))
	}
	n := len(args)
	args = append(args, b.ID, d.Domain, maxAudience+1)
	if _, err := tx.Exec(ctx, fmt.Sprintf(`
		INSERT INTO datamart.broadcast_recipients (broadcast_id, organization_id, domain, contact_id, email, position, status, reason)
		SELECT $%d, $1, $%d, x.id, x.email, row_number() OVER (ORDER BY x.sort_key DESC NULLS LAST, x.email),
		       CASE WHEN x.skip = '' THEN 'queued' ELSE 'skipped' END, x.skip
		FROM (%s) x LIMIT $%d`, n+1, n+2, list, n+3), args...); err != nil {
		return internal(err)
	}
	var total, queued int
	if err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE status = 'queued') FROM datamart.broadcast_recipients WHERE broadcast_id = $1`, b.ID).Scan(&total, &queued); err != nil {
		return internal(err)
	}
	if total > maxAudience {
		return bad("That is more than 500,000 people. Split the list into smaller segments.")
	}
	if queued == 0 {
		return bad("Nobody in those segments can be emailed: they are empty, unsubscribed, suppressed or invalid.")
	}
	if err := tx.Commit(ctx); err != nil {
		return internal(err)
	}
	return nil
}

// SetStatus pauses, resumes or cancels. Cancelling is final: whoever is still
// queued never gets the email.
func (s *Service) SetStatus(ctx context.Context, orgID, id uuid.UUID, action string) (*Broadcast, *errx.Error) {
	if !s.Available(orgID) {
		return nil, errOff
	}
	var query, refusal string
	switch action {
	case "pause":
		query, refusal = `UPDATE datamart.broadcasts SET status = 'paused', status_reason = '', updated_at = now() WHERE id = $1 AND organization_id = $2 AND status = 'sending'`, "Only a broadcast that is sending can be paused."
	case "resume":
		query, refusal = `UPDATE datamart.broadcasts SET status = 'sending', status_reason = '', updated_at = now() WHERE id = $1 AND organization_id = $2 AND status = 'paused'`, "Only a paused broadcast can be resumed."
	case "unschedule":
		query, refusal = `UPDATE datamart.broadcasts SET status = 'draft', status_reason = '', scheduled_at = NULL, updated_at = now() WHERE id = $1 AND organization_id = $2 AND status = 'scheduled'`, "This broadcast is not scheduled."
	case "cancel":
		query, refusal = `
			WITH b AS (UPDATE datamart.broadcasts SET status = 'cancelled', status_reason = '', finished_at = now(), updated_at = now()
			           WHERE id = $1 AND organization_id = $2 AND status IN ('sending', 'paused', 'scheduled') RETURNING id),
			     q AS (UPDATE datamart.broadcast_recipients SET status = 'skipped', reason = 'cancelled' WHERE broadcast_id IN (SELECT id FROM b) AND status = 'queued')
			SELECT id FROM b`, "This broadcast has already finished."
	default:
		return nil, bad("Unknown action.")
	}
	tag, err := s.db.Exec(ctx, query, id, orgID)
	if err != nil {
		return nil, internal(err)
	}
	b, xerr := s.get(ctx, s.db, orgID, id)
	if xerr != nil {
		return nil, xerr
	}
	if tag.RowsAffected() == 0 {
		return nil, conflict(refusal)
	}
	return b, nil
}

// Recipient is one row of the results list.
type Recipient struct {
	ID        uuid.UUID  `json:"id"`
	ContactID *uuid.UUID `json:"contact_id"`
	Email     string     `json:"email"`
	Status    string     `json:"status"`
	Reason    string     `json:"reason"`
	SentAt    *time.Time `json:"sent_at"`
}

var recipientFilters = map[string]string{
	"queued": "status IN ('queued', 'sending')", "sent": "status IN ('sent', 'unknown')", "delivered": "delivered_at IS NOT NULL", "opened": "opened_at IS NOT NULL",
	"clicked": "clicked_at IS NOT NULL", "bounced": "bounced_at IS NOT NULL", "complained": "complained_at IS NOT NULL",
	"unsubscribed": "unsubscribed_at IS NOT NULL", "skipped": "status = 'skipped'", "failed": "status = 'failed'",
}

func (s *Service) Recipients(ctx context.Context, orgID, id uuid.UUID, filter string, after int) ([]Recipient, int, *errx.Error) {
	if !s.Available(orgID) {
		return nil, 0, errOff
	}
	if _, xerr := s.get(ctx, s.db, orgID, id); xerr != nil {
		return nil, 0, xerr
	}
	where, ok := recipientFilters[filter]
	if !ok {
		return nil, 0, bad("Unknown filter.")
	}
	const page = 50
	rows, err := s.db.Query(ctx, `
		SELECT id, contact_id, email, status, reason, sent_at, position FROM datamart.broadcast_recipients
		WHERE broadcast_id = $1 AND position > $2 AND `+where+` ORDER BY position LIMIT $3`, id, after, page+1)
	if err != nil {
		return nil, 0, internal(err)
	}
	defer rows.Close()
	out, next, last := []Recipient{}, 0, 0
	for rows.Next() {
		var r Recipient
		var pos int
		if err := rows.Scan(&r.ID, &r.ContactID, &r.Email, &r.Status, &r.Reason, &r.SentAt, &pos); err != nil {
			return nil, 0, internal(err)
		}
		if len(out) == page {
			next = last
			break
		}
		out, last = append(out, r), pos
	}
	if err := rows.Err(); err != nil {
		return nil, 0, internal(err)
	}
	return out, next, nil
}

// contactsByID loads what personalising and the last check need.
func (s *Service) contactsByID(ctx context.Context, orgID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]models.Contact, map[uuid.UUID]string, error) {
	rows, err := s.db.Query(ctx, `
		SELECT c.id, c.first_name, c.last_name, c.email, c.company, c.phone, c.custom_fields, `+skipReason+`
		FROM contacts c WHERE c.organization_id = $1 AND c.id = ANY($2)`, orgID, ids)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	people, skip := map[uuid.UUID]models.Contact{}, map[uuid.UUID]string{}
	for rows.Next() {
		var c models.Contact
		var why string
		if err := rows.Scan(&c.ID, &c.FirstName, &c.LastName, &c.Email, &c.Company, &c.Phone, &c.CustomFields, &why); err != nil {
			return nil, nil, err
		}
		people[c.ID], skip[c.ID] = c, why
	}
	return people, skip, rows.Err()
}
