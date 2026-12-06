package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/example/invoicer/internal/domain"
	"github.com/example/invoicer/internal/mpesa"
	"github.com/example/invoicer/internal/notify"
	"github.com/example/invoicer/internal/store"
)

var eat = time.FixedZone("EAT", 3*3600)

// ---------- fakes ----------

type fakePayer struct {
	mu       sync.Mutex
	pushes   []mpesa.STKRequest
	pushErr  error
	results  map[string]mpesa.QueryResult // by checkout id
	queryErr error
}

func (f *fakePayer) STKPush(_ context.Context, r mpesa.STKRequest) (mpesa.STKResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pushErr != nil {
		return mpesa.STKResponse{}, f.pushErr
	}
	f.pushes = append(f.pushes, r)
	return mpesa.STKResponse{MerchantRequestID: "mr", CheckoutRequestID: fmt.Sprintf("ws_CO_%d", len(f.pushes))}, nil
}

func (f *fakePayer) STKQuery(_ context.Context, id string) (mpesa.QueryResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.queryErr != nil {
		return mpesa.QueryResult{}, f.queryErr
	}
	if r, ok := f.results[id]; ok {
		return r, nil
	}
	return mpesa.QueryResult{}, mpesa.ErrStillProcessing
}

type recSender struct {
	mu   sync.Mutex
	sent []notify.Message
	fail error
}

func (r *recSender) Send(_ context.Context, m notify.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail != nil {
		return r.fail
	}
	r.sent = append(r.sent, m)
	return nil
}

func (r *recSender) bodies() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, m := range r.sent {
		out = append(out, m.Body)
	}
	return out
}

type env struct {
	t     *testing.T
	svc   *Service
	st    *store.Store
	payer *fakePayer
	sms   *recSender
	email *recSender
	clock time.Time
}

func newEnv(t *testing.T) *env {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e := &env{t: t, st: st, payer: &fakePayer{results: map[string]mpesa.QueryResult{}}, sms: &recSender{}, email: &recSender{},
		clock: time.Date(2026, 12, 1, 10, 0, 0, 0, eat)}
	e.svc = New(st, Config{
		BusinessName: "Acme", BaseURL: "https://pay.example", Loc: eat, ReminderOffsets: []int{-3, 0, 3},
		MaxDeliveryAttempts: 3, WebhookSecret: "sek",
	}, e.payer, map[string]notify.Sender{"sms": e.sms, "email": e.email}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	e.svc.SetClock(func() time.Time { return e.clock })
	return e
}

func (e *env) invoice(opts ...func(*domain.CreateInput)) domain.Invoice {
	e.t.Helper()
	in := domain.CreateInput{
		Customer: domain.Customer{Name: "Jane Wanjiru", Phone: "0712345678", Email: "jane@example.com"},
		Items:    []domain.Item{{Description: "Website", Quantity: 1, UnitPriceMinor: 1000000}}, // KES 10,000
		DueDate:  "2026-12-10",
	}
	for _, o := range opts {
		o(&in)
	}
	inv, _, err := e.svc.CreateInvoice(in, "")
	if err != nil {
		e.t.Fatal(err)
	}
	return inv
}

func (e *env) advance(d time.Duration) { e.clock = e.clock.Add(d) }
func (e *env) at(day string, hour, min int) {
	d, _ := time.ParseInLocation(domain.DateLayout, day, eat)
	e.clock = time.Date(d.Year(), d.Month(), d.Day(), hour, min, 0, 0, eat)
}

func (e *env) get(id string) domain.Invoice {
	e.t.Helper()
	inv, err := e.svc.GetInvoice(id)
	if err != nil {
		e.t.Fatal(err)
	}
	return inv
}

func (e *env) notifs(status domain.NotifStatus) (out []domain.Notification) {
	for _, n := range e.svc.ListNotifications(string(status)) {
		out = append(out, n)
	}
	return
}

func (e *env) reminders() (out []domain.Reminder) {
	_ = e.st.View(func(r store.Reader) error { out = r.Reminders(); return nil })
	return
}

func ctx() context.Context { return context.Background() }

// ---------- invoices ----------

func TestCreateInvoiceNumbersAndFutureOnlyReminders(t *testing.T) {
	e := newEnv(t)
	a := e.invoice()
	b := e.invoice()
	if a.Number != "INV-0001" || b.Number != "INV-0002" || a.Token == b.Token || len(a.Token) < 30 {
		t.Fatalf("%s %s tokens %q %q", a.Number, b.Number, a.Token, b.Token)
	}
	if len(e.reminders()) != 6 { // 3 offsets x 2 invoices
		t.Fatalf("want 6 reminders, got %d", len(e.reminders()))
	}

	e.at("2026-12-10", 12, 0) // due today at noon: the -3d and 0d (09:00) reminders are already in the past
	c := e.invoice()
	n := 0
	for _, r := range e.reminders() {
		if r.InvoiceID == c.ID {
			n++
			if !r.DueAt.After(e.clock) {
				t.Errorf("scheduled a reminder in the past: %v", r.DueAt)
			}
		}
	}
	if n != 1 {
		t.Fatalf("only the +3d reminder is in the future, got %d", n)
	}
}

func TestCreateInvoiceIsIdempotent(t *testing.T) {
	e := newEnv(t)
	in := domain.CreateInput{Customer: domain.Customer{Name: "A", Phone: "0712345678"},
		Items: []domain.Item{{Description: "x", Quantity: 1, UnitPriceMinor: 10000}}, DueDate: "2026-12-10"}
	first, created1, err1 := e.svc.CreateInvoice(in, "key-1")
	second, created2, err2 := e.svc.CreateInvoice(in, "key-1")
	if err1 != nil || err2 != nil || !created1 || created2 || first.ID != second.ID {
		t.Fatalf("retry with same key must return the same invoice: %v %v %v %v", created1, created2, err1, err2)
	}
	if len(e.svc.ListInvoices(InvoiceFilter{})) != 1 {
		t.Fatal("duplicate invoice created")
	}
	if _, _, err := e.svc.CreateInvoice(domain.CreateInput{}, ""); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("want validation error, got %v", err)
	}
}

