package datamartbroadcast

// Talks to real Amazon SES with your own AWS login, using a throwaway tenant
// and domain it deletes again. It sends no email to anyone.
//
//	DATAMART_SES_LIVE_TOPIC=arn:aws:sns:us-east-2:...:datamart-broadcasts go test -run TestRealSES ./internal/app/datamartbroadcast/

import (
	"context"
	"net/mail"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/google/uuid"
)

func TestRealSES(t *testing.T) {
	topic := os.Getenv("DATAMART_SES_LIVE_TOPIC")
	if topic == "" {
		t.Skip("set DATAMART_SES_LIVE_TOPIC to try real SES")
	}
	ctx := context.Background()
	p, err := newSESProvider(ctx, Config{Region: strings.Split(topic, ":")[3], TopicARN: topic})
	if err != nil {
		t.Fatal(err)
	}
	org := uuid.New()
	domain := "setup-check-" + org.String()[:8] + ".dtm.global"
	t.Cleanup(func() {
		if err := p.RemoveDomain(ctx, domain); err != nil {
			t.Error("cleanup domain: ", err)
		}
		if err := p.unlink(ctx, p.cfg.arn("configuration-set/"+tenantName(org)), ""); err != nil {
			t.Error("cleanup link: ", err)
		}
		if _, err := p.client.DeleteTenant(ctx, &sesv2.DeleteTenantInput{TenantName: aws.String(tenantName(org))}); err != nil {
			t.Error("cleanup tenant: ", err)
		}
		if _, err := p.client.DeleteConfigurationSet(ctx, &sesv2.DeleteConfigurationSetInput{ConfigurationSetName: aws.String(tenantName(org))}); err != nil {
			t.Error("cleanup configuration set: ", err)
		}
	})
	for range 2 { // every customer action may be repeated
		if err := p.EnsureTenant(ctx, org); err != nil {
			t.Fatal("tenant: ", err)
		}
	}
	first, err := p.AddDomain(ctx, org, domain)
	if err != nil || len(first) != 3 {
		t.Fatalf("add domain: %v %v", first, err)
	}
	if again, err := p.AddDomain(ctx, org, domain); err != nil || strings.Join(again, ",") != strings.Join(first, ",") {
		t.Fatalf("adding it again: %v %v", again, err)
	}
	// The domain changes hands: it must leave the first workspace's tenant.
	other := uuid.New()
	t.Cleanup(func() {
		_ = p.unlink(ctx, p.cfg.arn("configuration-set/"+tenantName(other)), "")
		_, _ = p.client.DeleteTenant(ctx, &sesv2.DeleteTenantInput{TenantName: aws.String(tenantName(other))})
		_, _ = p.client.DeleteConfigurationSet(ctx, &sesv2.DeleteConfigurationSetInput{ConfigurationSetName: aws.String(tenantName(other))})
	})
	t.Cleanup(func() {
		if err := p.RemoveDomain(ctx, domain); err != nil {
			t.Error("removing a linked domain: ", err)
		}
	})
	if err := p.EnsureTenant(ctx, other); err != nil {
		t.Fatal("second tenant: ", err)
	}
	if _, err := p.AddDomain(ctx, other, domain); err != nil {
		t.Fatal("handing the domain over: ", err)
	}
	owners, err := p.client.ListResourceTenants(ctx, &sesv2.ListResourceTenantsInput{ResourceArn: aws.String(p.cfg.arn("identity/" + domain))})
	if err != nil || len(owners.ResourceTenants) != 1 || aws.ToString(owners.ResourceTenants[0].TenantName) != tenantName(other) {
		t.Fatalf("after the hand-over the domain belongs to %+v (%v)", owners, err)
	}
	if _, err := p.AddDomain(ctx, org, domain); err != nil {
		t.Fatal("handing it back: ", err)
	}
	if s, err := p.DomainState(ctx, domain); err != nil || s.Verified || s.MailFrom {
		t.Fatalf("a domain without DNS records must not be ready: %+v %v", s, err)
	}
	a, err := p.Account(ctx)
	t.Logf("account: %+v", a)
	if err != nil || a.Max24h == 0 {
		t.Fatal(err)
	}
	// Not verified, so SES must refuse, and we must read that as "this domain
	// cannot send" rather than as one bad address.
	_, serr := p.Send(ctx, outgoing{OrgID: org, RecipientID: uuid.New(), BroadcastID: uuid.New(), From: mail.Address{Name: "Check", Address: "hello@" + domain},
		To: "success@simulator.amazonses.com", ReplyTo: "check@dtm.global", Subject: "check", HTML: "<p>check</p>", Text: "check", Unsubscribe: "https://example.com/u"})
	if serr == nil {
		t.Fatal("an unverified domain sent an email")
	}
	t.Logf("refusal: kind %d, %v", serr.Kind, serr.Err)
	if serr.Kind != failBlocked {
		t.Errorf("kind = %d, want %d", serr.Kind, failBlocked)
	}
}
