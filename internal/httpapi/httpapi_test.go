package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/example/invoicer/internal/mpesa"
	"github.com/example/invoicer/internal/notify"
	"github.com/example/invoicer/internal/service"
	"github.com/example/invoicer/internal/store"
)

const (
	apiKey = "test-api-key"
	secret = "hook-secret-xyz"
)

var eat = time.FixedZone("EAT", 3*3600)

type rec struct {
	mu   sync.Mutex
	msgs []notify.Message
}

func (r *rec) Send(_ context.Context, m notify.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, m)
	return nil
}

func (r *rec) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, m := range r.msgs {
		out = append(out, m.Body)
	}
	return out
}

type app struct {
	t    *testing.T
	url  string
	svc  *service.Service
	sim  *mpesa.Simulator
	sms  *rec
	logs *bytes.Buffer
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func newApp(t *testing.T) (*app, *syncBuf) {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	sim := mpesa.NewSimulator(20 * time.Millisecond)
	simSrv := httptest.NewServer(sim.Handler())
	t.Cleanup(simSrv.Close)
	payer := mpesa.NewClient(mpesa.Config{BaseURL: simSrv.URL, ConsumerKey: "k", ConsumerSecret: "s", Shortcode: "174379", Passkey: "p"})

	var handler http.Handler
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.ServeHTTP(w, r) }))
	t.Cleanup(ts.Close)

	logs := &syncBuf{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	a := &app{t: t, url: ts.URL, sim: sim, sms: &rec{}}
	a.svc = service.New(st, service.Config{
		BusinessName: "Acme", BaseURL: ts.URL, Loc: eat, ReminderOffsets: []int{-3, 0, 3}, WebhookSecret: secret,
		ReconcileAfter: 100 * time.Millisecond,
		// Disable quiet hours in HTTP tests so notification delivery is independent
		// of wall-clock time. Quiet-hour behavior has dedicated tests.
		QuietStart: 24, QuietEnd: 0,
	}, payer, map[string]notify.Sender{"sms": a.sms, "email": &rec{}}, log)
	handler = New(a.svc, Options{APIKey: apiKey, WebhookSecret: secret, Paybill: "174379"}, log).Handler()
	return a, logs
}

func (a *app) do(method, path string, body any, headers ...string) (int, map[string]any, string) {
	a.t.Helper()
	var rdr io.Reader
	if s, ok := body.(string); ok {
		rdr = strings.NewReader(s)
	} else if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, a.url+path, rdr)
	if strings.HasPrefix(path, "/api/") {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m, string(raw)
}

func (a *app) createInvoice(phone string, mutate ...func(map[string]any)) map[string]any {
	a.t.Helper()
	body := map[string]any{
		"customer": map[string]any{"name": "Jane Wanjiru", "phone": phone, "email": "jane@example.com"},
		"items":    []map[string]any{{"description": "Website", "quantity": 1, "unit_price_minor": 1000000}},
		"due_date": time.Now().In(eat).AddDate(0, 0, 10).Format("2006-01-02"),
	}
	for _, m := range mutate {
		m(body)
	}
	code, out, raw := a.do("POST", "/api/invoices", body)
	if code != 201 {
		a.t.Fatalf("create invoice: %d %s", code, raw)
	}
	return out
}

func (a *app) invoiceStatus(id string) string {
	_, out, _ := a.do("GET", "/api/invoices/"+id, nil)
	return fmt.Sprint(out["status"])
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func token(inv map[string]any) string { return fmt.Sprint(inv["token"]) }

// ---------- tests ----------

func TestInvoicePDFDownloadRequiresAPIKey(t *testing.T) {
	a, _ := newApp(t)
	inv := a.createInvoice("0712345678")
	id := fmt.Sprint(inv["id"])

	unauth, err := http.Get(a.url + "/api/invoices/" + id + "/pdf")
	if err != nil {
		t.Fatal(err)
	}
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated PDF request: %d", unauth.StatusCode)
	}
	unauth.Body.Close()

	req, _ := http.NewRequest(http.MethodGet, a.url+"/api/invoices/"+id+"/pdf", nil)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/pdf" {
		t.Fatalf("unexpected PDF response: %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if !bytes.HasPrefix(body, []byte("%PDF-1.4")) || !bytes.Contains(body, []byte("INV-0001")) || !bytes.Contains(body, []byte("BALANCE DUE")) {
		t.Fatalf("PDF output is missing expected invoice content")
	}
}

