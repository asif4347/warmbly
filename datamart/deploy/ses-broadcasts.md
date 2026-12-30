# Turning on broadcasts

Broadcasts send through Amazon SES in an AWS account used for nothing else, so
one customer's bad list can never pause our own sign-in emails.

## 1. The AWS account

1. In AWS Organizations, create a member account, for example
   `datamart-broadcasts`.
2. In that account, in us-east-1, deploy `ses-broadcasts.yaml` with
   `ServerRoleArn` set to the server's role, a long random `ExternalId`, and
   `Subscribe` left at `no`.
3. Ask AWS for production access to SES: mail type **Marketing**. Say that
   customers send to people who opted in on their own domains, each customer is
   an SES tenant, every email has one-click unsubscribe, bounces and complaints
   are suppressed automatically, and a domain stops at 2% bounces or 0.1%
   complaints.

## 2. The server

1. Let the server's role assume the new one: add `sts:AssumeRole` on the
   stack's `RoleArn` output to `datamart-warmup-ec2`.
2. In `.env`: `DATAMART_SES_REGION=us-east-1`, `DATAMART_SES_ROLE_ARN` and
   `DATAMART_SES_TOPIC_ARN` from the stack's outputs, `DATAMART_SES_EXTERNAL_ID`,
   and `DATAMART_BROADCAST_ORGS` with the workspace's organization id.
3. Address checking must work before an old list goes out. Set
   `EMAIL_VERIFY_MILLIONVERIFIER_API_KEY`.
4. Deploy backend and web, see "Deploying app code" in `../CLAUDE.md`. The log
   says `datamart broadcasts: running`.
5. Update the stack with `Subscribe=yes`. The log then says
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