func TestListFiltersAndStats(t *testing.T) {
	e := newEnv(t)
	a := e.invoice()
	b := e.invoice(func(c *domain.CreateInput) { c.Customer.Name = "Otieno Kisumu"; c.DueDate = "2026-11-20" }) // already overdue
	if _, err := e.svc.RecordManualPayment(a.ID, 400000, "cash", ""); err != nil {
		t.Fatal(err)
	}
	if got := e.svc.ListInvoices(InvoiceFilter{Status: "overdue"}); len(got) != 1 || got[0].ID != b.ID {
		t.Fatalf("overdue filter: %+v", got)
	}
	if got := e.svc.ListInvoices(InvoiceFilter{Query: "kisumu"}); len(got) != 1 || got[0].ID != b.ID {
		t.Fatalf("query filter: %+v", got)
	}
	if got := e.svc.ListInvoices(InvoiceFilter{Status: "partially_paid"}); len(got) != 1 || got[0].ID != a.ID {
		t.Fatalf("status filter: %+v", got)
	}
	st := e.svc.Stats()
	if st.OutstandingMinor != 600000+1000000 || st.OverdueMinor != 1000000 || st.PaidThisMonth != 400000 || st.OverdueCount != 1 {
		t.Fatalf("%+v", st)
	}
}

// ---------- reminders & outbox ----------

func TestSchedulerQueuesReminderOnceAndDispatcherSendsIt(t *testing.T) {
	e := newEnv(t)
	inv := e.invoice()

	e.at("2026-12-06", 12, 0)
	e.svc.SchedulerTick(ctx())
	if len(e.notifs("")) != 0 {
		t.Fatal("nothing is due yet")
	}

	e.at("2026-12-07", 9, 1)
	e.svc.SchedulerTick(ctx())
	e.svc.SchedulerTick(ctx()) // running twice must not duplicate
	if got := e.notifs(domain.NotifPending); len(got) != 2 {
		t.Fatalf("want sms+email, got %d", len(got))
	}
	e.svc.DispatchTick(ctx())

	sms, email := e.sms.bodies(), e.email.bodies()
	if len(sms) != 1 || len(email) != 1 {
		t.Fatalf("sms=%d email=%d", len(sms), len(email))
	}
	for _, want := range []string{"Acme", "Jane", inv.Number, "KES 10,000", "is due on 2026-12-10", "https://pay.example/pay/" + inv.Token} {
		if !strings.Contains(sms[0], want) {
			t.Errorf("sms missing %q: %s", want, sms[0])
		}
	}
	if !strings.Contains(email[0], "Website") || !strings.Contains(email[0], "account number "+inv.Number) {
		t.Errorf("email body: %s", email[0])
	}
	if len(e.notifs(domain.NotifSent)) != 2 {
		t.Fatal("notifications not marked sent")
	}
}

