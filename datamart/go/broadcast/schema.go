package datamartbroadcast

import "context"

// The tables sit in their own schema and are created here rather than in
// upstream's numbered migrations, which a fork cannot safely extend. Every
// statement is safe to run again.
const schemaSQL = `
CREATE SCHEMA IF NOT EXISTS datamart;

CREATE TABLE IF NOT EXISTS datamart.broadcast_domains (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id  uuid NOT NULL REFERENCES public.organizations(id) ON DELETE CASCADE,
    domain           text NOT NULL UNIQUE,
    verify_token     text NOT NULL,
    dkim_tokens      text[] NOT NULL DEFAULT '{}',
    ownership_ok     boolean NOT NULL DEFAULT false,
    dkim_ok          boolean NOT NULL DEFAULT false,
    mail_from_ok     boolean NOT NULL DEFAULT false,
    dmarc_ok         boolean NOT NULL DEFAULT false,
    verified_at      timestamptz,
    last_checked_at  timestamptz,
    paused_at        timestamptz,
    pause_reason     text NOT NULL DEFAULT '',
    pause_count      int NOT NULL DEFAULT 0,
    health_since     timestamptz NOT NULL DEFAULT to_timestamp(0),
    created_by       uuid,
    created_at       timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS broadcast_domains_org ON datamart.broadcast_domains (organization_id);

CREATE TABLE IF NOT EXISTS datamart.broadcasts (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id    uuid NOT NULL REFERENCES public.organizations(id) ON DELETE CASCADE,
    domain_id          uuid REFERENCES datamart.broadcast_domains(id) ON DELETE SET NULL,
    name               text NOT NULL,
    from_name          text NOT NULL DEFAULT '',
    from_local         text NOT NULL DEFAULT 'hello',
    reply_to           text NOT NULL DEFAULT '',
    subject            text NOT NULL DEFAULT '',
    preheader          text NOT NULL DEFAULT '',
    body_html          text NOT NULL DEFAULT '',
    body_code          boolean NOT NULL DEFAULT false,
    footer_address     text NOT NULL DEFAULT '',
    track_clicks       boolean NOT NULL DEFAULT true,
    segment_ids        uuid[] NOT NULL DEFAULT '{}',
    send_order         text NOT NULL DEFAULT 'newest' CHECK (send_order IN ('newest', 'field')),
    order_field        text NOT NULL DEFAULT '',
    status             text NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'scheduled', 'sending', 'paused', 'done', 'cancelled')),
    status_reason      text NOT NULL DEFAULT '',
    permission_source  text NOT NULL DEFAULT '',
    permission_by      uuid,
    permission_at      timestamptz,
    scheduled_at       timestamptz,
    started_at         timestamptz,
    finished_at        timestamptz,
    created_by         uuid,
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS broadcasts_org ON datamart.broadcasts (organization_id, created_at DESC);
CREATE INDEX IF NOT EXISTS broadcasts_active ON datamart.broadcasts (status) WHERE status IN ('scheduled', 'sending');

CREATE TABLE IF NOT EXISTS datamart.broadcast_recipients (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    broadcast_id     uuid NOT NULL REFERENCES datamart.broadcasts(id) ON DELETE CASCADE,
    organization_id  uuid NOT NULL,
    domain           text NOT NULL,
    contact_id       uuid REFERENCES public.contacts(id) ON DELETE SET NULL,
    email            text NOT NULL,
    position         int NOT NULL,
    status           text NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'sending', 'sent', 'skipped', 'failed', 'unknown')),
    reason           text NOT NULL DEFAULT '',
    ses_message_id   text NOT NULL DEFAULT '',
    claimed_at       timestamptz,
    sent_at          timestamptz,
    delivered_at     timestamptz,
    opened_at        timestamptz,
    clicked_at       timestamptz,
    bounced_at       timestamptz,
    complained_at    timestamptz,
    unsubscribed_at  timestamptz,
    UNIQUE (broadcast_id, email)
);
CREATE INDEX IF NOT EXISTS broadcast_recipients_queue ON datamart.broadcast_recipients (broadcast_id, position) WHERE status = 'queued';
CREATE INDEX IF NOT EXISTS broadcast_recipients_domain_use ON datamart.broadcast_recipients (domain, claimed_at) INCLUDE (status) WHERE claimed_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS broadcast_recipients_org_use ON datamart.broadcast_recipients (organization_id, claimed_at) INCLUDE (status) WHERE claimed_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS broadcast_recipients_open ON datamart.broadcast_recipients (broadcast_id, claimed_at) WHERE status = 'sending';
CREATE INDEX IF NOT EXISTS broadcast_recipients_contact ON datamart.broadcast_recipients (contact_id);
`

func (s *Service) migrate(ctx context.Context) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('datamart-broadcast-schema'))`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, schemaSQL); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
