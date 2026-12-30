package datamartbroadcast

import (
	"context"
	"errors"
	"net/mail"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/aws/aws-sdk-go-v2/service/sesv2/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	"github.com/google/uuid"
)

// sendFailure says what a failed send means for the recipient and the domain.
type sendFailure int

const (
	failRejected  sendFailure = iota // SES refused this message; never sent
	failThrottled                    // too fast; never sent, try again shortly
	failQuota                        // the SES daily quota is used up; never sent
	failBlocked                      // the domain, tenant or account may not send; never sent
	failUnknown                      // no answer; it may have been sent, so never retry
)

type sendError struct {
	Kind sendFailure
	Err  error
}

func (e *sendError) Error() string { return e.Err.Error() }

type outgoing struct {
	OrgID       uuid.UUID
	RecipientID uuid.UUID
	BroadcastID uuid.UUID
	From        mail.Address
	To          string
	ReplyTo     string
	Subject     string
	HTML        string
	Text        string
	Unsubscribe string
}

type domainState struct {
	Verified bool
	MailFrom bool
}

type accountState struct {
	Max24h, Sent24h, Rate float64
	Enabled               bool
}

// provider is SES as this package uses it, so tests can stand in for it.
type provider interface {
	EnsureTenant(ctx context.Context, orgID uuid.UUID) error
	AddDomain(ctx context.Context, orgID uuid.UUID, domain string) ([]string, error)
	DomainState(ctx context.Context, domain string) (domainState, error)
	RemoveDomain(ctx context.Context, domain string) error
	Send(ctx context.Context, m outgoing) (string, *sendError)
	Account(ctx context.Context) (accountState, error)
}

var errForeignIdentity = errors.New("the domain is already used by another application in this SES account")

type sesProvider struct {
	cfg    Config
	client *sesv2.Client
	sender *sesv2.Client // no SDK retries: a send whose answer was lost must not go twice
}

func newSESProvider(ctx context.Context, cfg Config) (*sesProvider, error) {
	opts := []func(*config.LoadOptions) error{config.WithRegion(cfg.Region)}
	if cfg.Local() {
		opts = append(opts, config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider("local", "local", "")))
	}
	ac, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, err
	}
	if cfg.RoleARN != "" && !cfg.Local() {
		ac.Credentials = aws.NewCredentialsCache(stscreds.NewAssumeRoleProvider(sts.NewFromConfig(ac), cfg.RoleARN, func(o *stscreds.AssumeRoleOptions) {
			o.RoleSessionName = "datamart-broadcasts"
			if cfg.ExternalID != "" {
				o.ExternalID = aws.String(cfg.ExternalID)
			}
		}))
	}
	base := func(o *sesv2.Options) {
		if cfg.Local() {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
		}
	}
	return &sesProvider{
		cfg:    cfg,
		client: sesv2.NewFromConfig(ac, base),
		sender: sesv2.NewFromConfig(ac, base, func(o *sesv2.Options) { o.RetryMaxAttempts = 1 }),
	}, nil
}

// One tenant and one configuration set per workspace: SES then tracks and can
// pause each customer's reputation on its own.
func tenantName(orgID uuid.UUID) string { return "dm-" + orgID.String() }

func exists(err error) bool {
	var a *types.AlreadyExistsException
	return errors.As(err, &a)
}

func missing(err error) bool {
	var n *types.NotFoundException
	return errors.As(err, &n)
}

func (p *sesProvider) EnsureTenant(ctx context.Context, orgID uuid.UUID) error {
	name := aws.String(tenantName(orgID))
	tenant, err := p.client.CreateTenant(ctx, &sesv2.CreateTenantInput{TenantName: name, Tags: ownTags()})
	if err != nil && !exists(err) {
		return err
	}
	_, err = p.client.CreateConfigurationSet(ctx, &sesv2.CreateConfigurationSetInput{
		ConfigurationSetName: name,
		Tags:                 ownTags(),
		ReputationOptions:    &types.ReputationOptions{ReputationMetricsEnabled: true},
		DeliveryOptions:      &types.DeliveryOptions{TlsPolicy: types.TlsPolicyOptional},
		// A dead address is dead for everyone; a complaint is about one sender,
		// so it is kept to that workspace's own suppression list.
		SuppressionOptions: &types.SuppressionOptions{SuppressedReasons: []types.SuppressionListReason{types.SuppressionListReasonBounce}},
	})
	if err != nil && !exists(err) {
		return err
	}
	_, err = p.client.CreateConfigurationSetEventDestination(ctx, &sesv2.CreateConfigurationSetEventDestinationInput{
		ConfigurationSetName: name,
		EventDestinationName: aws.String("datamart-events"),
		EventDestination: &types.EventDestinationDefinition{
			Enabled: true,
			MatchingEventTypes: []types.EventType{
				types.EventTypeDelivery, types.EventTypeBounce, types.EventTypeComplaint, types.EventTypeReject,
				types.EventTypeOpen, types.EventTypeClick,
			},
			SnsDestination: &types.SnsDestination{TopicArn: aws.String(p.cfg.TopicARN)},
		},
	})
	if err != nil && !exists(err) {
		return err
	}
	if err := p.associate(ctx, orgID, p.cfg.arn("configuration-set/"+tenantName(orgID))); err != nil {
		return err
	}
	// SES's own auto-pause for the tenant, a second stop behind ours. Best
	// effort: the tenant works without it.
	if tenant != nil && tenant.TenantArn != nil {
		_, _ = p.client.UpdateReputationEntityPolicy(ctx, &sesv2.UpdateReputationEntityPolicyInput{
			ReputationEntityPolicy:    aws.String("arn:" + p.cfg.partition() + ":ses:" + p.cfg.Region + ":aws:reputation-policy/standard"),
			ReputationEntityReference: tenant.TenantArn,
			ReputationEntityType:      types.ReputationEntityTypeResource,
		})
	}
	return nil
}