func TestOnlyNewestReminderAfterDowntime(t *testing.T) {
	e := newEnv(t)
	e.invoice()
	e.at("2026-12-14", 10, 0) // server was off for two weeks: all three reminders are due
	e.svc.SchedulerTick(ctx())

	var queued, skipped int
	for _, r := range e.reminders() {
		switch r.Status {
		case domain.ReminderQueued:
			queued++
		case domain.ReminderSkipped:
			skipped++
		}
	}
	if queued != 1 || skipped != 2 {
		t.Fatalf("queued=%d skipped=%d", queued, skipped)
	}
	e.svc.DispatchTick(ctx())
	if b := e.sms.bodies(); len(b) != 1 || !strings.Contains(b[0], "4 days overdue") {
		t.Fatalf("message must describe the state NOW: %v", b)
	}
}

func TestPaymentCancelsScheduledAndQueuedReminders(t *testing.T) {
	e := newEnv(t)
	inv := e.invoice()
	e.at("2026-12-07", 9, 1)
	e.svc.SchedulerTick(ctx()) // reminder queued, not yet delivered
	if _, err := e.svc.RecordManualPayment(inv.ID, 1000000, "cash", ""); err != nil {
		t.Fatal(err)
	}
	e.svc.DispatchTick(ctx())

	for _, m := range append(e.sms.bodies(), e.email.bodies()...) {
		if strings.Contains(m, "due on") {
			t.Fatalf("a reminder went out after the invoice was paid: %s", m)
		}
	}
	if len(e.sms.bodies()) != 1 || !strings.Contains(e.sms.bodies()[0], "paid in full") {
		t.Fatalf("expected exactly one receipt SMS, got %v", e.sms.bodies())
	}
	for _, r := range e.reminders() {
		if r.Status == domain.ReminderScheduled {
			t.Errorf("reminder %s still scheduled after payment", r.Kind)
		}
	}
	e.at("2026-12-13", 9, 5)
	e.svc.SchedulerTick(ctx()) // later reminders must stay quiet
	e.svc.DispatchTick(ctx())
	if len(e.sms.bodies()) != 1 {
		t.Fatal("reminder sent for a paid invoice")
	}
}

func TestDispatcherRetriesWithBackoffThenDeadLetters(t *testing.T) {
	e := newEnv(t)
	inv := e.invoice(func(c *domain.CreateInput) { c.Customer.Email = "" })
	e.sms.fail = errors.New("provider down")
	if _, err := e.svc.RemindNow(inv.ID); err != nil {
		t.Fatal(err)
	}

	e.svc.DispatchTick(ctx()) // attempt 1 fails
	n := e.notifs(domain.NotifPending)[0]
	if n.Attempts != 1 || n.LastError != "provider down" || n.NextAttemptAt.Sub(e.clock) != 30*time.Second {
		t.Fatalf("%+v", n)
	}
	e.svc.DispatchTick(ctx()) // not due yet: must not be attempted again
	if e.notifs(domain.NotifPending)[0].Attempts != 1 {
		t.Fatal("retried before backoff elapsed")
	}
	e.advance(31 * time.Second)
	e.svc.DispatchTick(ctx()) // attempt 2
	e.advance(3 * time.Minute)
	e.svc.DispatchTick(ctx()) // attempt 3 -> dead letter
	failed := e.notifs(domain.NotifFailed)
	if len(failed) != 1 || failed[0].Attempts != 3 {
		t.Fatalf("want 1 dead-lettered notification, got %+v", failed)
	}

	e.sms.fail = nil // provider recovers; operator retries by hand
	if _, err := e.svc.RetryNotification(failed[0].ID); err != nil {
		t.Fatal(err)
	}
	e.svc.DispatchTick(ctx())
	if len(e.notifs(domain.NotifSent)) != 1 || len(e.sms.bodies()) != 1 {
		t.Fatal("manual retry did not deliver")
	}
	if _, err := e.svc.RetryNotification(failed[0].ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("only failed notifications are retryable: %v", err)
	}
}