func TestAPIRequiresKey(t *testing.T) {
	a, _ := newApp(t)
	for _, tc := range []struct{ name, auth string }{{"none", ""}, {"wrong", "Bearer nope"}, {"basic", "Basic abc"}} {
		req, _ := http.NewRequest("GET", a.url+"/api/invoices", nil)
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		resp, _ := http.DefaultClient.Do(req)
		if resp.StatusCode != 401 {
			t.Errorf("%s: want 401, got %d", tc.name, resp.StatusCode)
		}
		resp.Body.Close()
	}
	if code, _, _ := a.do("GET", "/api/invoices", nil); code != 200 {
		t.Fatalf("valid key rejected: %d", code)
	}
	if code, _, _ := a.do("GET", "/healthz", nil); code != 200 {
		t.Fatal("healthz must be public")
	}
}

func TestFullSTKPaymentFlowOverHTTP(t *testing.T) {
	a, _ := newApp(t)
	inv := a.createInvoice("0712345678")
	if inv["number"] != "INV-0001" || inv["balance_minor"].(float64) != 1000000 || !strings.HasSuffix(fmt.Sprint(inv["pay_url"]), "/pay/"+token(inv)) {
		t.Fatalf("%+v", inv)
	}

	// The customer opens the pay link.
	code, _, page := a.do("GET", "/pay/"+token(inv), nil)
	for _, want := range []string{"Invoice INV-0001", "KES 10,000", "Website", "Pay KES 10,000 with M-Pesa", "Paybill <b>174379</b>"} {
		if code != 200 || !strings.Contains(page, want) {
			t.Fatalf("pay page (%d) missing %q", code, want)
		}
	}

	// Taps "Pay with M-Pesa"; the simulated customer approves; Safaricom calls our webhook.
	if code, _, raw := a.do("POST", "/pay/"+token(inv)+"/mpesa", map[string]string{"phone": "0712 345 678"}); code != 202 {
		t.Fatalf("%d %s", code, raw)
	}
	waitFor(t, "invoice to be paid", func() bool { return a.invoiceStatus(fmt.Sprint(inv["id"])) == "paid" })

	_, got, _ := a.do("GET", "/api/invoices/"+fmt.Sprint(inv["id"]), nil)
	pays := got["payments"].([]any)
	if len(pays) != 1 || !strings.HasPrefix(pays[0].(map[string]any)["reference"].(string), "SIM") || got["balance_minor"].(float64) != 0 {
		t.Fatalf("%+v", got)
	}
	_, status, _ := a.do("GET", "/pay/"+token(inv)+"/status", nil)
	if status["status"] != "paid" {
		t.Fatalf("%+v", status)
	}
	a.svc.DispatchTick(context.Background())
	if b := a.sms.all(); len(b) != 1 || !strings.Contains(b[0], "paid in full") {
		t.Fatalf("receipt SMS: %v", b)
	}
	_, stats, _ := a.do("GET", "/api/stats", nil)
	if stats["paid_this_month_minor"].(float64) != 1000000 || stats["outstanding_minor"].(float64) != 0 {
		t.Fatalf("%+v", stats)
	}
	// Paid invoice: no more payment attempts.
	if code, _, _ := a.do("POST", "/pay/"+token(inv)+"/mpesa", map[string]string{"phone": "0712345678"}); code != 409 {
		t.Fatalf("paying twice must be refused, got %d", code)
	}
	a.sim.Wait()
}

