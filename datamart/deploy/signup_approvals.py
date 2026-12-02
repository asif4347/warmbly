#!/usr/bin/env python3
"""Sign-up approval emails for Datamart Warmup (3 Dec 2026).

New self-serve accounts are held with an admin ban whose reason is
"Awaiting approval" (datamart/go/{auth,repository}/datamart_signup_approval.go).
This job runs on the server every few minutes and sends two emails through the
server's SES role, from the address in .env (EMAIL_ADDRESS):

  1. to the operator (APPROVAL_NOTIFY_TO in .env, default asif@dtm.io), once per
     new request, with the person's details and a link to approve them;
  2. to the person, once, after the operator unbans them in the admin panel.

Rejecting is leaving the account banned or deleting it; nobody is emailed.
What was sent is kept in the table datamart_signup_notices, so nothing goes twice.

Run on the host (needs docker, the warmbly-postgres-1 container and the aws CLI):
  python3 /opt/datamart-warmup/datamart/deploy/signup_approvals.py [--dry-run]
"""
import csv
import io
import json
import subprocess
import sys
from pathlib import Path

ENV_FILE = Path("/opt/datamart-warmup/.env")
DB_CONTAINER = "warmbly-postgres-1"
ADMIN_URL = "https://warmup-admin.dtm.global/users/"
APP_URL = "https://warmup.dtm.global"
HOLD_BIT = 1 << 30
REASON = "Awaiting approval"


def env() -> dict:
    out = {}
    for line in ENV_FILE.read_text().splitlines():
        if "=" in line and not line.lstrip().startswith("#"):
            k, v = line.split("=", 1)
            out[k.strip()] = v.strip().strip('"').strip("'")
    return out


def sql(query: str, params: list[str] | None = None) -> list[dict]:
    """Run SQL in the app's Postgres. Values go in as psql variables, never pasted into the query."""
    args = ["docker", "exec", "-i", DB_CONTAINER, "sh", "-c",
            'psql -v ON_ERROR_STOP=1 -U "${POSTGRES_USER:-postgres}" -d "${POSTGRES_DB:-postgres}" --csv -q '
            + " ".join(f"-v p{i}={_q(v)}" for i, v in enumerate(params or []))]
    res = subprocess.run(args, input=query, capture_output=True, text=True, timeout=60)
    if res.returncode != 0:
        raise RuntimeError(res.stderr.strip()[:500])
    text = res.stdout.strip()
    return list(csv.DictReader(io.StringIO(text))) if text else []


def _q(v: str) -> str:
    return "'" + v.replace("'", "'\\''") + "'"


def send(sender: str, to: str, subject: str, body: str, dry: bool) -> None:
    if dry:
        print(f"[dry run] to {to}: {subject}")
        return
    content = {"Simple": {"Subject": {"Data": subject, "Charset": "UTF-8"},
                          "Body": {"Text": {"Data": body, "Charset": "UTF-8"}}}}
    cmd = ["aws", "sesv2", "send-email", "--region", "us-east-1",
           "--from-email-address", sender,
           "--destination", json.dumps({"ToAddresses": [to]}),
           "--content", json.dumps(content)]
    res = subprocess.run(cmd, capture_output=True, text=True, timeout=60)
    if res.returncode != 0:
        raise RuntimeError(f"SES refused the email to {to}: {res.stderr.strip()[:300]}")
    print(f"sent to {to}: {subject}")


def main(dry: bool) -> int:
    e = env()
    sender_addr = e.get("EMAIL_ADDRESS", "noreply@mail.dtm.global")
    sender = f'{e.get("EMAIL_NAME", "Datamart Warmup")} <{sender_addr}>'
    notify_to = e.get("APPROVAL_NOTIFY_TO", "asif@dtm.io")

    sql("""CREATE TABLE IF NOT EXISTS datamart_signup_notices (
             user_id uuid PRIMARY KEY,
             requested_notified_at timestamptz,
             approved_notified_at timestamptz)""")

    # 1. New requests: held for approval and not yet reported.
    pending = sql(f"""
        SELECT u.id, u.email, coalesce(u.first_name, '') AS first_name, coalesce(u.last_name, '') AS last_name,
               to_char(u.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI') AS created,
               coalesce(host(u.signup_ip), '') AS ip,
               coalesce((SELECT o.name FROM organizations o JOIN organization_members m ON m.organization_id = o.id
                         WHERE m.user_id = u.id ORDER BY o.created_at LIMIT 1), '') AS workspace
        FROM users u
        LEFT JOIN datamart_signup_notices n ON n.user_id = u.id
        WHERE (u.ban_scope & {HOLD_BIT}) <> 0 AND n.requested_notified_at IS NULL
        ORDER BY u.created_at""")
    for r in pending:
        name = (r["first_name"] + " " + r["last_name"]).strip() or "(no name given)"
        body = (
            "A new account is waiting for your approval on Datamart Warmup.\n\n"
            f"Name: {name}\nEmail: {r['email']}\nWorkspace: {r['workspace'] or '(none)'}\n"
            f"Signed up: {r['created']} UTC\nSign-up IP: {r['ip'] or 'unknown'}\n\n"
            f"Approve: open {ADMIN_URL}{r['id']} and press Unban. They get a welcome email within a few minutes.\n"
            "Reject: leave the account banned, or delete it. Nobody is emailed.\n")
        send(sender, notify_to, f"Approve a new sign-up: {r['email']}", body, dry)
        if not dry:
            sql("""INSERT INTO datamart_signup_notices (user_id, requested_notified_at) VALUES (:'p0', now())
                   ON CONFLICT (user_id) DO UPDATE SET requested_notified_at = now()""", [r["id"]])

    # 2. Approved: their "Awaiting approval" hold was lifted and they are not banned again.
    approved = sql(f"""
        SELECT u.id, u.email, coalesce(u.first_name, '') AS first_name
        FROM users u
        JOIN datamart_signup_notices n ON n.user_id = u.id
        WHERE n.approved_notified_at IS NULL AND u.ban_scope = 0 AND u.banned_at IS NULL
          AND EXISTS (SELECT 1 FROM user_bans b WHERE b.user_id = u.id AND b.reason = '{REASON}' AND b.unbanned_at IS NOT NULL)""")
    for r in approved:
        hello = f"Hi {r['first_name']}," if r["first_name"] else "Hi,"
        body = (
            f"{hello}\n\nYour Datamart Warmup workspace is approved and ready.\n\n"
            f"Sign in at {APP_URL} with the email and password you signed up with "
            "(or Google, if that is how you joined), connect your mailboxes and turn on warmup.\n\n"
            "Datamart Warmup\n")
        send(sender, r["email"], "Your Datamart Warmup workspace is approved", body, dry)
        if not dry:
            sql("UPDATE datamart_signup_notices SET approved_notified_at = now() WHERE user_id = :'p0'", [r["id"]])

    print(f"pending reported: {len(pending)}, approvals emailed: {len(approved)}")
    return 0


if __name__ == "__main__":
    sys.exit(main("--dry-run" in sys.argv))
