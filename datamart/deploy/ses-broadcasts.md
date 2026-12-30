# Turning on broadcasts

Broadcasts send through Amazon SES in **us-east-2** of the Ruby Orbit AWS
account. Our own sign-in and approval emails go out from us-east-1 of the same
account, so the two never share a sending limit or an approval. Never point
broadcasts at us-east-1. If many customers use this one day, move it to an
account of its own: only the role and topic in `.env` change.

Live since 30 Dec 2026, switched on for the Software Pro Digital and
Ruby Orbit workspaces. `rubyorbit.com` and its subdomains are still blocked in `config.go`.
Still to do: address checking (step 2 below) and the first real send (part 3).

## 1. AWS (done)

1. The stack `datamart-broadcasts` in us-east-2, from `ses-broadcasts.yaml`:
   the event topic, and a role only the server can take on, for SES in that
   region alone. Its settings are in the SecureString SSM parameter
   `/datamart-warmup/broadcasts` (us-east-1).
2. Production access for SES in us-east-2, mail type **Marketing**: granted, for
   50,000 a day at 14 a second. What we promised AWS: opted-in lists only, old
   lists checked first, 200 a day for a new domain, stops at 2% bounces and 0.1%
   complaints. Keep the product true to it.

## 2. The server

1. Copy the settings from `/datamart-warmup/broadcasts` into `.env`, and set
   `DATAMART_BROADCAST_ORGS` to the organization ids, separated by commas.
2. Address checking must work before an old list goes out. Set
   `EMAIL_VERIFY_MILLIONVERIFIER_API_KEY`. The app refuses to send a list of 50
   or more while over 20% of it is unchecked.
3. Deploy backend and web, see "Deploying app code" in `../CLAUDE.md`. The log
   says `datamart broadcasts: running`.
4. Update the stack with `Subscribe=yes`. The log then says
   `subscribed to SES events`. Without this step nothing learns about bounces,
   so do not send before it.

## 3. The first send

1. Add a domain and its records, then send yourself a test.
2. Send to `bounce@simulator.amazonses.com` and
   `complaint@simulator.amazonses.com` as contacts: both must show up in the
   results and on the suppression list.
3. Only then the customer's list, most recent customers first.

## Limits

| Setting | Default | What it does |
|---|---|---|
| `DATAMART_BROADCAST_RAMP_START` | 200 | Emails a new domain may send in its first 24 hours |
| `DATAMART_BROADCAST_DOMAIN_DAILY` | 20000 | The most a domain grows to. Each day may reach twice its best earlier day while bounces stay at 1% or less |
| `DATAMART_BROADCAST_ORG_MONTHLY` | 150000 | Per workspace, per calendar month |
| `DATAMART_BROADCAST_RATE` | 10 | Emails a second across everyone, never above 80% of what SES allows |

To turn it off, empty `DATAMART_SES_REGION` and restart the backend. Nothing
queued is lost, and unsubscribe links in emails already sent stop working until
it is on again, so prefer emptying `DATAMART_BROADCAST_ORGS` instead.