func TestSimulatedCustomerReactions(t *testing.T) {
	a, _ := newApp(t)
	cases := []struct{ phone, wantMsg string }{
		{"0700000000", "cancelled by user"}, {"0711111111", "insufficient"}, {"0733333333", "cannot be reached"},
	}
	for _, c := range cases {
		inv := a.createInvoice("0712345678")
		if code, _, raw := a.do("POST", "/pay/"+token(inv)+"/mpesa", map[string]string{"phone": c.phone}); code != 202 {
			t.Fatalf("%s: %d %s", c.phone, code, raw)
		}
		waitFor(t, "failed attempt for "+c.phone, func() bool {
			_, st, _ := a.do("GET", "/pay/"+token(inv)+"/status", nil)
			at, _ := st["attempt"].(map[string]any)
			return at != nil && at["status"] != "pending"
		})
		_, st, _ := a.do("GET", "/pay/"+token(inv)+"/status", nil)
		msg := strings.ToLower(fmt.Sprint(st["attempt"].(map[string]any)["message"]))
		if !strings.Contains(msg, c.wantMsg) || st["status"] != "open" {
			t.Errorf("%s: %+v", c.phone, st)
		}
	}
	a.sim.Wait()
}

func TestLostCallbackRecoveredViaReconciler(t *testing.T) {
	a, _ := newApp(t)
	inv := a.createInvoice("0712342222") // phone ending 2222: paid, but Safaricom's callback is "lost"
	if code, _, raw := a.do("POST", "/pay/"+token(inv)+"/mpesa", map[string]string{"phone": "0712342222"}); code != 202 {
		t.Fatalf("%d %s", code, raw)
	}
	a.sim.Wait()
	time.Sleep(150 * time.Millisecond)
	if a.invoiceStatus(fmt.Sprint(inv["id"])) != "open" {
		t.Fatal("no callback was delivered, so the invoice should still look unpaid")
	}
	a.svc.ReconcileTick(context.Background())
	if got := a.invoiceStatus(fmt.Sprint(inv["id"])); got != "paid" {
		t.Fatalf("reconciler must recover the payment, status=%s", got)
	}
}

func TestWebhookSecurity(t *testing.T) {
	a, _ := newApp(t)
	body := `{"Body":{"stkCallback":{"MerchantRequestID":"m","CheckoutRequestID":"ws_CO_forged","ResultCode":0,"ResultDesc":"ok","CallbackMetadata":{"Item":[{"Name":"Amount","Value":10000},{"Name":"MpesaReceiptNumber","Value":"FORGED1"}]}}}}`
	for _, path := range []string{"/hooks/stk/wrong", "/hooks/c2b/confirmation/wrong", "/hooks/c2b/validation/"} {
		if code, _, _ := a.do("POST", path, body); code != 404 {
			t.Errorf("%s: want 404 (endpoint must not reveal itself), got %d", path, code)
		}
	}
	if code, _, _ := a.do("POST", "/hooks/stk/"+secret, "not json"); code != 400 {
		t.Errorf("malformed body: %d", code)
	}
	// Correct secret but a prompt we never sent: acknowledged, ignored, no money created.
	if code, out, _ := a.do("POST", "/hooks/stk/"+secret, body); code != 200 || out["ResultDesc"] != "Accepted" {
		t.Errorf("%d %+v", code, out)
	}
	_, stats, _ := a.do("GET", "/api/stats", nil)
	if stats["paid_this_month_minor"].(float64) != 0 {
		t.Fatalf("forged callback created money: %+v", stats)
	}
	if code, _, _ := a.do("POST", "/hooks/stk/"+secret, strings.Repeat("x", 100<<10)); code != 400 && code != 413 {
		t.Errorf("oversized body: %d", code)
	}
	if code, _, _ := a.do("POST", "/hooks/stk/"+secret, strings.Repeat("x", (1<<20)+1)); code != 400 && code != 413 {
		t.Errorf("webhook body above 1 MiB must be rejected: %d", code)
	}
}