func TestQuietHoursDeferSMSButNotEmail(t *testing.T) {
	e := newEnv(t)
	inv := e.invoice()
	e.at("2026-12-05", 22, 30)
	if n, err := e.svc.RemindNow(inv.ID); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	e.svc.DispatchTick(ctx())
	if len(e.sms.bodies()) != 0 || len(e.email.bodies()) != 1 {
		t.Fatalf("at 22:30 only email may go out: sms=%d email=%d", len(e.sms.bodies()), len(e.email.bodies()))
	}
	e.at("2026-12-06", 7, 1)
	e.svc.DispatchTick(ctx())
	if len(e.sms.bodies()) != 1 {
		t.Fatal("SMS should go out once quiet hours end")
	}
}

func TestMissingSenderIsAFailureNotACrash(t *testing.T) {
	e := newEnv(t)
	inv := e.invoice()
	delete(e.svc.senders, "sms")
	e.svc.RemindNow(inv.ID)
	e.svc.DispatchTick(ctx())
	for _, n := range e.notifs(domain.NotifPending) {
		if n.Channel == "sms" && !strings.Contains(n.LastError, "no sender") {
			t.Fatalf("%+v", n)
		}
	}
}

// ---------- payments ----------

func TestManualPartialThenFullPayment(t *testing.T) {
	e := newEnv(t)
	inv := e.invoice()
	got, err := e.svc.RecordManualPayment(inv.ID, 300000, "bank", "TXN-1")
	if err != nil || got.Status != domain.StatusPartial || got.BalanceMinor() != 700000 {
		t.Fatalf("%+v %v", got, err)
	}
	again, _ := e.svc.RecordManualPayment(inv.ID, 300000, "bank", "TXN-1") // duplicate reference: ignored
	if again.PaidMinor != 300000 {
		t.Fatalf("duplicate bank reference double-counted: %d", again.PaidMinor)
	}
	got, _ = e.svc.RecordManualPayment(inv.ID, 700000, "cash", "")
	if got.Status != domain.StatusPaid || got.PaidAt == nil || got.BalanceMinor() != 0 {
		t.Fatalf("%+v", got)
	}
	if _, err := e.svc.RecordManualPayment(inv.ID, 0, "cash", ""); !errors.Is(err, domain.ErrValidation) {
		t.Fatal("zero amount must be rejected")
	}
	if _, err := e.svc.RecordManualPayment("nope", 100, "cash", ""); !errors.Is(err, ErrNotFound) {
		t.Fatal("unknown invoice")
	}
	if _, err := e.svc.VoidInvoice(inv.ID); !errors.Is(err, ErrConflict) {
		t.Fatal("a paid invoice cannot be voided")
	}
}

func TestVoidCancelsReminders(t *testing.T) {
	e := newEnv(t)
	inv := e.invoice()
	if _, err := e.svc.VoidInvoice(inv.ID); err != nil {
		t.Fatal(err)
	}
	for _, r := range e.reminders() {
		if r.Status != domain.ReminderCancelled {
			t.Errorf("reminder not cancelled: %+v", r)
		}
	}
	if _, err := e.svc.InitiateSTK(ctx(), inv.Token, "0712345678"); !errors.Is(err, ErrNotPayable) {
		t.Fatalf("void invoice must not be payable: %v", err)
	}
}

// ---------- M-Pesa STK ----------

func cbSuccess(checkout, receipt string, amountMinor int64) mpesa.STKCallback {
	return mpesa.STKCallback{CheckoutRequestID: checkout, ResultCode: "0", Receipt: receipt, AmountMinor: amountMinor, Phone: "254712345678"}
}

func TestSTKHappyPath(t *testing.T) {
	e := newEnv(t)
	inv := e.invoice()
	att, err := e.svc.InitiateSTK(ctx(), inv.Token, "+254 712 345 678")
	if err != nil || att.Status != domain.AttemptPending || att.CheckoutRequestID == "" {
		t.Fatalf("%+v %v", att, err)
	}
	push := e.payer.pushes[0]
	if push.AmountShillings != 10000 || push.Phone != "254712345678" || push.AccountRef != inv.Number ||
		push.CallbackURL != "https://pay.example/hooks/stk/sek" {
		t.Fatalf("%+v", push)
	}

	if err := e.svc.HandleSTKCallback(cbSuccess(att.CheckoutRequestID, "RCP123", 1000000)); err != nil {
		t.Fatal(err)
	}
	got := e.get(inv.ID)
	if got.Status != domain.StatusPaid || got.PaidMinor != 1000000 {
		t.Fatalf("%+v", got)
	}
	pays := e.svc.PaymentsFor(inv.ID)
	if len(pays) != 1 || pays[0].Reference != "RCP123" || pays[0].Method != domain.MethodMpesaSTK {
		t.Fatalf("%+v", pays)
	}
	e.svc.DispatchTick(ctx())
	if b := e.sms.bodies(); len(b) != 1 || !strings.Contains(b[0], "RCP123") || !strings.Contains(b[0], "paid in full") {
		t.Fatalf("receipt: %v", b)
	}
}

