package datamartbroadcast

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog/log"

	"github.com/warmbly/warmbly/internal/errx"
)

// envelope is an SNS HTTPS message. Anyone can post to a public address, so
// nothing in it is believed until its signature checks out against a
// certificate served by Amazon and its topic is ours.
type envelope struct {
	Type             string
	MessageId        string
	TopicArn         string
	Subject          string
	Message          string
	Timestamp        string
	SignatureVersion string
	Signature        string
	SigningCertURL   string
	SubscribeURL     string
	Token            string
}

var (
	errBadEvent = errors.New("not a valid event")
	snsHost     = regexp.MustCompile(`^sns\.[a-z0-9-]+\.amazonaws\.com(\.cn)?$`)
	snsClient   = &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	certs       sync.Map // signing certificate url -> *x509.Certificate
)

func amazonURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.User == nil && u.Port() == "" && snsHost.MatchString(u.Host)
}

func (e *envelope) signed() []byte {
	var b strings.Builder
	add := func(k, v string) { b.WriteString(k + "\n" + v + "\n") }
	add("Message", e.Message)
	add("MessageId", e.MessageId)
	if e.Type == "Notification" {
		if e.Subject != "" {
			add("Subject", e.Subject)
		}
	} else {
		add("SubscribeURL", e.SubscribeURL)
	}
	add("Timestamp", e.Timestamp)
	if e.Type != "Notification" {
		add("Token", e.Token)
	}
	add("TopicArn", e.TopicArn)
	add("Type", e.Type)
	return []byte(b.String())
}

func (e *envelope) verify(ctx context.Context) error {
	if !amazonURL(e.SigningCertURL) {
		return fmt.Errorf("%w: signing certificate is not Amazon's", errBadEvent)
	}
	sig, err := base64.StdEncoding.DecodeString(e.Signature)
	if err != nil {
		return errBadEvent
	}
	cert, err := signingCert(ctx, e.SigningCertURL)
	if err != nil {
		return err
	}
	return e.check(cert, sig)
}

func (e *envelope) check(cert *x509.Certificate, sig []byte) error {
	key, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok {
		return errBadEvent
	}
	switch e.SignatureVersion {
	case "1":
		sum := sha1.Sum(e.signed())
		err := rsa.VerifyPKCS1v15(key, crypto.SHA1, sum[:], sig)
		if err != nil {
			return fmt.Errorf("%w: signature", errBadEvent)
		}
	case "2":
		sum := sha256.Sum256(e.signed())
		if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig); err != nil {
			return fmt.Errorf("%w: signature", errBadEvent)
		}
	default:
		return errBadEvent
	}
	return nil
}

func signingCert(ctx context.Context, raw string) (*x509.Certificate, error) {
	if c, ok := certs.Load(raw); ok {
		if cert := c.(*x509.Certificate); time.Now().Before(cert.NotAfter) {
			return cert, nil
		}
	}
	body, err := fetch(ctx, raw)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(body)
	if block == nil {
		return nil, errBadEvent
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || time.Now().After(cert.NotAfter) {
		return nil, errBadEvent
	}
	certs.Store(raw, cert)
	return cert, nil
}

func fetch(ctx context.Context, raw string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, err
	}
	res, err := snsClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("sns answered %d", res.StatusCode)
	}
	return io.ReadAll(io.LimitReader(res.Body, 64<<10))
}

// HandleEvent takes one SNS delivery. A nil error means it is dealt with; an
// error other than errBadEvent asks SNS to try again.
func (s *Service) HandleEvent(ctx context.Context, body []byte) error {
	var e envelope
	if err := json.Unmarshal(body, &e); err != nil {
		return errBadEvent
	}
	if e.TopicArn != s.cfg.TopicARN {
		return fmt.Errorf("%w: other topic", errBadEvent)
	}
	if !s.cfg.Local() {
		if err := e.verify(ctx); err != nil {
			return err
		}
	}
	switch e.Type {
	case "SubscriptionConfirmation":
		if !amazonURL(e.SubscribeURL) {
			return errBadEvent
		}
		if _, err := fetch(ctx, e.SubscribeURL); err != nil {
			return err
		}
		log.Info().Msg("datamart broadcasts: subscribed to SES events")
		return nil
	case "Notification":
		return s.applyEvent(ctx, []byte(e.Message))
	}
	return nil
}

// IsBadEvent reports a message that will never become valid.
func IsBadEvent(err error) bool { return errors.Is(err, errBadEvent) }

type sesEvent struct {
	EventType string `json:"eventType"`
	Mail      struct {
		MessageID string              `json:"messageId"`
		Tags      map[string][]string `json:"tags"`
	} `json:"mail"`
	Bounce struct {
		Type       string `json:"bounceType"`
		SubType    string `json:"bounceSubType"`
		Recipients []struct {
			Diagnostic string `json:"diagnosticCode"`
		} `json:"bouncedRecipients"`
	} `json:"bounce"`
	Complaint struct {
		Feedback string `json:"complaintFeedbackType"`
	} `json:"complaint"`
	Reject struct {
		Reason string `json:"reason"`
	} `json:"reject"`
}