func (p *sesProvider) associate(ctx context.Context, orgID uuid.UUID, arn string) error {
	_, err := p.client.CreateTenantResourceAssociation(ctx, &sesv2.CreateTenantResourceAssociationInput{
		TenantName: aws.String(tenantName(orgID)), ResourceArn: aws.String(arn),
	})
	if err != nil && !exists(err) {
		return err
	}
	return nil
}

// unlink takes a resource off every tenant but keep. SES refuses to delete a
// domain that still belongs to one, and a domain must only ever have one owner.
func (p *sesProvider) unlink(ctx context.Context, arn, keep string) error {
	out, err := p.client.ListResourceTenants(ctx, &sesv2.ListResourceTenantsInput{ResourceArn: aws.String(arn)})
	if err != nil {
		if missing(err) {
			return nil
		}
		return err
	}
	for _, t := range out.ResourceTenants {
		if aws.ToString(t.TenantName) == keep {
			continue
		}
		_, err := p.client.DeleteTenantResourceAssociation(ctx, &sesv2.DeleteTenantResourceAssociationInput{TenantName: t.TenantName, ResourceArn: aws.String(arn)})
		if err != nil && !missing(err) {
			return err
		}
	}
	return nil
}

func ownTags() []types.Tag {
	return []types.Tag{{Key: aws.String("app"), Value: aws.String("datamart-broadcasts")}}
}

func tagged(tags []types.Tag) bool {
	for _, t := range tags {
		if aws.ToString(t.Key) == "app" && aws.ToString(t.Value) == "datamart-broadcasts" {
			return true
		}
	}
	return false
}

func mailFromDomain(domain string) string { return "bounce." + domain }

func (p *sesProvider) AddDomain(ctx context.Context, orgID uuid.UUID, domain string) ([]string, error) {
	var tokens []string
	out, err := p.client.CreateEmailIdentity(ctx, &sesv2.CreateEmailIdentityInput{
		EmailIdentity:         aws.String(domain),
		DkimSigningAttributes: &types.DkimSigningAttributes{NextSigningKeyLength: types.DkimSigningKeyLengthRsa2048Bit},
		Tags:                  ownTags(),
	})
	switch {
	case err == nil:
		if out.DkimAttributes != nil {
			tokens = out.DkimAttributes.Tokens
		}
	case exists(err):
		// Left by an earlier claim, unless something else owns it.
		id, gerr := p.client.GetEmailIdentity(ctx, &sesv2.GetEmailIdentityInput{EmailIdentity: aws.String(domain)})
		if gerr != nil {
			return nil, gerr
		}
		if !tagged(id.Tags) {
			return nil, errForeignIdentity
		}
		if id.DkimAttributes != nil {
			tokens = id.DkimAttributes.Tokens
		}
		if err := p.unlink(ctx, p.cfg.arn("identity/"+domain), tenantName(orgID)); err != nil {
			return nil, err
		}
	default:
		return nil, err
	}
	if len(tokens) == 0 {
		return nil, errors.New("ses returned no DKIM records")
	}
	if _, err := p.client.PutEmailIdentityMailFromAttributes(ctx, &sesv2.PutEmailIdentityMailFromAttributesInput{
		EmailIdentity:       aws.String(domain),
		MailFromDomain:      aws.String(mailFromDomain(domain)),
		BehaviorOnMxFailure: types.BehaviorOnMxFailureUseDefaultValue,
	}); err != nil {
		return nil, err
	}
	return tokens, p.associate(ctx, orgID, p.cfg.arn("identity/"+domain))
}

func (p *sesProvider) DomainState(ctx context.Context, domain string) (domainState, error) {
	id, err := p.client.GetEmailIdentity(ctx, &sesv2.GetEmailIdentityInput{EmailIdentity: aws.String(domain)})
	if err != nil {
		if missing(err) {
			return domainState{}, nil
		}
		return domainState{}, err
	}
	s := domainState{Verified: id.VerifiedForSendingStatus && id.DkimAttributes != nil && id.DkimAttributes.Status == types.DkimStatusSuccess}
	s.MailFrom = id.MailFromAttributes != nil && id.MailFromAttributes.MailFromDomainStatus == types.MailFromDomainStatusSuccess
	return s, nil
}

