package datamartbroadcast

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sesv2/types"
	"github.com/aws/smithy-go"
	"github.com/google/uuid"

	"github.com/warmbly/warmbly/internal/app/unsublink"
	"github.com/warmbly/warmbly/internal/models"
)

func TestRampGrowsOnlyWhileResultsAreGood(t *testing.T) {
	good, soft := Health{Sent: 200}, Health{Sent: 200, Bounced: 3}
	for _, c := range []struct {
		name       string
		best, want int
		h          Health
	}{
		{"a new domain starts small", 0, 200, good},
		{"a tiny first day still allows the start", 10, 200, good},
		{"a good day doubles", 200, 400, good},
		{"doubling continues", 6400, 12800, good},
		{"never past the ceiling", 15000, 20000, good},
		{"a soft day holds at the best day", 1600, 1600, soft},
		{"one spam report in a small sample holds", 400, 400, Health{Sent: 400, Complained: 1}},
	} {
		if got := dailyCap(200, 20000, c.best, c.h); got != c.want {
			t.Errorf("%s: cap = %d, want %d", c.name, got, c.want)
		}
	}
}

func TestStops(t *testing.T) {
	for _, c := range []struct {
		name string
		h    Health
		stop bool
	}{
		{"clean", Health{Sent: 1000}, false},
		{"four bounces of 200 is not enough to judge", Health{Sent: 200, Bounced: 4}, false},
		{"five of 200 stops", Health{Sent: 200, Bounced: 5}, true},
		{"exactly two percent does not", Health{Sent: 1000, Bounced: 20}, false},
		{"over two percent stops", Health{Sent: 1000, Bounced: 21}, true},
		{"one spam report never stops alone", Health{Sent: 200, Complained: 1}, false},
		{"two in 1,000 stops", Health{Sent: 1000, Complained: 2}, true},
		{"two in 5,000 does not", Health{Sent: 5000, Complained: 2}, false},
	} {
		if got := c.h.stopReason() != ""; got != c.stop {
			t.Errorf("%s: stop = %v, want %v", c.name, got, c.stop)
		}
	}
}

func TestDaysToSend(t *testing.T) {
	for _, c := range []struct{ total, best, used, want int }{
		{0, 0, 0, 0}, {200, 0, 0, 1}, {201, 0, 0, 2}, {600, 0, 0, 2}, {5000, 0, 0, 5}, {500, 0, 200, 3}, {20000, 20000, 0, 1},
	} {
		if got := daysToSend(c.total, 200, 20000, c.best, c.used); got != c.want {
			t.Errorf("daysToSend(%+v) = %d", c, got)
		}
	}
}

func TestCleanDomain(t *testing.T) {
	c := Config{Reserved: []string{"dtm.global"}}
	for in, want := range map[string]string{
		"news.acme.com": "news.acme.com", " HTTPS://News.Acme.com/path ": "news.acme.com", "hello@news.acme.com": "news.acme.com",
		"www.acme.com": "acme.com", "news.acme.co.uk.": "news.acme.co.uk", "bücher.example.com": "xn--bcher-kva.example.com",
	} {
		if got, xerr := c.cleanDomain(in); xerr != nil || got != want {
			t.Errorf("cleanDomain(%q) = %q, %v", in, got, xerr)
		}
	}
	for _, in := range []string{"", "acme", "co.uk", "com", "gmail.com", "mail.gmail.com", "dtm.global", "mail.dtm.global", "127.0.0.1", "a b.com", "-x.acme.com", "acme.com\nx", "news.acme.com;drop"} {
		if got, xerr := c.cleanDomain(in); xerr == nil {
			t.Errorf("cleanDomain(%q) accepted as %q", in, got)
		}
	}
}