// applyEvent records what SES says happened. Every change is a "first time"
// stamp, so SNS delivering the same event twice changes nothing.
func (s *Service) applyEvent(ctx context.Context, raw []byte) error {
	var e sesEvent
	if err := json.Unmarshal(raw, &e); err != nil || len(e.Mail.Tags["recipient_id"]) == 0 {
		return nil // SES's own "topic works" message, or mail that is not ours
	}
	id, err := uuid.Parse(e.Mail.Tags["recipient_id"][0])
	if err != nil || id == uuid.Nil {
		return nil // a test email
	}
	set, reason := "", ""
	suppress, hard := "", false
	switch strings.ToLower(e.EventType) {
	case "delivery":
		set = "delivered_at = COALESCE(delivered_at, now())"
	case "open":
		set = "opened_at = COALESCE(opened_at, now())"
	case "click":
		set = "clicked_at = COALESCE(clicked_at, now()), opened_at = COALESCE(opened_at, now())"
	case "bounce":
		if !strings.EqualFold(e.Bounce.Type, "Permanent") {
			return nil // a full mailbox or a slow server says nothing about the address
		}
		set, hard = "bounced_at = COALESCE(bounced_at, now())", true
		suppress, reason = "bounce", strings.TrimSpace(e.Bounce.Type+" "+e.Bounce.SubType)
		if len(e.Bounce.Recipients) > 0 && e.Bounce.Recipients[0].Diagnostic != "" {
			reason = e.Bounce.Recipients[0].Diagnostic
		}
	case "complaint":
		set, hard = "complained_at = COALESCE(complained_at, now())", true
		suppress, reason = "complaint", "marked as spam"
	case "reject":
		set, reason = "status = 'failed'", "refused: "+e.Reject.Reason
	default:
		return nil
	}
	// An event proves the email left, so it also settles a send whose answer
	// was lost.
	var orgID uuid.UUID
	var email, domain string
	err = s.db.QueryRow(ctx, `
		UPDATE datamart.broadcast_recipients
		SET ses_message_id = CASE WHEN ses_message_id = '' THEN $2 ELSE ses_message_id END,
		    status = CASE WHEN status IN ('sending', 'unknown') THEN 'sent' ELSE status END,
		    sent_at = COALESCE(sent_at, now()),
		    reason = CASE WHEN $3 <> '' THEN $3 ELSE reason END
		WHERE id = $1 AND claimed_at IS NOT NULL RETURNING organization_id, email, domain`, id, e.Mail.MessageID, clip(reason, 300)).Scan(&orgID, &email, &domain)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(ctx, `UPDATE datamart.broadcast_recipients SET `+set+` WHERE id = $1`, id); err != nil {
		return err
	}
	if suppress != "" {
		if err := s.suppress(ctx, orgID, email, suppress, "broadcast: "+clip(reason, 200)); err != nil {
			return err
		}
	}
	if hard {
		return s.stopIfUnhealthy(ctx, domain)
	}
	return nil
}

// suppress puts an address on the workspace's own suppression list, so no
// campaign writes to it either. An existing entry keeps its own story.
func (s *Service) suppress(ctx context.Context, orgID uuid.UUID, email, source, reason string) error {
	_, err := s.db.Exec(ctx, `
		INSERT INTO suppressed_recipients (organization_id, email, kind, reason, source, metadata, created_at, updated_at)
		VALUES ($1, lower($2), 'email', $3, $4, '{"via":"broadcast"}', now(), now())
		ON CONFLICT (organization_id, email) DO UPDATE SET expires_at = NULL, updated_at = now()`, orgID, email, reason, source)
	return err
}

// Unsubscribe handles an opt-out link that came from a broadcast. ok is false
// when the id is a campaign's, which the app's own code then handles.
func (s *Service) Unsubscribe(ctx context.Context, orgID, broadcastID, contactID uuid.UUID, via string) (bool, *errx.Error) {
	if s == nil {
		return false, nil
	}
	var ours bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM datamart.broadcasts WHERE id = $1 AND organization_id = $2)`, broadcastID, orgID).Scan(&ours); err != nil {
		return true, internal(err)
	}
	if !ours {
		return false, nil
	}
	var email string
	err := s.db.QueryRow(ctx, `SELECT email FROM contacts WHERE id = $1 AND organization_id = $2`, contactID, orgID).Scan(&email)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, bad("invalid unsubscribe link")
	}
	if err != nil {
		return true, internal(err)
	}
	reason := "clicked the unsubscribe link in a broadcast"
	if via == "one_click" {
		reason = "one-click unsubscribe from a broadcast (mail client)"
	}
	if err := s.suppress(ctx, orgID, email, "unsubscribe", reason); err != nil {
		return true, internal(err)
	}
	if _, err := s.db.Exec(ctx, `UPDATE contacts SET subscribed = false, updated_at = now() WHERE organization_id = $1 AND lower(email) = lower($2)`, orgID, email); err != nil {
		return true, internal(err)
	}
	if _, err := s.db.Exec(ctx, `UPDATE datamart.broadcast_recipients SET unsubscribed_at = COALESCE(unsubscribed_at, now()) WHERE broadcast_id = $1 AND email = lower($2)`, broadcastID, email); err != nil {
		return true, internal(err)
	}
	return true, nil
}