func TestPaybillFlowAndUnmatchedPayments(t *testing.T) {
	a, _ := newApp(t)
	inv := a.createInvoice("0712345678") // INV-0001

	validate := func(ref string) any {
		_, out, _ := a.do("POST", "/hooks/c2b/validation/"+secret, map[string]string{"TransID": "V1", "BillRefNumber": ref})
		return out["ResultCode"]
	}
	if validate("INV-0001") != "0" || validate("inv 1") != "0" || validate("INV-0042") != "C2B00012" {
		t.Fatal("C2B validation must accept real accounts and reject unknown ones")
	}

	confirm := func(id, ref, amount string) int {
		code, _, _ := a.do("POST", "/hooks/c2b/confirmation/"+secret, map[string]string{
			"TransID": id, "BillRefNumber": ref, "TransAmount": amount, "MSISDN": "254700111222", "TransTime": "20261205101500"})
		return code
	}
	if confirm("RK1", "INV-0001", "4000") != 200 || confirm("RK1", "INV-0001", "4000") != 200 { // delivered twice
		t.Fatal("confirmation failed")
	}
	_, got, _ := a.do("GET", "/api/invoices/"+fmt.Sprint(inv["id"]), nil)
	if got["status"] != "partially_paid" || got["paid_minor"].(float64) != 400000 {
		t.Fatalf("duplicate confirmation must count once: %+v", got)
	}

	if confirm("RK2", "INVOICE9", "6000") != 200 { // customer mistyped the account number
		t.Fatal("unmatched payments must still be acknowledged")
	}
	code, _, raw := a.do("GET", "/api/payments/unmatched", nil)
	var un []map[string]any
	_ = json.Unmarshal([]byte(raw), &un)
	if code != 200 || len(un) != 1 || un[0]["amount_minor"].(float64) != 600000 {
		t.Fatalf("%s", raw)
	}
	code, got, raw = a.do("POST", "/api/payments/"+fmt.Sprint(un[0]["id"])+"/assign", map[string]string{"invoice": "inv-0001"})
	if code != 200 || got["status"] != "paid" {
		t.Fatalf("%d %s", code, raw)
	}
}

func TestInvoiceAPIValidationIdempotencyAndFilters(t *testing.T) {
	a, _ := newApp(t)
	body := map[string]any{
		"customer": map[string]any{"name": "Otieno", "phone": "0722000111"},
		"items":    []map[string]any{{"description": "Fish supply", "quantity": 3, "unit_price_minor": 250000}},
		"due_date": "2026-12-31",
	}
	c1, first, _ := a.do("POST", "/api/invoices", body, "Idempotency-Key", "abc-123")
	c2, second, _ := a.do("POST", "/api/invoices", body, "Idempotency-Key", "abc-123")
	if c1 != 201 || c2 != 200 || first["id"] != second["id"] {
		t.Fatalf("retry must return the original: %d %d", c1, c2)
	}
	if first["total_minor"].(float64) != 750000 {
		t.Fatalf("%+v", first)
	}
	_, list, raw := a.do("GET", "/api/invoices?q=otieno", nil)
	_ = list
	if !strings.Contains(raw, "INV-0001") || strings.Count(raw, `"number"`) != 1 {
		t.Fatalf("exactly one invoice expected: %s", raw)
	}

	bad := map[string]string{
		"unknown field": `{"customer":{"name":"A","phone":"0712345678"},"items":[{"description":"x","quantity":1,"unit_price_minor":100}],"due_dat":"2026-12-31"}`,
		"no contact":    `{"customer":{"name":"A"},"items":[{"description":"x","quantity":1,"unit_price_minor":100}],"due_date":"2026-12-31"}`,
		"cents in KES":  `{"customer":{"name":"A","phone":"0712345678"},"items":[{"description":"x","quantity":1,"unit_price_minor":150}],"due_date":"2026-12-31"}`,
		"broken json":   `{"customer":`,
		"trailing data": `{"customer":{"name":"A","phone":"0712345678"},"items":[{"description":"x","quantity":1,"unit_price_minor":100}],"due_date":"2026-12-31"} {}`,
	}
	for name, b := range bad {
		if code, out, _ := a.do("POST", "/api/invoices", b); code != 400 || out["error"] == nil {
			t.Errorf("%s: want 400 with an error message, got %d %+v", name, code, out)
		}
	}
	if code, _, _ := a.do("GET", "/api/invoices/doesnotexist", nil); code != 404 {
		t.Error("unknown invoice should be 404")
	}
}