func (p *sesProvider) RemoveDomain(ctx context.Context, domain string) error {
	id, err := p.client.GetEmailIdentity(ctx, &sesv2.GetEmailIdentityInput{EmailIdentity: aws.String(domain)})
	if err != nil {
		if missing(err) {
			return nil
		}
		return err
	}
	if !tagged(id.Tags) {
		return nil
	}
	if err := p.unlink(ctx, p.cfg.arn("identity/"+domain), ""); err != nil {
		return err
	}
	_, err = p.client.DeleteEmailIdentity(ctx, &sesv2.DeleteEmailIdentityInput{EmailIdentity: aws.String(domain)})
	if err != nil && !missing(err) {
		return err
	}
	return nil
}

func (p *sesProvider) Send(ctx context.Context, m outgoing) (string, *sendError) {
	utf8 := aws.String("UTF-8")
	in := &sesv2.SendEmailInput{
		FromEmailAddress:     aws.String(m.From.String()),
		Destination:          &types.Destination{ToAddresses: []string{m.To}},
		ConfigurationSetName: aws.String(tenantName(m.OrgID)),
		TenantName:           aws.String(tenantName(m.OrgID)),
		EmailTags: []types.MessageTag{
			{Name: aws.String("broadcast_id"), Value: aws.String(m.BroadcastID.String())},
			{Name: aws.String("recipient_id"), Value: aws.String(m.RecipientID.String())},
		},
		Content: &types.EmailContent{Simple: &types.Message{
			Subject: &types.Content{Data: aws.String(m.Subject), Charset: utf8},
			Body: &types.Body{
				Html: &types.Content{Data: aws.String(m.HTML), Charset: utf8},
				Text: &types.Content{Data: aws.String(m.Text), Charset: utf8},
			},
			Headers: []types.MessageHeader{
				{Name: aws.String("List-Unsubscribe"), Value: aws.String("<" + m.Unsubscribe + ">")},
				{Name: aws.String("List-Unsubscribe-Post"), Value: aws.String("List-Unsubscribe=One-Click")},
			},
		}},
	}
	if m.ReplyTo != "" {
		in.ReplyToAddresses = []string{m.ReplyTo}
	}
	out, err := p.sender.SendEmail(ctx, in)
	if err != nil {
		return "", classify(err)
	}
	return aws.ToString(out.MessageId), nil
}

// classify sorts a failed send. Only an answer from SES proves nothing went
// out; a timeout or a server error leaves the send unknown.
func classify(err error) *sendError {
	var (
		throttled *types.TooManyRequestsException
		limit     *types.LimitExceededException
		suspended *types.AccountSuspendedException
		paused    *types.SendingPausedException
		mailFrom  *types.MailFromDomainNotVerifiedException
		notFound  *types.NotFoundException
		rejected  *types.MessageRejected
		bad       *types.BadRequestException
		api       smithy.APIError
	)
	text := strings.ToLower(err.Error())
	switch {
	case errors.As(err, &throttled), errors.As(err, &limit):
		if strings.Contains(text, "daily") {
			return &sendError{failQuota, err}
		}
		return &sendError{failThrottled, err}
	case errors.As(err, &suspended), errors.As(err, &paused), errors.As(err, &mailFrom), errors.As(err, &notFound):
		return &sendError{failBlocked, err}
	case errors.As(err, &rejected):
		if strings.Contains(text, "not verified") {
			return &sendError{failBlocked, err}
		}
		return &sendError{failRejected, err}
	case errors.As(err, &bad):
		if strings.Contains(text, "tenant") || strings.Contains(text, "paused") {
			return &sendError{failBlocked, err}
		}
		return &sendError{failRejected, err}
	case errors.As(err, &api):
		switch api.ErrorCode() {
		case "ThrottlingException", "Throttling":
			return &sendError{failThrottled, err}
		case "AccessDeniedException", "UnrecognizedClientException", "ExpiredTokenException", "InvalidClientTokenId", "SignatureDoesNotMatch":
			return &sendError{failBlocked, err}
		}
	}
	return &sendError{failUnknown, err}
}

func (p *sesProvider) Account(ctx context.Context) (accountState, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := p.client.GetAccount(ctx, &sesv2.GetAccountInput{})
	if err != nil {
		return accountState{}, err
	}
	s := accountState{Enabled: out.SendingEnabled}
	if out.SendQuota != nil {
		s.Max24h, s.Sent24h, s.Rate = out.SendQuota.Max24HourSend, out.SendQuota.SentLast24Hours, out.SendQuota.MaxSendRate
	}
	return s, nil
}
