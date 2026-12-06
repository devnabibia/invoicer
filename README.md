# Invoicer

Send invoices, let customers pay with **M-Pesa** from a link, get **marked paid automatically**,
and have late payers **reminded by SMS and email** until they pay.

Built for freelancers and small shops who lose money to forgotten or late payments.

* **One program, no setup.** Standard library only. No Docker, no database server, no dependencies.
* **Works out of the box.** It starts with a built-in Safaricom *simulator* and log-only SMS/email,
  so you can try every payment path today without any credentials.

## Try it (Windows PowerShell, macOS, Linux)

```powershell
go run . -demo
```

It prints the dashboard address and an **API key** (also saved in `data/secrets.json`).
Open http://127.0.0.1:8080, paste the key, and you will see three demo invoices.

1. Click **Copy link** on any invoice and open it in a new tab. That is what your customer sees.
2. Press **Pay with M-Pesa**. After about 4 seconds the simulated customer "approves", the invoice flips to
   **paid**, and a receipt "SMS" appears in the terminal.
3. Press **Remind** on an invoice to see a reminder message in the terminal.

### Make the simulator misbehave

The last four digits of the phone number you pay with choose what the fake customer does:

| Phone ends in | What happens |
|---|---|
| anything else | pays successfully |
| `0000` | cancels the prompt |
| `1111` | insufficient funds |
| `3333` | phone unreachable (timeout) |
| `2222` | **pays, but Safaricom's callback is lost.** The invoice is still marked paid within ~2 minutes because the reconciler asks Safaricom what happened |

## Create invoices from code

```powershell
$h = @{ Authorization = "Bearer YOUR_API_KEY"; "Idempotency-Key" = [guid]::NewGuid().ToString() }
$body = @{
  customer = @{ name = "Achieng Otieno"; phone = "0712 345 678"; email = "achieng@example.com" }
  items    = @(@{ description = "Logo design"; quantity = 1; unit_price_minor = 1500000 })   # KES 15,000
  due_date = "2026-12-31"
} | ConvertTo-Json -Depth 5
Invoke-RestMethod -Method Post -Uri http://127.0.0.1:8080/api/invoices -Headers $h -Body $body -ContentType "application/json"
```

Amounts are in **minor units** (cents): `1500000` = KES 15,000. KES invoices must be whole shillings.
The response includes `pay_url`: send that to your customer (reminders do this automatically).

| Endpoint | Purpose |
|---|---|
| `POST /api/invoices` | create (send `Idempotency-Key` so retries never duplicate) |
| `GET /api/invoices?status=unpaid\|overdue\|paid\|void&q=` | list / search |
| `GET /api/invoices/{id}` | detail with payments |
| `GET /api/invoices/{id}/pdf` | download a printable PDF invoice (API key required) |
| `POST /api/invoices/{id}/remind` · `/void` · `/payments` | nudge now · cancel · record cash/bank payment |
| `GET /api/stats` | outstanding, overdue, collected this month |
| `GET /api/reports` | 12-month invoiced/collected trend, outstanding, overdue and payment-method totals |
| `GET /api/customers?q=` · `GET /api/customers/{id}` | searchable customer directory, balances and invoice history |
| `GET /api/recurring` · `POST /api/recurring` | list or create weekly, monthly and yearly invoice schedules |
| `PATCH /api/recurring/{id}` | pause or resume a recurring schedule (`{"active":false}`) |
| `GET /api/notifications?status=failed` · `POST .../{id}/retry` | undelivered messages |
| `GET /api/payments/unmatched` · `POST /api/payments/{id}/assign` | money that arrived with a mistyped account number |

## How it handles reminders

Default schedule (`-reminders -3,0,3,7,14`): 3 days before the due date, on the day, then 3, 7 and 14 days late, at 09:00 Nairobi time.

* Paying (or voiding) **cancels every pending reminder**, even ones already queued but not yet sent.
* **No SMS between 21:00 and 07:00.** They wait for the morning. Email is not delayed.
* If the server was off for a week, only the **newest** due reminder is sent, not a burst of five.
* Reminder text is built **at send time** ("5 days overdue"), so a late message is never misleading.
* Customers get an automatic **receipt** (and the remaining balance for part payments).

## Going live with real M-Pesa

> The Safaricom integration follows the public Daraja documentation and is tested against my simulator
> and recorded payload shapes. **I have not run it against Safaricom's servers.** Test in the
> sandbox first (`-mpesa sandbox`) before using `-mpesa live`.

1. Create an app on https://developer.safaricom.co.ke to get a **consumer key and secret**. For live use you also need your
   Paybill/Till **shortcode** and **Lipa na M-Pesa passkey** from Safaricom.
2. Your server must be reachable from the internet over **HTTPS** (Safaricom cannot call `localhost`).
   Use a small VPS, or a tunnel such as Cloudflare Tunnel or ngrok while testing.
3. Start it:

