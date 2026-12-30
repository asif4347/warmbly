package datamartbroadcast

// Runs against a migrated Postgres with a stand-in for SES:
//
//	DATAMART_TEST_DB=postgres://... go test ./internal/app/datamartbroadcast/

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/warmbly/warmbly/internal/app/unsublink"
	"github.com/warmbly/warmbly/internal/infrastructure/db"
)

type fakeSES struct {
	mu    sync.Mutex
	sent  map[string]int // address -> times
	order []string
	ids   map[string]uuid.UUID // address -> recipient
	fail  func(to string) *sendError
}

func (f *fakeSES) EnsureTenant(context.Context, uuid.UUID) error { return nil }
func (f *fakeSES) AddDomain(context.Context, uuid.UUID, string) ([]string, error) {
	return []string{"a", "b", "c"}, nil
}
func (f *fakeSES) DomainState(context.Context, string) (domainState, error) {
	return domainState{Verified: true, MailFrom: true}, nil
}
func (f *fakeSES) RemoveDomain(context.Context, string) error { return nil }
func (f *fakeSES) Account(context.Context) (accountState, error) {
	return accountState{Max24h: 1e6, Rate: 1000, Enabled: true}, nil
}
func (f *fakeSES) Send(_ context.Context, m outgoing) (string, *sendError) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		if e := f.fail(m.To); e != nil {
			if e.Kind == failUnknown {
				f.sent[m.To]++
			}
			return "", e
		}
	}
	f.sent[m.To]++
	f.order = append(f.order, m.To)
	f.ids[m.To] = m.RecipientID
	return "msg-" + m.RecipientID.String(), nil
}

type world struct {
	*testing.T
	ctx     context.Context
	db      *db.DB
	s       *Service
	ses     *fakeSES
	org     uuid.UUID
	user    uuid.UUID
	domain  *Domain
	segment uuid.UUID
}

func setup(t *testing.T) *world {
	dsn := os.Getenv("DATAMART_TEST_DB")
	if dsn == "" {
		t.Skip("set DATAMART_TEST_DB to a migrated database")
	}
	ctx := context.Background()
	database, err := db.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)
	w := &world{T: t, ctx: ctx, db: database, ses: &fakeSES{sent: map[string]int{}, ids: map[string]uuid.UUID{}}}
	w.org, w.user = w.newOrg()
	w.s = &Service{
		cfg: Config{Region: "us-east-1", TopicARN: "arn:aws:sns:us-east-1:1:t", AllOrgs: true, RatePerSecond: 50, RampStart: 20, DomainDaily: 1000, OrgMonthly: 100000},
		db:  database, ses: w.ses, links: unsublink.New("a-secret-of-enough-length-for-tests", "https://api.example.com"),
		txt: func(_ context.Context, name string) ([]string, error) {
			var token string
			if err := database.QueryRow(ctx, `SELECT verify_token FROM datamart.broadcast_domains WHERE $1 LIKE '%.' || domain`, name).Scan(&token); err != nil {
				return nil, err
			}
			return []string{ownershipValue(token), "v=DMARC1; p=none"}, nil
		},
		history: map[string]history{},
	}
	for range 2 { // building the tables twice must be harmless
		if err := w.s.migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	d, xerr := w.s.AddDomain(ctx, w.org, w.user, "news-"+w.org.String()[:8]+".example.com")
	if xerr != nil {
		t.Fatal(xerr)
	}
	if d.Verified {
		t.Fatal("a new domain must not start verified")
	}
	if w.domain, xerr = w.s.CheckDomain(ctx, w.org, d.ID); xerr != nil || !w.domain.Verified {
		t.Fatalf("domain did not verify: %v", xerr)
	}
	if err := database.QueryRow(ctx, `INSERT INTO segments (organization_id, created_by, name, description, color, match, conditions)
		VALUES ($1, $2, 'Past clients', '', '#64748b', 'all', '[{"field":"company","operator":"equals","value":"List"}]') RETURNING id`, w.org, w.user).Scan(&w.segment); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *world) newOrg() (uuid.UUID, uuid.UUID) {
	var user, org uuid.UUID
	if err := w.db.QueryRow(w.ctx, `SELECT id FROM users LIMIT 1`).Scan(&user); err != nil {
		w.Fatal("the test database needs a user: ", err)
	}
	if err := w.db.QueryRow(w.ctx, `INSERT INTO organizations (name, owner_user_id) VALUES ('Broadcast test', $1) RETURNING id`, user).Scan(&org); err != nil {
		w.Fatal(err)
	}
	w.Cleanup(func() {
		if _, err := w.db.Exec(context.Background(), `DELETE FROM organizations WHERE id = $1`, org); err != nil {
			w.Error("cleanup: ", err)
		}
	})
	return org, user
}

