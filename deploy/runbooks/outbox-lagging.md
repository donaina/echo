# Outbox lagging

**What this means.** Events are committed to an outbox table but not published.
Consumers are behind; nothing is lost yet.

**How to confirm.** `echo_outbox_oldest_unpublished_seconds` is above 30 and
rising. The relay's log says `outbox: publish failed` or `listen failed`.

**What to do.**
1. Is NATS up? `docker compose ps nats`, and the stream exists:
   `nats stream ls` on the JetStream monitoring port.
2. Is the publishing service running? The relay lives in the service that owns
   the outbox (transfer today).
3. If NATS was down and is back, the relay drains by itself. Watch the age fall.

**What not to do.** Do not mark rows published by hand: publishing is the only
thing that makes "the event exists" true for consumers.

**How to know it is fixed.** The age returns to single digits and stops rising.

**Escalate** to the service owner if the age is over 15 minutes.