```powershell
$env:MPESA_CONSUMER_KEY="..."; $env:MPESA_CONSUMER_SECRET="..."; $env:MPESA_PASSKEY="..."
go run . -mpesa sandbox -mpesa-shortcode 174379 -base-url https://pay.yourdomain.com -business "Kisumu Print Shop"
```

4. **Paybill payments** (customers paying your Paybill directly): register these URLs with Safaricom. The secret is in `data/secrets.json`.

   * Validation: `https://pay.yourdomain.com/hooks/c2b/validation/<webhook_secret>`
   * Confirmation: `https://pay.yourdomain.com/hooks/c2b/confirmation/<webhook_secret>`

   Customers type the invoice number (`INV-0007`, `inv0007` or just `7`) as the **account number**. A payment with a
   mistyped account is never lost: it shows up under *Needs attention* so you can assign it.
   (The URLs deliberately avoid the word "mpesa", which Safaricom rejects when registering C2B URLs.)

### SMS and email

```powershell
# SMS through Africa's Talking
$env:AT_USERNAME="yourapp"; $env:AT_API_KEY="..."   # then add: -sms africastalking -at-sender YOURNAME
# Email through any SMTP server
go run . -smtp-host smtp.gmail.com -smtp-user you@gmail.com -smtp-pass "app-password" -smtp-from you@gmail.com
```

All options: `go run . -h`. Every flag also has an environment variable (see `main.go`).

## Why it is reliable (the interesting engineering)

| Problem in real life | What Invoicer does | Where |
|---|---|---|
| Safaricom sends the same callback twice | Payments are de-duplicated on the M-Pesa receipt / transaction id | `service/payments.go` |
| A callback is **lost** and the customer already paid | The reconciler asks Safaricom (STK Query) about every prompt that never answered | `service/workers.go` |
| A late callback arrives after the query already settled it | Counted once; the provisional reference is upgraded to the real receipt number | `settleSTK` |
| You crash after Safaricom accepted a prompt | The attempt is saved **before** calling Safaricom, so the callback can always be matched | `InitiateSTK` |
| SMS provider is down | Notifications are written to an **outbox** in the same transaction as the event, retried with backoff (30 s to 6 h), then dead-lettered and retryable from the dashboard | `service/workers.go` |
| Customer pays while a reminder is queued | The reminder is cancelled, and re-checked right before sending | `deliver` |
| Client retries `POST /api/invoices` | `Idempotency-Key` returns the original invoice | `CreateInvoice` |
| Customer double-clicks "Pay" | A prompt sent in the last 60 s is reused; max 5 prompts per invoice per hour | `InitiateSTK` |
| Forged webhook | Unguessable secret in the URL, and a callback is only honoured if it matches a prompt **we** sent | `httpapi.go` |
| Power cut mid-write | Each transaction is one fsynced journal line; a torn last line is detected and dropped on startup | `store/store.go` |
| Wrong account number on Paybill | Kept as an **unmatched payment** instead of being dropped | `HandleC2B` |

Other details: money is integer minor units (never floats), pay links are 192-bit random tokens, secrets are masked in logs,
the pay page is HTML-escaped and sends `Referrer-Policy: no-referrer`, and unknown JSON fields are rejected.

## Tests

```powershell
go test ./...        # 54 tests
go test -race ./...  # with the race detector (needs a C compiler on Windows)
```

They cover the store (including crash recovery), the M-Pesa client against the simulator, every payment path over real HTTP
(STK success, cancel, lost callback, Paybill, duplicates, forged webhooks), the retry/dead-letter pipeline, quiet hours, and concurrency.

## Limits you should know about

* **One process per data folder.** The embedded store is for a single server and thousands of invoices, not a cluster.
  Never run two instances on the same `data/` folder. Back up by copying `data/` (stop the server first for a perfectly clean copy).
  The storage sits behind the `store.Reader` interface, so moving to PostgreSQL later is contained.
* Delivery is **at-least-once**: if the server dies after the SMS provider accepted a message but before it was recorded, that message may be sent twice.
* KES only for M-Pesa. Stripe/cards are not built in. (The payment code is isolated behind the `Payer` interface for that.)
* No multi-user accounts: one API key protects the admin side.
* Customer records are currently derived from invoice billing details. Editing a customer contact does not rewrite historical invoices; a dedicated customer master record is a future migration.
* Recurring schedules generate invoices automatically while the server is running. Missed dates are caught up in bounded batches; generated invoices are idempotent across restarts. The dashboard was syntax-checked but I could not drive it in a real browser.

## Layout

```
main.go                      config, wiring, graceful shutdown
internal/domain              invoices, validation, phone numbers, reminder + quiet-hours rules
internal/store               embedded transactional store (journal + snapshot)
internal/mpesa               Daraja client, callback parsers, Safaricom simulator
internal/notify              SMS (Africa's Talking), SMTP email, log sender
internal/service             business logic + scheduler / dispatcher / reconciler workers
internal/httpapi             admin API, customer pay page, webhooks, dashboard
```