func (w *world) contact(email, extra string) uuid.UUID {
	var id uuid.UUID
	if extra == "" {
		extra = "{}"
	}
	if err := w.db.QueryRow(w.ctx, `INSERT INTO contacts (user_id, organization_id, first_name, last_name, email, company, phone, custom_fields, verification_status)
		VALUES ($1, $2, 'Pat', '', $3, 'List', '', $4::jsonb, 'valid') RETURNING id`, w.user, w.org, email, extra).Scan(&id); err != nil {
		w.Fatal(err)
	}
	return id
}

func (w *world) exec(sql string, args ...any) {
	if _, err := w.db.Exec(w.ctx, sql, args...); err != nil {
		w.Fatal(err)
	}
}

func (w *world) draft() *Broadcast {
	b, xerr := w.s.Create(w.ctx, w.org, w.user, "Win back")
	if xerr != nil {
		w.Fatal(xerr)
	}
	p := func(s string) *string { return &s }
	b, xerr = w.s.Update(w.ctx, w.org, b.ID, &Write{DomainID: &w.domain.ID, FromName: p("Hannah"), ReplyTo: p("h@example.com"), Subject: p("Hi {{.FirstName}}"),
		BodyHTML: p("<p>Hello {{.FirstName}}</p>"), FooterAddress: p("1 Main St"), SegmentIDs: &[]uuid.UUID{w.segment}})
	if xerr != nil {
		w.Fatal(xerr)
	}
	return b
}

func (w *world) start(b *Broadcast) {
	if _, xerr := w.s.StartNow(w.ctx, w.org, w.user, b.ID, &Start{Permission: true, Source: "past clients"}); xerr != nil {
		w.Fatal(xerr)
	}
}

func (w *world) run(ticks int) {
	for range ticks {
		if err := w.s.tick(w.ctx); err != nil {
			w.Fatal(err)
		}
	}
}

func (w *world) stats(b *Broadcast) (*Broadcast, Stats) {
	got, xerr := w.s.Get(w.ctx, w.org, b.ID)
	if xerr != nil {
		w.Fatal(xerr)
	}
	return got, got.Stats
}

func (w *world) event(kind, to, extra string) {
	msg := fmt.Sprintf(`{"eventType":%q,"mail":{"messageId":"m","tags":{"recipient_id":[%q]}}%s}`, kind, w.ses.ids[to], extra)
	if err := w.s.applyEvent(w.ctx, []byte(msg)); err != nil {
		w.Fatal(err)
	}
}

