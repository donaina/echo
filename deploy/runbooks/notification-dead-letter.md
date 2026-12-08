# Notification dead letter

**What this means.** A message could not be rendered or delivered after five
attempts. The customer may not have been told about a transfer.

**How to confirm.** `echo_notifications_sent_total{outcome="dead"}` rose, and
`SELECT status, last_error FROM notifications WHERE status = 'dead';` says why.

**What to do.**
1. `lookup recipient` means auth could not resolve the user — check auth and
   the user's status.
2. `provider is down` means SMTP or the message directory. Fix the provider.
3. Once fixed, a dead notification is re-sent by setting it back to pending:
   `UPDATE notifications SET status='pending', attempts=0 WHERE id = ...`, in
   the notification database only.

**What not to do.** Do not resend by re-publishing the event: the inbox will
ignore it, which is the point of the inbox.

**How to know it is fixed.** The notification reaches `sent` and its file or
SMTP delivery lands.

**Escalate** to the notification owner if a payment receipt is missing.