func TestDuplicateAndConcurrentCallbacksCountOnce(t *testing.T) {
	e := newEnv(t)
	inv := e.invoice()
	att, _ := e.svc.InitiateSTK(ctx(), inv.Token, "0712345678")

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := e.svc.HandleSTKCallback(cbSuccess(att.CheckoutRequestID, "RCPDUP", 1000000)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	got := e.get(inv.ID)
	if got.PaidMinor != 1000000 || len(e.svc.PaymentsFor(inv.ID)) != 1 {
		t.Fatalf("payment counted %d times (paid=%d)", len(e.svc.PaymentsFor(inv.ID)), got.PaidMinor)
	}
	e.svc.DispatchTick(ctx())
	if len(e.sms.bodies()) != 1 {
		t.Fatalf("%d receipts sent", len(e.sms.bodies()))
	}
}

func TestSTKFailureLeavesInvoiceOpenAndAllowsRetry(t *testing.T) {
	e := newEnv(t)
	inv := e.invoice()
	att, _ := e.svc.InitiateSTK(ctx(), inv.Token, "0712345678")
	e.svc.HandleSTKCallback(mpesa.STKCallback{CheckoutRequestID: att.CheckoutRequestID, ResultCode: "1032", ResultDesc: "Request cancelled by user"})

	pv, _ := e.svc.PublicInvoice(inv.Token)
	if pv.Attempt.Status != domain.AttemptFailed || pv.Attempt.ResultDesc != "Request cancelled by user" || pv.Invoice.Status != domain.StatusOpen {
		t.Fatalf("%+v", pv)
	}
	// Give the next attempt a later timestamp so latest-attempt selection is
	// deterministic even though the store iterates attempts from a map.
	e.advance(time.Second)
	if _, err := e.svc.InitiateSTK(ctx(), inv.Token, "0712345678"); err != nil {
		t.Fatalf("customer must be able to try again: %v", err)
	}
	// 1037 is recorded as a timeout.
	att2, _ := e.svc.PublicInvoice(inv.Token)
	e.svc.HandleSTKCallback(mpesa.STKCallback{CheckoutRequestID: att2.Attempt.CheckoutRequestID, ResultCode: "1037"})
	pv, _ = e.svc.PublicInvoice(inv.Token)
	if pv.Attempt.Status != domain.AttemptTimeout {
		t.Fatalf("%+v", pv.Attempt)
	}
}

func TestInitiateSTKGuards(t *testing.T) {
	e := newEnv(t)
	inv := e.invoice()
	if _, err := e.svc.InitiateSTK(ctx(), "bad-token", "0712345678"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := e.svc.InitiateSTK(ctx(), inv.Token, "123"); !errors.Is(err, domain.ErrValidation) {
		t.Fatal(err)
	}

	a1, _ := e.svc.InitiateSTK(ctx(), inv.Token, "0712345678")
	a2, _ := e.svc.InitiateSTK(ctx(), inv.Token, "0712345678") // double click within 60s
	if a1.ID != a2.ID || len(e.payer.pushes) != 1 {
		t.Fatalf("double-click prompted the customer twice (%d pushes)", len(e.payer.pushes))
	}

	e.payer.pushErr = errors.New("safaricom down")
	e.advance(2 * time.Minute)
	if _, err := e.svc.InitiateSTK(ctx(), inv.Token, "0712345678"); err == nil {
		t.Fatal("push failure must surface")
	}
	pv, _ := e.svc.PublicInvoice(inv.Token)
	if pv.Attempt.Status != domain.AttemptFailed {
		t.Fatalf("failed push must be recorded as failed: %+v", pv.Attempt)
	}

	e.payer.pushErr = nil
	for i := 0; i < 6; i++ { // hammering the endpoint is rate limited per invoice
		e.advance(2 * time.Minute)
		_, err := e.svc.InitiateSTK(ctx(), inv.Token, "0712345678")
		if i >= 3 && !errors.Is(err, ErrTooManyAttempts) {
			t.Fatalf("attempt %d: want rate limit, got %v", i, err)
		}
	}

	e2 := newEnv(t)
	e2.svc.payer = nil
	inv2 := e2.invoice()
	if _, err := e2.svc.InitiateSTK(ctx(), inv2.Token, "0712345678"); !errors.Is(err, ErrMpesaDisabled) {
		t.Fatal(err)
	}
}

func TestUnknownCallbackIsIgnored(t *testing.T) {
	e := newEnv(t)
	e.invoice()
	if err := e.svc.HandleSTKCallback(cbSuccess("ws_CO_forged", "FAKE1", 1000000)); err != nil {
		t.Fatal(err)
	}
	if got := e.svc.Stats(); got.PaidThisMonth != 0 {
		t.Fatalf("a callback for a prompt we never sent must not create money: %+v", got)
	}
}

func TestLostCallbackIsRecoveredByReconciler(t *testing.T) {
	e := newEnv(t)
	inv := e.invoice()
	att, _ := e.svc.InitiateSTK(ctx(), inv.Token, "0712342222")

	e.advance(30 * time.Second)
	e.svc.ReconcileTick(ctx()) // too early to bother Safaricom
	if e.get(inv.ID).Status != domain.StatusOpen {
		t.Fatal("reconciled too early")
	}

	e.advance(2 * time.Minute)
	e.svc.ReconcileTick(ctx()) // Safaricom says "still processing": leave it alone
	if e.get(inv.ID).Status != domain.StatusOpen {
		t.Fatal("must wait while Safaricom reports processing")
	}

	e.payer.results[att.CheckoutRequestID] = mpesa.QueryResult{ResultCode: "0", ResultDesc: "ok"}
	e.svc.ReconcileTick(ctx()) // the callback never came, but the query reveals the payment
	got := e.get(inv.ID)
	if got.Status != domain.StatusPaid || got.PaidMinor != 1000000 {
		t.Fatalf("lost callback not recovered: %+v", got)
	}
	pays := e.svc.PaymentsFor(inv.ID)
	if len(pays) != 1 || !strings.HasPrefix(pays[0].Reference, "stkq:") {
		t.Fatalf("%+v", pays)
	}

	// The real callback finally shows up (late): it must NOT double count, and it upgrades the reference.
	e.svc.HandleSTKCallback(cbSuccess(att.CheckoutRequestID, "RCPLATE", 1000000))
	got = e.get(inv.ID)
	pays = e.svc.PaymentsFor(inv.ID)
	if got.PaidMinor != 1000000 || len(pays) != 1 || pays[0].Reference != "RCPLATE" {
		t.Fatalf("late callback: paid=%d payments=%+v", got.PaidMinor, pays)
	}
}

func TestReconcilerHandlesFailuresAndAbandonedPrompts(t *testing.T) {
	e := newEnv(t)
	inv := e.invoice()
	att, _ := e.svc.InitiateSTK(ctx(), inv.Token, "0700000000")
	e.payer.results[att.CheckoutRequestID] = mpesa.QueryResult{ResultCode: "1032", ResultDesc: "cancelled"}
	e.advance(2 * time.Minute)
	e.svc.ReconcileTick(ctx())
	pv, _ := e.svc.PublicInvoice(inv.Token)
	if pv.Attempt.Status != domain.AttemptFailed || pv.Invoice.Status != domain.StatusOpen {
		t.Fatalf("%+v", pv)
	}

	e.advance(2 * time.Minute)
	a2, _ := e.svc.InitiateSTK(ctx(), inv.Token, "0711111234")
	_ = a2 // never resolves
	e.advance(20 * time.Minute)
	e.svc.ReconcileTick(ctx())
	pv, _ = e.svc.PublicInvoice(inv.Token)
	if pv.Attempt.Status != domain.AttemptTimeout {
		t.Fatalf("abandoned prompt should time out: %+v", pv.Attempt)
	}

	// An attempt stuck in "initiating" (crash before Safaricom answered) is cleaned up too.
	_ = e.st.Update(func(tx *store.Tx) error {
		tx.PutAttempt(domain.Attempt{ID: "stuck", InvoiceID: inv.ID, Status: domain.AttemptInitiating, CreatedAt: e.clock.Add(-10 * time.Minute)})
		return nil
	})
	e.svc.ReconcileTick(ctx())
	_ = e.st.View(func(r store.Reader) error {
		if a, _ := r.Attempt("stuck"); a.Status != domain.AttemptFailed {
			t.Errorf("stuck attempt: %+v", a)
		}
		return nil
	})
}

// ---------- Paybill (C2B) ----------

func c2b(id, ref, amount string) mpesa.C2BConfirmation {
	return mpesa.C2BConfirmation{TransID: id, BillRefNumber: ref, TransAmount: mpesa.Flex(amount), MSISDN: "254700111222", TransTime: "20261205101500"}
}

func TestC2BMatchingVariantsAndIdempotency(t *testing.T) {
	e := newEnv(t)
	inv := e.invoice() // INV-0001
	for i, ref := range []string{"INV-0001", "inv0001", " inv 1 ", "1", "0001"} {
		if !e.svc.ValidateC2B(ref) {
			t.Errorf("ref %q should validate", ref)
		}
		if err := e.svc.HandleC2B(c2b(fmt.Sprintf("T%d", i), ref, "100")); err != nil {
			t.Fatal(err)
		}
	}
	if got := e.get(inv.ID); got.PaidMinor != 5*10000 || got.Status != domain.StatusPartial {
		t.Fatalf("%+v", got)
	}
	e.svc.HandleC2B(c2b("T0", "INV-0001", "100")) // Safaricom retries the same confirmation
	if got := e.get(inv.ID); got.PaidMinor != 50000 {
		t.Fatalf("retried confirmation double counted: %d", got.PaidMinor)
	}
	if e.svc.ValidateC2B("INV-0099") || e.svc.ValidateC2B("garbage") {
		t.Error("unknown accounts must be rejected at validation")
	}
	if err := e.svc.HandleC2B(c2b("TBAD", "INV-0001", "abc")); err == nil {
		t.Error("bad amount must error")
	}
}

func TestUnmatchedPaymentIsKeptAndCanBeAssigned(t *testing.T) {
	e := newEnv(t)
	inv := e.invoice()
	if err := e.svc.HandleC2B(c2b("TMIS", "INVO-0001", "10000")); err != nil { // typo'd account number
		t.Fatal(err)
	}
	un := e.svc.UnmatchedPayments()
	if len(un) != 1 || un[0].AmountMinor != 1000000 || e.svc.Stats().UnmatchedCount != 1 {
		t.Fatalf("money must not be dropped: %+v", un)
	}
	got, err := e.svc.AssignPayment(un[0].ID, inv.ID)
	if err != nil || got.Status != domain.StatusPaid {
		t.Fatalf("%+v %v", got, err)
	}
	if len(e.svc.UnmatchedPayments()) != 0 {
		t.Fatal("still unmatched after assignment")
	}
	if _, err := e.svc.AssignPayment(un[0].ID, inv.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("double assignment: %v", err)
	}
}

func TestOverpaymentAndPaymentOnVoidInvoice(t *testing.T) {
	e := newEnv(t)
	a := e.invoice()
	e.svc.HandleC2B(c2b("TOVER", "INV-0001", "12000")) // KES 12,000 against a KES 10,000 invoice
	got := e.get(a.ID)
	if got.Status != domain.StatusPaid || got.PaidMinor != 1200000 || got.BalanceMinor() != 0 {
		t.Fatalf("%+v", got)
	}

	b := e.invoice()
	e.svc.VoidInvoice(b.ID)
	e.svc.HandleC2B(c2b("TVOID", b.Number, "500"))
	got = e.get(b.ID)
	if got.Status != domain.StatusVoid || got.PaidMinor != 50000 {
		t.Fatalf("money for a void invoice is recorded but the invoice stays void: %+v", got)
	}
}

// ---------- durability ----------

func TestEverythingSurvivesARestartMidFlow(t *testing.T) {
	dir := t.TempDir()
	st, _ := store.Open(dir)
	mk := func(st *store.Store) *Service {
		s := New(st, Config{BusinessName: "Acme", BaseURL: "https://x", Loc: eat, ReminderOffsets: []int{0}, WebhookSecret: "s"},
			&fakePayer{results: map[string]mpesa.QueryResult{}}, map[string]notify.Sender{"sms": &recSender{}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		s.SetClock(func() time.Time { return time.Date(2026, 12, 1, 10, 0, 0, 0, eat) })
		return s
	}
	s1 := mk(st)
	inv, _, _ := s1.CreateInvoice(domain.CreateInput{Customer: domain.Customer{Name: "A", Phone: "0712345678"},
		Items: []domain.Item{{Description: "x", Quantity: 1, UnitPriceMinor: 500000}}, DueDate: "2026-12-10"}, "k")
	att, _ := s1.InitiateSTK(ctx(), inv.Token, "0712345678")
	st.Close() // "crash" after the prompt was sent but before the callback arrived

	st2, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	s2 := mk(st2)
	if err := s2.HandleSTKCallback(cbSuccess(att.CheckoutRequestID, "RCPX", 500000)); err != nil {
		t.Fatal(err)
	}
	if got, _ := s2.GetInvoice(inv.ID); got.Status != domain.StatusPaid {
		t.Fatalf("callback after restart must still be matched: %+v", got)
	}
}

func TestRecurringInvoicesGenerateOnceAndAdvance(t *testing.T) {
	e := newEnv(t)
	schedule, err := e.svc.CreateRecurring(RecurringInput{
		Customer:  domain.Customer{Name: "Jane Wanjiru", Phone: "0712345678"},
		Items:     []domain.Item{{Description: "Monthly support", Quantity: 1, UnitPriceMinor: 100000}},
		Frequency: "monthly", StartDate: "2026-12-01", DueInDays: 14,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.svc.RecurringTick()
	e.svc.RecurringTick()

	invoices := e.svc.ListInvoices(InvoiceFilter{})
	if len(invoices) != 1 {
		t.Fatalf("recurring schedule generated %d invoices, want exactly one", len(invoices))
	}
	if invoices[0].DueDate != "2026-12-15" {
		t.Fatalf("due date = %s, want 2026-12-15", invoices[0].DueDate)
	}
	schedules := e.svc.ListRecurring()
	if len(schedules) != 1 || schedules[0].ID != schedule.ID || schedules[0].NextIssueDate != "2027-01-01" {
		t.Fatalf("schedule did not advance: %+v", schedules)
	}
}

func TestCustomerDirectoryAndBusinessReport(t *testing.T) {
	e := newEnv(t)
	inv := e.invoice()
	if _, err := e.svc.RecordManualPayment(inv.ID, 250000, domain.MethodCash, "CASH-1"); err != nil {
		t.Fatal(err)
	}
	customers := e.svc.Customers("jane")
	if len(customers) != 1 || customers[0].InvoiceCount != 1 || customers[0].PaidMinor != 250000 {
		t.Fatalf("unexpected customer directory result: %+v", customers)
	}
	customer, invoices, err := e.svc.CustomerInvoices(customers[0].ID)
	if err != nil || customer.ID != customers[0].ID || len(invoices) != 1 {
		t.Fatalf("customer detail = %+v, %d invoices, err=%v", customer, len(invoices), err)
	}
	report := e.svc.Report()
	if report.OutstandingMinor != 750000 || report.CollectedAllTimeMinor != 250000 || report.ByPaymentMethod[domain.MethodCash] != 250000 {
		t.Fatalf("unexpected report totals: %+v", report)
	}
	if len(report.Monthly) != 12 || report.Monthly[11].Month != "2026-12" || report.Monthly[11].CollectedMinor != 250000 {
		t.Fatalf("unexpected monthly report: %+v", report.Monthly)
	}
}

func TestRecurringScheduleCanBePaused(t *testing.T) {
	e := newEnv(t)
	schedule, err := e.svc.CreateRecurring(RecurringInput{
		Customer:  domain.Customer{Name: "Jane Wanjiru", Phone: "0712345678"},
		Items:     []domain.Item{{Description: "Support", Quantity: 1, UnitPriceMinor: 10000}},
		Frequency: "weekly", StartDate: "2026-12-01", DueInDays: 7,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.SetRecurringActive(schedule.ID, false); err != nil {
		t.Fatal(err)
	}
	e.svc.RecurringTick()
	if got := len(e.svc.ListInvoices(InvoiceFilter{})); got != 0 {
		t.Fatalf("paused schedule generated %d invoices", got)
	}
}