func TestLiveWhoGetsIt(t *testing.T) {
	w := setup(t)
	w.contact("iso@example.com", `{"last_sale":"2025-03-09"}`)
	w.contact("us@example.com", `{"last_sale":"11/2/2025"}`)
	w.contact("nodate@example.com", `{"last_sale":"a while ago"}`)
	w.contact("newest@example.com", `{"last_sale":"2026-01-15 10:00"}`)
	w.contact("gone@example.com", "")
	w.contact("blocked@example.com", "")
	w.contact("dead@example.com", "")
	late := w.contact("late@example.com", "")
	w.exec(`UPDATE contacts SET subscribed = false WHERE organization_id = $1 AND email = 'gone@example.com'`, w.org)
	w.exec(`UPDATE contacts SET verification_status = 'invalid' WHERE organization_id = $1 AND email = 'dead@example.com'`, w.org)
	w.exec(`INSERT INTO suppressed_recipients (organization_id, email, kind, reason, source, metadata) VALUES ($1, 'blocked@example.com', 'email', '', 'manual', '{}')`, w.org)

	b := w.draft()
	order, field := "field", "last_sale"
	b, xerr := w.s.Update(w.ctx, w.org, b.ID, &Write{SendOrder: &order, OrderField: &field})
	if xerr != nil {
		t.Fatal(xerr)
	}
	a, xerr := w.s.Audience(w.ctx, w.org, b.ID)
	if xerr != nil {
		t.Fatal(xerr)
	}
	if a.Matched != 8 || a.WillSend != 5 || a.Unsubscribed != 1 || a.Suppressed != 1 || a.Invalid != 1 || a.NoDate != 2 || a.Days != 1 {
		t.Fatalf("audience = %+v", *a)
	}
	if _, xerr := w.s.StartNow(w.ctx, w.org, w.user, b.ID, &Start{Source: "past clients"}); xerr == nil {
		t.Fatal("started without permission being confirmed")
	}
	w.start(b)
	if _, xerr := w.s.StartNow(w.ctx, w.org, w.user, b.ID, &Start{Permission: true, Source: "past clients"}); xerr == nil {
		t.Fatal("the same broadcast started twice")
	}
	// Opting out after launch but before their turn must still count.
	w.exec(`UPDATE contacts SET subscribed = false WHERE id = $1`, late)
	w.run(3)

	if want := []string{"newest@example.com", "us@example.com", "iso@example.com"}; len(w.ses.sent) != 4 {
		t.Errorf("sent to %v", w.ses.sent)
	} else {
		var positions []string
		rows, _ := w.db.Query(w.ctx, `SELECT email FROM datamart.broadcast_recipients WHERE broadcast_id = $1 AND status = 'sent' ORDER BY position LIMIT 3`, b.ID)
		for rows.Next() {
			var e string
			_ = rows.Scan(&e)
			positions = append(positions, e)
		}
		if strings.Join(positions, ",") != strings.Join(want, ",") {
			t.Errorf("order = %v, want %v", positions, want)
		}
	}
	got, st := w.stats(b)
	if got.Status != "done" || st.Sent != 4 || st.Skipped != 4 || st.Queued != 0 {
		t.Errorf("%s %+v", got.Status, st)
	}
}