func TestOwnershipAndDMARC(t *testing.T) {
	zone := map[string][]string{
		"_dm-verify.news.acme.com": {"unrelated", "datamart-verify=abc"},
		"_dmarc.acme.com":          {"v=DMARC1; p=reject"},
		"_dmarc.news.other.com":    {"v = spf1"},
	}
	look := func(_ context.Context, n string) ([]string, error) {
		if v, ok := zone[n]; ok {
			return v, nil
		}
		return nil, errors.New("no such host")
	}
	ctx := context.Background()
	if !hasOwnership(ctx, look, "news.acme.com", "abc") || hasOwnership(ctx, look, "news.acme.com", "other") {
		t.Error("ownership must match this claim's own token")
	}
	if !hasDMARC(ctx, look, "news.acme.com") || hasDMARC(ctx, look, "news.other.com") {
		t.Error("DMARC may sit on the parent domain and must be a DMARC record")
	}
}

func TestLocalOnlyMeansThisMachine(t *testing.T) {
	for _, e := range []string{"https://localhost.evil.com", "https://email.us-east-1.amazonaws.com", "http://10.0.0.4:9000", ":://"} {
		if (Config{Endpoint: e}).Local() {
			t.Errorf("%s must not switch DNS and signature checks off", e)
		}
		if (Config{Region: "us-east-1", TopicARN: "arn", Endpoint: e}).Ready() {
			t.Errorf("%s must keep the feature off", e)
		}
	}
	if !(Config{Endpoint: "http://127.0.0.1:9100"}).Local() {
		t.Error("the local fake must be recognised")
	}
}

type apiErr struct{ code string }

func (e apiErr) Error() string                 { return e.code }
func (e apiErr) ErrorCode() string             { return e.code }
func (e apiErr) ErrorMessage() string          { return e.code }
func (e apiErr) ErrorFault() smithy.ErrorFault { return smithy.FaultServer }

func TestClassifyNeverRetriesWhatMayHaveGoneOut(t *testing.T) {
	msg := func(s string) *string { return aws.String(s) }
	for _, c := range []struct {
		err  error
		want sendFailure
	}{
		{&types.TooManyRequestsException{Message: msg("Maximum sending rate exceeded.")}, failThrottled},
		{&types.TooManyRequestsException{Message: msg("Daily message quota exceeded.")}, failQuota},
		{&types.MessageRejected{Message: msg("Email address is not verified.")}, failBlocked},
		{&types.MessageRejected{Message: msg("Message contains a virus")}, failRejected},
		{&types.SendingPausedException{}, failBlocked},
		{&types.AccountSuspendedException{}, failBlocked},
		{&types.BadRequestException{Message: msg("Tenant is paused")}, failBlocked},
		{&types.BadRequestException{Message: msg("Local address contains control or whitespace")}, failRejected},
		{apiErr{"ThrottlingException"}, failThrottled},
		{apiErr{"AccessDeniedException"}, failBlocked},
		{apiErr{"InternalServiceErrorException"}, failUnknown},
		{&net.OpError{Op: "read", Err: errors.New("connection reset by peer")}, failUnknown},
		{context.DeadlineExceeded, failUnknown},
	} {
		if got := classify(c.err).Kind; got != c.want {
			t.Errorf("classify(%T %v) = %d, want %d", c.err, c.err, got, c.want)
		}
	}
}

func testBroadcast() *Broadcast {
	return &Broadcast{ID: uuid.New(), orgID: uuid.New(), FromName: "Hannah at Acme", FromLocal: "hello", ReplyTo: "hannah@acme.com",
		Subject: "{{.FirstName}}, we miss you", Preheader: "A note & an offer", BodyHTML: `<p>Hi {{.FirstName}},</p><p><a href="https://acme.com/offer">See it</a></p>`,
		FooterAddress: "Acme, 1 Main St", TrackClicks: true}
}