func TestManualPaymentVoidAndRemindOverHTTP(t *testing.T) {
	a, _ := newApp(t)
	inv := a.createInvoice("0712345678")
	id := fmt.Sprint(inv["id"])

	if code, out, _ := a.do("POST", "/api/invoices/"+id+"/remind", nil); code != 200 || out["queued"].(float64) != 2 {
		t.Fatalf("%d %+v", code, out)
	}
	a.svc.DispatchTick(context.Background())
	if b := a.sms.all(); len(b) != 1 || !strings.Contains(b[0], "/pay/"+token(inv)) {
		t.Fatalf("%v", b)
	}

	code, got, _ := a.do("POST", "/api/invoices/"+id+"/payments", map[string]any{"amount_minor": 300000, "method": "cash"})
	if code != 200 || got["status"] != "partially_paid" {
		t.Fatalf("%d %+v", code, got)
	}
	if code, out, _ := a.do("POST", "/api/invoices/"+id+"/payments", map[string]any{"amount_minor": 700001, "method": "cash"}); code != 409 || out["error"] == nil {
		t.Fatalf("manual overpayment must be rejected: %d %+v", code, out)
	}
	if code, _, _ := a.do("POST", "/api/invoices/"+id+"/payments", map[string]any{"amount_minor": 100, "method": "mpesa_stk"}); code != 400 {
		t.Fatalf("clients must not fake M-Pesa payments: %d", code)
	}
	if code, _, _ := a.do("POST", "/api/invoices/"+id+"/void", nil); code != 409 {
		t.Fatalf("invoice with payments cannot be voided: %d", code)
	}

	other := a.createInvoice("0712345678")
	if code, got, _ := a.do("POST", "/api/invoices/"+fmt.Sprint(other["id"])+"/void", nil); code != 200 || got["status"] != "void" {
		t.Fatalf("%d %+v", code, got)
	}
	if code, _, _ := a.do("POST", "/pay/"+token(other)+"/mpesa", map[string]string{"phone": "0712345678"}); code != 409 {
		t.Fatalf("void invoice must not be payable: %d", code)
	}
	if code, _, _ := a.do("POST", "/api/invoices/"+fmt.Sprint(other["id"])+"/remind", nil); code != 409 {
		t.Fatalf("no reminders for void invoices: %d", code)
	}
	if code, out, _ := a.do("POST", "/api/invoices/"+fmt.Sprint(other["id"])+"/payments", map[string]any{"amount_minor": 100, "method": "cash"}); code != 409 || out["error"] == nil {
		t.Fatalf("manual payment on void invoice must be rejected: %d %+v", code, out)
	}
}