func TestLiveLimitHoldsAndGrows(t *testing.T) {
	w := setup(t)
	for i := range 130 {
		w.contact(fmt.Sprintf("p%d@example.com", i), "")
	}
	b := w.draft()
	w.start(b)
	// Six backends working the same queue at once, each taking a few at a time
	// so they are still competing when the limit is reached.
	var wg sync.WaitGroup
	for range 6 {
		cfg := w.s.cfg
		cfg.RatePerSecond = 3
		s := &Service{cfg: cfg, db: w.db, ses: w.ses, links: w.s.links, txt: w.s.txt, history: map[string]history{}}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 6 {
				if err := s.tick(w.ctx); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	if len(w.ses.sent) != 20 {
		t.Fatalf("first day sent %d, want exactly 20", len(w.ses.sent))
	}
	nextDay := func(s ...*Service) {
		w.exec(`UPDATE datamart.broadcast_recipients SET claimed_at = claimed_at - interval '25 hours' WHERE broadcast_id = $1 AND claimed_at IS NOT NULL`, b.ID)
		for _, x := range s {
			x.history = map[string]history{}
		}
	}
	nextDay(w.s)
	w.run(5)
	if len(w.ses.sent) != 60 {
		t.Fatalf("after a good first day the total is %d, want 60", len(w.ses.sent))
	}
	nextDay(w.s)
	w.run(5)
	for to, n := range w.ses.sent {
		if n != 1 {
			t.Errorf("%s got it %d times", to, n)
		}
	}
	if got, st := w.stats(b); got.Status != "done" || st.Sent != 130 {
		t.Errorf("%s %+v", got.Status, st)
	}
}

func TestLiveBouncesStopTheDomain(t *testing.T) {
	w := setup(t)
	w.s.cfg.RampStart = 100
	for i := range 160 {
		w.contact(fmt.Sprintf("p%d@example.com", i), "")
	}
	b := w.draft()
	w.start(b)
	w.run(4)
	if len(w.ses.order) != 100 {
		t.Fatalf("sent %d", len(w.ses.order))
	}
	bounce := `,"bounce":{"bounceType":"Permanent","bounceSubType":"General","bouncedRecipients":[{"diagnosticCode":"550 no such user"}]}`
	for i := range 5 {
		to := w.ses.order[i]
		w.event("Bounce", to, bounce)
		w.event("Bounce", to, bounce) // SNS repeats itself
	}
	w.event("Bounce", w.ses.order[10], `,"bounce":{"bounceType":"Transient","bounceSubType":"MailboxFull"}`)
	d, xerr := w.s.CheckDomain(w.ctx, w.org, w.domain.ID)
	if xerr != nil || d.PausedAt == nil || !strings.Contains(d.PauseReason, "5 of the last 100") {
		t.Fatalf("domain should be stopped: %+v %v", d, xerr)
	}
	var suppressed int
	_ = w.db.QueryRow(w.ctx, `SELECT count(*) FROM suppressed_recipients WHERE organization_id = $1 AND source = 'bounce'`, w.org).Scan(&suppressed)
	if suppressed != 5 {
		t.Errorf("%d addresses suppressed, want 5", suppressed)
	}
	w.exec(`UPDATE datamart.broadcast_recipients SET claimed_at = claimed_at - interval '25 hours' WHERE broadcast_id = $1 AND claimed_at IS NOT NULL`, b.ID)
	w.s.history = map[string]history{}
	w.run(3)
	if len(w.ses.order) != 100 {
		t.Fatal("a stopped domain kept sending")
	}
	if xerr := w.s.RemoveDomain(w.ctx, w.org, d.ID); xerr == nil {
		t.Error("a stopped domain could be removed to wipe the slate")
	}
	if d, xerr = w.s.ResumeDomain(w.ctx, w.org, d.ID); xerr != nil || d.PausedAt != nil {
		t.Fatalf("first resume refused: %v", xerr)
	}
	w.run(3)
	if len(w.ses.order) != 160 {
		t.Errorf("after resuming, sent %d of 160", len(w.ses.order))
	}
	_ = w.s.pauseDomain(w.ctx, d.Domain, "again")
	if _, xerr := w.s.ResumeDomain(w.ctx, w.org, d.ID); xerr == nil {
		t.Error("a second stop must need the Datamart team")
	}
}

func TestLiveLostAnswersAreNeverResent(t *testing.T) {
	w := setup(t)
	for i := range 6 {
		w.contact(fmt.Sprintf("p%d@example.com", i), "")
	}
	throttled := false
	w.ses.fail = func(to string) *sendError {
		switch {
		case to == "p0@example.com":
			return &sendError{failUnknown, errors.New("timeout")}
		case to == "p1@example.com":
			return &sendError{failRejected, errors.New("bad address")}
		case to == "p2@example.com" && !throttled:
			throttled = true
			return &sendError{failThrottled, errors.New("slow down")}
		}
		return nil
	}
	b := w.draft()
	w.start(b)
	w.run(2)
	w.s.holdAll = time.Time{}
	w.run(3)
	if w.ses.sent["p0@example.com"] != 1 {
		t.Errorf("a send with no answer went out %d times", w.ses.sent["p0@example.com"])
	}
	if w.ses.sent["p2@example.com"] != 1 {
		t.Errorf("a throttled send went out %d times, want 1", w.ses.sent["p2@example.com"])
	}
	if got, st := w.stats(b); got.Status != "done" || st.Sent != 5 || st.Failed != 1 {
		t.Errorf("%s %+v", got.Status, st)
	}

	// A crash between sending and recording: closed as unknown, not retried.
	b2 := w.draft()
	w.start(b2)
	w.exec(`UPDATE datamart.broadcast_recipients SET status = 'sending', claimed_at = now() - interval '11 minutes' WHERE broadcast_id = $1 AND email = 'p3@example.com'`, b2.ID)
	before := w.ses.sent["p3@example.com"]
	w.run(3)
	if w.ses.sent["p3@example.com"] != before {
		t.Error("a send left open by a crash was sent again")
	}
}

func TestLiveUnsubscribePauseAndCancel(t *testing.T) {
	w := setup(t)
	w.s.cfg.RampStart = 3
	for i := range 8 {
		w.contact(fmt.Sprintf("p%d@example.com", i), "")
	}
	b := w.draft()
	w.start(b)
	w.run(2)
	to := w.ses.order[0]
	var contactID uuid.UUID
	_ = w.db.QueryRow(w.ctx, `SELECT contact_id FROM datamart.broadcast_recipients WHERE id = $1`, w.ses.ids[to]).Scan(&contactID)
	if ours, xerr := w.s.Unsubscribe(w.ctx, w.org, b.ID, contactID, "one_click"); !ours || xerr != nil {
		t.Fatalf("unsubscribe: %v %v", ours, xerr)
	}
	if ours, _ := w.s.Unsubscribe(w.ctx, w.org, uuid.New(), contactID, "link"); ours {
		t.Error("a campaign's link was taken for a broadcast's")
	}
	var subscribed, blocked bool
	_ = w.db.QueryRow(w.ctx, `SELECT subscribed, recipient_suppressed(organization_id, email) FROM contacts WHERE id = $1`, contactID).Scan(&subscribed, &blocked)
	if subscribed || !blocked {
		t.Error("an unsubscribe must reach campaigns too")
	}
	if _, xerr := w.s.SetStatus(w.ctx, w.org, b.ID, "pause"); xerr != nil {
		t.Fatal(xerr)
	}
	w.exec(`UPDATE datamart.broadcast_recipients SET claimed_at = claimed_at - interval '25 hours' WHERE broadcast_id = $1 AND claimed_at IS NOT NULL`, b.ID)
	w.s.history = map[string]history{}
	w.run(2)
	if len(w.ses.order) != 3 {
		t.Error("a paused broadcast kept sending")
	}
	if _, xerr := w.s.SetStatus(w.ctx, w.org, b.ID, "cancel"); xerr != nil {
		t.Fatal(xerr)
	}
	if _, xerr := w.s.SetStatus(w.ctx, w.org, b.ID, "resume"); xerr == nil {
		t.Error("a cancelled broadcast came back")
	}
	if xerr := w.s.Delete(w.ctx, w.org, b.ID); xerr == nil {
		t.Error("a broadcast that reached people could be deleted")
	}
	if _, st := w.stats(b); st.Unsubscribed != 1 || st.Sent != 3 || st.Skipped != 5 {
		t.Errorf("%+v", st)
	}
}

func TestLiveWorkspacesAreSeparate(t *testing.T) {
	w := setup(t)
	w.contact("p@example.com", "")
	b := w.draft()
	other, _ := w.newOrg()
	if _, xerr := w.s.Get(w.ctx, other, b.ID); xerr == nil {
		t.Error("read another workspace's broadcast")
	}
	name := "x"
	if _, xerr := w.s.Update(w.ctx, other, b.ID, &Write{Name: &name}); xerr == nil {
		t.Error("changed another workspace's broadcast")
	}
	if _, xerr := w.s.StartNow(w.ctx, other, w.user, b.ID, &Start{Permission: true, Source: "past clients"}); xerr == nil {
		t.Error("started another workspace's broadcast")
	}
	if _, xerr := w.s.AddDomain(w.ctx, other, w.user, w.domain.Domain); xerr == nil {
		t.Error("took a domain another workspace uses")
	}
	mine, xerr := w.s.Create(w.ctx, other, w.user, "Theirs")
	if xerr != nil {
		t.Fatal(xerr)
	}
	if _, xerr := w.s.Update(w.ctx, other, mine.ID, &Write{DomainID: &w.domain.ID}); xerr == nil {
		t.Error("sent from another workspace's domain")
	}
	if _, xerr := w.s.Update(w.ctx, other, mine.ID, &Write{SegmentIDs: &[]uuid.UUID{w.segment}}); xerr == nil {
		t.Error("sent to another workspace's segment")
	}
	w.s.cfg.AllOrgs = false
	if _, xerr := w.s.List(w.ctx, w.org); xerr == nil || xerr.Identifier != "broadcasts_unavailable" {
		t.Error("a workspace that is not switched on could use broadcasts")
	}
}

func TestLiveUncheckedListsWait(t *testing.T) {
	w := setup(t)
	for i := range 60 {
		w.contact(fmt.Sprintf("p%d@example.com", i), "")
	}
	b := w.draft()
	unknown := func(n int) {
		w.exec(`UPDATE contacts SET verification_status = 'valid' WHERE organization_id = $1`, w.org)
		w.exec(`UPDATE contacts SET verification_status = 'unknown' WHERE id IN (SELECT id FROM contacts WHERE organization_id = $1 LIMIT $2)`, w.org, n)
	}
	unknown(13)
	if a, xerr := w.s.Audience(w.ctx, w.org, b.ID); xerr != nil || !a.NeedsCheck {
		t.Errorf("the page must say the list needs checking: %+v %v", a, xerr)
	}
	if _, xerr := w.s.StartNow(w.ctx, w.org, w.user, b.ID, &Start{Permission: true, Source: "past clients"}); xerr == nil || !strings.Contains(xerr.Message, "13 of these 60") {
		t.Fatalf("an unchecked list was launched: %v", xerr)
	}
	w.run(2)
	if got, st := w.stats(b); got.Status != "draft" || st.Total != 0 || len(w.ses.sent) != 0 {
		t.Fatalf("a refused launch left something behind: %s %+v", got.Status, st)
	}
	unknown(12) // a fifth may stay inconclusive
	w.start(b)
}

func TestLiveScheduleReadsTheListWhenItIsDue(t *testing.T) {
	w := setup(t)
	w.contact("early@example.com", "")
	b := w.draft()
	at := time.Now().Add(time.Hour)
	if got, xerr := w.s.StartNow(w.ctx, w.org, w.user, b.ID, &Start{Permission: true, Source: "past clients", ScheduledAt: &at}); xerr != nil || got.Status != "scheduled" {
		t.Fatalf("%v", xerr)
	}
	w.run(1)
	if len(w.ses.sent) != 0 {
		t.Fatal("sent before its time")
	}
	w.contact("joined-later@example.com", "")
	w.exec(`UPDATE datamart.broadcasts SET scheduled_at = now() - interval '1 minute' WHERE id = $1`, b.ID)
	w.run(2)
	if len(w.ses.sent) != 2 {
		t.Errorf("sent to %v", w.ses.sent)
	}
	// Due, but its domain has been stopped since: back to a draft that says so.
	b2 := w.draft()
	if _, xerr := w.s.StartNow(w.ctx, w.org, w.user, b2.ID, &Start{Permission: true, Source: "past clients", ScheduledAt: &at}); xerr != nil {
		t.Fatal(xerr)
	}
	_ = w.s.pauseDomain(w.ctx, w.domain.Domain, "too many bounces")
	w.exec(`UPDATE datamart.broadcasts SET scheduled_at = now() - interval '1 minute' WHERE id = $1`, b2.ID)
	w.run(1)
	if got, _ := w.stats(b2); got.Status != "draft" || !strings.Contains(got.StatusReason, "too many bounces") {
		t.Errorf("%s %q", got.Status, got.StatusReason)
	}
}
