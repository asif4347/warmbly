// Package datamartbroadcast sends one email to a large opted-in list from a
// customer's own domain through Amazon SES. Datamart only, not part of Warmbly:
// copied into internal/app/datamartbroadcast by datamart/rebrand.py.
//
// Campaigns stay the tool for cold outreach: many warmed mailboxes, a few dozen
// emails a day each. A broadcast is the opposite shape (one domain, thousands
// of emails) and SES only allows it for people who asked for the mail, so the
// guards here are about keeping a list honest: proof of the domain, a stated
// permission source, a ramp that only grows while results are good, and an
// automatic stop on bounces or complaints.
//
// Every table lives in the "datamart" schema, outside upstream's migrations.
package datamartbroadcast

import (
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Config is read once at boot. An empty Region leaves the feature off.
type Config struct {
	Region     string
	RoleARN    string // assumed for every SES call; empty uses the process's own identity
	ExternalID string
	TopicARN   string // SNS topic SES publishes delivery events to
	Endpoint   string // a fake SES on this machine; refused for any other host

	Orgs     map[uuid.UUID]bool
	AllOrgs  bool
	Reserved []string // domains nobody may add, ours first

	RatePerSecond int
	RampStart     int // emails a domain may send in its first 24 hours
	DomainDaily   int // ceiling the ramp grows to
	OrgMonthly    int
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name))); err == nil && v > 0 {
		return v
	}
	return def
}

func splitList(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.ToLower(strings.TrimSpace(v)); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// ConfigFromEnv reads the DATAMART_SES_* and DATAMART_BROADCAST_* settings.
func ConfigFromEnv() Config {
	c := Config{
		Region:        strings.TrimSpace(os.Getenv("DATAMART_SES_REGION")),
		RoleARN:       strings.TrimSpace(os.Getenv("DATAMART_SES_ROLE_ARN")),
		ExternalID:    strings.TrimSpace(os.Getenv("DATAMART_SES_EXTERNAL_ID")),
		TopicARN:      strings.TrimSpace(os.Getenv("DATAMART_SES_TOPIC_ARN")),
		Endpoint:      strings.TrimSpace(os.Getenv("DATAMART_SES_ENDPOINT")),
		Orgs:          map[uuid.UUID]bool{},
		Reserved:      append([]string{"dtm.global", "dtm.io", "rubyorbit.com"}, splitList(os.Getenv("DATAMART_BROADCAST_RESERVED_DOMAINS"))...),
		RatePerSecond: envInt("DATAMART_BROADCAST_RATE", 10),
		RampStart:     envInt("DATAMART_BROADCAST_RAMP_START", 200),
		DomainDaily:   envInt("DATAMART_BROADCAST_DOMAIN_DAILY", 20000),
		OrgMonthly:    envInt("DATAMART_BROADCAST_ORG_MONTHLY", 150000),
	}
	for _, v := range splitList(os.Getenv("DATAMART_BROADCAST_ORGS")) {
		if v == "*" {
			c.AllOrgs = true
			continue
		}
		if id, err := uuid.Parse(v); err == nil {
			c.Orgs[id] = true
		}
	}
	return c
}

// Local reports a fake SES on this machine. Only then are DNS checks skipped.
func (c Config) Local() bool {
	if c.Endpoint == "" {
		return false
	}
	u, err := url.Parse(c.Endpoint)
	if err != nil {
		return false
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

// Ready reports whether the feature can run at all.
func (c Config) Ready() bool {
	return c.Region != "" && c.TopicARN != "" && (c.Endpoint == "" || c.Local())
}

// Allows reports whether a workspace may use broadcasts.
func (c Config) Allows(orgID uuid.UUID) bool {
	return c.AllOrgs || c.Orgs[orgID]
}

// account is the AWS account that owns the topic, and so the identities.
func (c Config) account() string {
	if p := strings.Split(c.TopicARN, ":"); len(p) >= 6 {
		return p[4]
	}
	return ""
}

func (c Config) partition() string {
	if p := strings.Split(c.TopicARN, ":"); len(p) >= 2 && p[1] != "" {
		return p[1]
	}
	return "aws"
}

func (c Config) arn(resource string) string {
	return "arn:" + c.partition() + ":ses:" + c.Region + ":" + c.account() + ":" + resource
}

const (
	tickEvery     = time.Second
	verifyEvery   = time.Minute
	recheckAfter  = 6 * time.Hour
	stuckAfter    = 10 * time.Minute
	pendingMaxAge = 14 * 24 * time.Hour
)
