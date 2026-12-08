# Webhook dead letter

**What this means.** A partner's endpoint failed every attempt on the retry
schedule. The deliveries are recorded, replayable, and possibly left the
subscription paused.

**How to confirm.** `echo_webhook_attempts_total{outcome="dead"}` rose.
`SELECT status, count(*) FROM deliveries GROUP BY status;` shows `dead`.

**What to do.**
1. Check the subscription's status: `paused` means repeated failure tripped the
   automatic pause.
2. Ask the partner to confirm their endpoint; a `410` disables it outright.
3. When it is healthy, replay the window as an operator:
   `POST /v1/webhooks/subscriptions/{id}/replay` with a reason. The replay is
   audited.

**What not to do.** Do not delete dead deliveries: they are the record of what
the partner missed.

**How to know it is fixed.** New deliveries are `delivered`, and the replay's
requeued rows drain.

**Escalate** to the integration owner if a partner is unreachable for a day.