func TestComposeAlwaysCarriesTheWayOut(t *testing.T) {
	s := &Service{links: unsublink.New("a-secret-of-enough-length-for-tests", "https://api.example.com")}
	person := models.Contact{ID: uuid.New(), FirstName: `Eve<script>alert(1)</script>`, Email: "eve@example.com"}
	b := testBroadcast()
	for _, body := range []string{b.BodyHTML, `<html><head><style>a{}</style></head><body class="x"><p>Hi {{.FirstName}}</p></body></html>`, `<html><body><p>cut off`} {
		b.BodyHTML = body
		m := s.compose(b, "news.acme.com", uuid.New(), "eve@example.com", person)
		if m.From.String() != `"Hannah at Acme" <hello@news.acme.com>` {
			t.Errorf("from = %s", m.From.String())
		}
		if !strings.HasPrefix(m.Unsubscribe, "https://api.example.com/unsubscribe/") {
			t.Errorf("unsubscribe = %s", m.Unsubscribe)
		}
		for _, want := range []string{m.Unsubscribe, "Acme, 1 Main St", "A note &amp; an offer"} {
			if strings.Count(m.HTML, want) != 1 {
				t.Errorf("html has %d of %q", strings.Count(m.HTML, want), want)
			}
		}
		if strings.Contains(m.HTML, "<script") {
			t.Error("contact data reached the email as markup")
		}
		if !strings.Contains(m.Text, m.Unsubscribe) || !strings.Contains(m.Text, "1 Main St") {
			t.Error("the text part must carry the footer too")
		}
	}
	b = testBroadcast()
	b.TrackClicks = false
	if m := s.compose(b, "news.acme.com", uuid.New(), "x@example.com", person); !strings.Contains(m.HTML, `<a ses:no-track href="https://acme.com/offer"`) {
		t.Error("click counting off must reach every link")
	}
	b.Subject = "Hi\r\nBcc: someone@example.com"
	if m := s.compose(b, "news.acme.com", uuid.New(), "x@example.com", person); strings.ContainsAny(m.Subject, "\r\n") {
		t.Error("a subject must stay one line")
	}
}

func TestEventSignature(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "sns"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	e := &envelope{Type: "Notification", MessageId: "1", TopicArn: "arn:t", Message: `{"eventType":"Bounce"}`, Timestamp: "2026-12-30T00:00:00.000Z", SignatureVersion: "2"}
	sign := func() []byte {
		sum := sha256.Sum256(e.signed())
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		return sig
	}
	sig := sign()
	if err := e.check(cert, sig); err != nil {
		t.Fatalf("a real signature was refused: %v", err)
	}
	e.Message = `{"eventType":"Complaint"}`
	if e.check(cert, sig) == nil {
		t.Error("a changed message was accepted")
	}
	e.SignatureVersion = "3"
	if e.check(cert, sign()) == nil {
		t.Error("an unknown signature version was accepted")
	}
}

func TestEventsOnlyFromOurTopicAndAmazon(t *testing.T) {
	s := &Service{cfg: Config{Region: "us-east-1", TopicARN: "arn:aws:sns:us-east-1:1:ours"}}
	b64 := base64.StdEncoding.EncodeToString([]byte("x"))
	for name, body := range map[string]string{
		"not json":         `hello`,
		"other topic":      `{"Type":"Notification","TopicArn":"arn:aws:sns:us-east-1:2:theirs"}`,
		"no signature":     `{"Type":"Notification","TopicArn":"arn:aws:sns:us-east-1:1:ours","Message":"{}"}`,
		"foreign cert":     `{"Type":"Notification","TopicArn":"arn:aws:sns:us-east-1:1:ours","SignatureVersion":"2","Signature":"` + b64 + `","SigningCertURL":"https://evil.example.com/x.pem"}`,
		"look-alike cert":  `{"Type":"Notification","TopicArn":"arn:aws:sns:us-east-1:1:ours","SignatureVersion":"2","Signature":"` + b64 + `","SigningCertURL":"https://sns.us-east-1.amazonaws.com.evil.com/x.pem"}`,
		"cert at userinfo": `{"Type":"Notification","TopicArn":"arn:aws:sns:us-east-1:1:ours","SignatureVersion":"2","Signature":"` + b64 + `","SigningCertURL":"https://sns.us-east-1.amazonaws.com@evil.com/x.pem"}`,
	} {
		if err := s.HandleEvent(context.Background(), []byte(body)); !IsBadEvent(err) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}
