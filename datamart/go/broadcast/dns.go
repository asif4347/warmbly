package datamartbroadcast

import (
	"context"
	"net"
	"regexp"
	"strings"
	"time"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"

	"github.com/warmbly/warmbly/internal/errx"
)

// Record is one DNS record the customer adds, with whether we can see it yet.
type Record struct {
	Purpose  string `json:"purpose"`
	Type     string `json:"type"`
	Name     string `json:"name"`
	Value    string `json:"value"`
	Priority int    `json:"priority,omitempty"`
	OK       bool   `json:"ok"`
}

type txtLookup func(ctx context.Context, name string) ([]string, error)

func lookupTXT(ctx context.Context, name string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	return net.DefaultResolver.LookupTXT(ctx, name)
}

var hostPattern = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]$`)

// mailboxHosts are domains people have an address at but do not own.
var mailboxHosts = map[string]bool{
	"gmail.com": true, "googlemail.com": true, "outlook.com": true, "hotmail.com": true, "live.com": true,
	"yahoo.com": true, "icloud.com": true, "me.com": true, "aol.com": true, "proton.me": true, "protonmail.com": true,
	"gmx.com": true, "zoho.com": true, "mail.com": true,
}

// cleanDomain normalises what someone typed ("https://News.Acme.com/") and
// refuses what cannot be a sending domain.
func (c Config) cleanDomain(raw string) (string, *errx.Error) {
	bad := func(msg string) (string, *errx.Error) { return "", errx.New(errx.BadRequest, msg) }
	d := strings.ToLower(strings.TrimSpace(raw))
	if i := strings.Index(d, "://"); i >= 0 {
		d = d[i+3:]
	}
	if i := strings.LastIndex(d, "@"); i >= 0 {
		d = d[i+1:]
	}
	d, _, _ = strings.Cut(d, "/")
	d = strings.TrimSuffix(strings.TrimPrefix(d, "www."), ".")
	if ascii, err := idna.Lookup.ToASCII(d); err == nil {
		d = ascii
	}
	// 40 leaves room for the "_domainkey" and "bounce." names under it.
	if len(d) > 200 || !hostPattern.MatchString(d) {
		return bad("Enter a domain like news.yourcompany.com.")
	}
	root, err := publicsuffix.EffectiveTLDPlusOne(d)
	if err != nil {
		return bad("Enter a domain you own, like news.yourcompany.com.")
	}
	if mailboxHosts[root] {
		return bad("That is an email provider's domain. Use a domain your company owns.")
	}
	for _, r := range c.Reserved {
		if d == r || strings.HasSuffix(d, "."+r) {
			return bad("That domain cannot be used here.")
		}
	}
	return d, nil
}

func isRootDomain(d string) bool {
	root, err := publicsuffix.EffectiveTLDPlusOne(d)
	return err == nil && root == d
}

func ownershipName(domain string) string { return "_dm-verify." + domain }

func ownershipValue(token string) string { return "datamart-verify=" + token }

func (c Config) records(d *Domain) []Record {
	out := []Record{{Purpose: "ownership", Type: "TXT", Name: ownershipName(d.Domain), Value: ownershipValue(d.verifyToken), OK: d.OwnershipOK}}
	for _, t := range d.dkimTokens {
		out = append(out, Record{Purpose: "dkim", Type: "CNAME", Name: t + "._domainkey." + d.Domain, Value: t + ".dkim.amazonses.com", OK: d.DKIMOK})
	}
	return append(out,
		Record{Purpose: "spf", Type: "MX", Name: mailFromDomain(d.Domain), Value: "feedback-smtp." + c.Region + ".amazonses.com", Priority: 10, OK: d.MailFromOK},
		Record{Purpose: "spf", Type: "TXT", Name: mailFromDomain(d.Domain), Value: "v=spf1 include:amazonses.com ~all", OK: d.MailFromOK},
		Record{Purpose: "dmarc", Type: "TXT", Name: "_dmarc." + d.Domain, Value: "v=DMARC1; p=none;", OK: d.DMARCOK},
	)
}

func hasOwnership(ctx context.Context, look txtLookup, domain, token string) bool {
	txts, err := look(ctx, ownershipName(domain))
	if err != nil {
		return false
	}
	for _, t := range txts {
		if strings.TrimSpace(t) == ownershipValue(token) {
			return true
		}
	}
	return false
}

// hasDMARC accepts a policy on the domain itself or on the domain it sits
// under, which is where receivers look next.
func hasDMARC(ctx context.Context, look txtLookup, domain string) bool {
	names := []string{domain}
	if root, err := publicsuffix.EffectiveTLDPlusOne(domain); err == nil && root != domain {
		names = append(names, root)
	}
	for _, n := range names {
		txts, err := look(ctx, "_dmarc."+n)
		if err != nil {
			continue
		}
		for _, t := range txts {
			if strings.HasPrefix(strings.ToLower(strings.ReplaceAll(strings.TrimSpace(t), " ", "")), "v=dmarc1") {
				return true
			}
		}
	}
	return false
}