func TestPayPageEscapesCustomerInput(t *testing.T) {
	a, _ := newApp(t)
	inv := a.createInvoice("0712345678", func(b map[string]any) {
		b["customer"] = map[string]any{"name": `<script>alert("x")</script>`, "phone": "0712345678"}
		b["notes"] = `"><img src=x onerror=alert(1)>`
	})
	_, _, page := a.do("GET", "/pay/"+token(inv), nil)
	if strings.Contains(page, "<script>alert") || strings.Contains(page, "<img src=x") {
		t.Fatalf("pay page rendered attacker-controlled HTML unescaped")
	}
	if !strings.Contains(page, "&lt;script&gt;") {
		t.Fatal("expected the name to be shown escaped")
	}
	if code, _, _ := a.do("GET", "/pay/not-a-real-token", nil); code != 404 {
		t.Fatal("unknown token should 404")
	}
}

func TestSecurityHeadersAndLogsDoNotLeakSecrets(t *testing.T) {
	a, logs := newApp(t)
	inv := a.createInvoice("0712345678")
	a.do("GET", "/pay/"+token(inv), nil)
	a.do("GET", "/pay/"+token(inv)+"/status", nil)
	a.do("POST", "/hooks/stk/"+secret, "{}")

	resp, err := http.Get(a.url + "/pay/" + token(inv))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Referrer-Policy") != "no-referrer" || resp.Header.Get("X-Frame-Options") != "DENY" ||
		!strings.Contains(resp.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatalf("missing security headers: %v", resp.Header)
	}
	out := logs.String()
	if strings.Contains(out, token(inv)) || strings.Contains(out, secret) || strings.Contains(out, apiKey) {
		t.Fatalf("a secret leaked into the logs:\n%s", out)
	}
	if !strings.Contains(out, "/pay/***") || !strings.Contains(out, "/hooks/stk/***") {
		t.Fatalf("requests should still be logged, with secrets masked:\n%s", out)
	}
}

func TestDashboardIsServed(t *testing.T) {
	a, _ := newApp(t)
	code, _, page := a.do("GET", "/", nil)
	if code != 200 || !strings.Contains(page, "Invoicer") || !strings.Contains(page, "/api/invoices") {
		t.Fatalf("%d", code)
	}
}

func TestCustomerRecurringAndReportEndpoints(t *testing.T) {
	a, _ := newApp(t)
	a.createInvoice("0712345678")

	code, _, raw := a.do(http.MethodGet, "/api/customers?q=jane", nil)
	if code != http.StatusOK {
		t.Fatalf("customers endpoint: %d %s", code, raw)
	}
	var customers []service.CustomerSummary
	if err := json.Unmarshal([]byte(raw), &customers); err != nil || len(customers) != 1 {
		t.Fatalf("customer directory response: %s err=%v", raw, err)
	}
	code, _, raw = a.do(http.MethodGet, "/api/customers/"+customers[0].ID, nil)
	if code != http.StatusOK || !strings.Contains(raw, "INV-0001") {
		t.Fatalf("customer detail endpoint: %d %s", code, raw)
	}

	start := time.Now().In(eat).AddDate(0, 0, 2).Format("2006-01-02")
	code, schedule, raw := a.do(http.MethodPost, "/api/recurring", map[string]any{
		"customer":  map[string]any{"name": "Jane Wanjiru", "phone": "0712345678"},
		"items":     []map[string]any{{"description": "Monthly support", "quantity": 1, "unit_price_minor": 100000}},
		"frequency": "monthly", "start_date": start, "due_in_days": 14,
	})
	if code != http.StatusCreated {
		t.Fatalf("create recurring schedule: %d %s", code, raw)
	}
	id := fmt.Sprint(schedule["id"])
	code, updated, raw := a.do(http.MethodPatch, "/api/recurring/"+id, map[string]any{"active": false})
	if code != http.StatusOK || updated["active"] != false {
		t.Fatalf("pause recurring schedule: %d %s", code, raw)
	}

	code, report, raw := a.do(http.MethodGet, "/api/reports", nil)
	if code != http.StatusOK {
		t.Fatalf("business report endpoint: %d %s", code, raw)
	}
	months, ok := report["monthly"].([]any)
	if !ok || len(months) != 12 {
		t.Fatalf("report should contain 12 months: %s", raw)
	}
}
