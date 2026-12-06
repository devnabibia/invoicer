// Package httpapi exposes the service over HTTP: the admin JSON API (API-key
// protected), the public customer pay page, the Safaricom webhooks and the dashboard.
package httpapi

import (
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/example/invoicer/internal/domain"
	"github.com/example/invoicer/internal/mpesa"
	"github.com/example/invoicer/internal/service"
)

//go:embed web
var webFS embed.FS

type Options struct {
	APIKey        string
	WebhookSecret string
	Paybill       string // shown on the pay page as an alternative to STK Push
}

type Server struct {
	svc     *service.Service
	opt     Options
	log     *slog.Logger
	payPage *template.Template
}

func New(svc *service.Service, opt Options, log *slog.Logger) *Server {
	return &Server{svc: svc, opt: opt, log: log,
		payPage: template.Must(template.ParseFS(webFS, "web/pay.html"))}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })

	mux.HandleFunc("GET /{$}", s.serveFile("web/dashboard.html"))

	// Customer-facing.
	mux.HandleFunc("GET /pay/{token}", s.payPageHandler)
	mux.HandleFunc("POST /pay/{token}/mpesa", s.payMpesa)
	mux.HandleFunc("GET /pay/{token}/status", s.payStatus)

	// Admin API.
	api := func(h http.HandlerFunc) http.HandlerFunc { return s.auth(h) }
	mux.HandleFunc("POST /api/invoices", api(s.createInvoice))
	mux.HandleFunc("GET /api/invoices", api(s.listInvoices))
	mux.HandleFunc("GET /api/invoices/{id}", api(s.getInvoice))
	mux.HandleFunc("GET /api/invoices/{id}/pdf", api(s.invoicePDF))
	mux.HandleFunc("POST /api/invoices/{id}/void", api(s.voidInvoice))
	mux.HandleFunc("POST /api/invoices/{id}/remind", api(s.remind))
	mux.HandleFunc("POST /api/invoices/{id}/payments", api(s.manualPayment))
	mux.HandleFunc("GET /api/notifications", api(s.listNotifications))
	mux.HandleFunc("POST /api/notifications/{id}/retry", api(s.retryNotification))
	mux.HandleFunc("GET /api/payments/unmatched", api(s.unmatched))
	mux.HandleFunc("POST /api/payments/{id}/assign", api(s.assign))
	mux.HandleFunc("GET /api/stats", api(s.stats))
	mux.HandleFunc("GET /api/reports", api(s.report))
	mux.HandleFunc("GET /api/customers", api(s.customers))
	mux.HandleFunc("GET /api/customers/{id}", api(s.customerDetail))
	mux.HandleFunc("GET /api/recurring", api(s.listRecurring))
	mux.HandleFunc("POST /api/recurring", api(s.createRecurring))
	mux.HandleFunc("PATCH /api/recurring/{id}", api(s.updateRecurring))

	// Safaricom -> us. The secret in the URL is what authenticates them.
	mux.HandleFunc("POST /hooks/stk/{secret}", s.webhook(s.stkCallback))
	mux.HandleFunc("POST /hooks/c2b/validation/{secret}", s.webhook(s.c2bValidation))
	mux.HandleFunc("POST /hooks/c2b/confirmation/{secret}", s.webhook(s.c2bConfirmation))

	return s.recoverer(s.logging(secure(mux)))
}

// ---------- middleware ----------

func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer") // the pay URL is a capability: never leak it via Referer
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(c int) { w.status = c; w.ResponseWriter.WriteHeader(c) }

// safePath hides secrets (pay tokens, webhook secrets) so they never reach the logs.
func safePath(p string) string {
	switch {
	case strings.HasPrefix(p, "/hooks/"):
		parts := strings.Split(p, "/")
		parts[len(parts)-1] = "***"
		return strings.Join(parts, "/")
	case strings.HasPrefix(p, "/pay/"):
		parts := strings.Split(p, "/")
		if len(parts) > 2 {
			parts[2] = "***"
		}
		return strings.Join(parts, "/")
	}
	return p
}

func (s *Server) logging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(sw, r)
		s.log.Info("http", "method", r.Method, "path", safePath(r.URL.Path), "status", sw.status, "ms", time.Since(start).Milliseconds())
	})
}

func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				s.log.Error("panic in handler", "panic", v, "path", safePath(r.URL.Path))
				writeJSON(w, 500, map[string]string{"error": "internal error"})
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if s.opt.APIKey == "" || subtle.ConstantTimeCompare([]byte(got), []byte(s.opt.APIKey)) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="invoicer"`)
			writeJSON(w, 401, map[string]string{"error": "missing or invalid API key"})
			return
		}
		next(w, r)
	}
}

func (s *Server) webhook(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.PathValue("secret")), []byte(s.opt.WebhookSecret)) != 1 {
			http.NotFound(w, r) // do not reveal that the endpoint exists
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		next(w, r)
	}
}

func (s *Server) serveFile(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, err := webFS.ReadFile(name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(b)
	}
}

// ---------- helpers ----------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, domain.ErrValidation):
		writeJSON(w, 400, map[string]string{"error": strings.TrimPrefix(err.Error(), "validation failed: ")})
	case errors.Is(err, service.ErrNotFound):
		writeJSON(w, 404, map[string]string{"error": "not found"})
	case errors.Is(err, service.ErrConflict), errors.Is(err, service.ErrNotPayable):
		writeJSON(w, 409, map[string]string{"error": err.Error()})
	case errors.Is(err, service.ErrTooManyAttempts):
		writeJSON(w, 429, map[string]string{"error": err.Error()})
	case errors.Is(err, service.ErrMpesaDisabled):
		writeJSON(w, 503, map[string]string{"error": err.Error()})
	default:
		s.log.Error("request failed", "path", safePath(r.URL.Path), "err", err)
		writeJSON(w, 500, map[string]string{"error": "internal error"})
	}
}

func decode(w http.ResponseWriter, r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields() // a typo like "due_dat" should be an error, not a silent default
	if err := dec.Decode(v); err != nil {
		return errors.Join(domain.ErrValidation, errors.New("malformed JSON body: "+err.Error()))
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.Join(domain.ErrValidation, errors.New("unexpected data after JSON body"))
	}
	return nil
}

type invoiceView struct {
	domain.Invoice
	BalanceMinor int64            `json:"balance_minor"`
	Overdue      bool             `json:"overdue"`
	DaysOverdue  int              `json:"days_overdue"`
	PayURL       string           `json:"pay_url"`
	Payments     []domain.Payment `json:"payments,omitempty"`
}

func (s *Server) view(inv domain.Invoice, withPayments bool) invoiceView {
	cfg := s.svc.Config()
	now := time.Now()
	v := invoiceView{Invoice: inv, BalanceMinor: inv.BalanceMinor(), Overdue: inv.Overdue(now, cfg.Loc), PayURL: s.svc.PayURL(inv)}
	if v.Overdue {
		v.DaysOverdue = domain.DaysOverdue(inv.DueDate, now, cfg.Loc)
	}
	if withPayments {
		v.Payments = s.svc.PaymentsFor(inv.ID)
	}
	return v
}

// ---------- admin API ----------

func (s *Server) createInvoice(w http.ResponseWriter, r *http.Request) {
	var in domain.CreateInput
	if err := decode(w, r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	inv, created, err := s.svc.CreateInvoice(in, strings.TrimSpace(r.Header.Get("Idempotency-Key")))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	code := 201
	if !created {
		code = 200
	}
	writeJSON(w, code, s.view(inv, false))
}

func (s *Server) listInvoices(w http.ResponseWriter, r *http.Request) {
	list := s.svc.ListInvoices(service.InvoiceFilter{Status: r.URL.Query().Get("status"), Query: r.URL.Query().Get("q")})
	out := make([]invoiceView, 0, len(list))
	for _, inv := range list {
		out = append(out, s.view(inv, false))
	}
	writeJSON(w, 200, out)
}

func (s *Server) getInvoice(w http.ResponseWriter, r *http.Request) {
	inv, err := s.svc.GetInvoice(r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, 200, s.view(inv, true))
}

func (s *Server) invoicePDF(w http.ResponseWriter, r *http.Request) {
	inv, err := s.svc.GetInvoice(r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	pdf := invoicePDF(inv, s.svc.PaymentsFor(inv.ID), s.svc.Config().BusinessName)
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", inv.Number+".pdf"))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pdf)
}

func (s *Server) voidInvoice(w http.ResponseWriter, r *http.Request) {
	inv, err := s.svc.VoidInvoice(r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, 200, s.view(inv, false))
}

func (s *Server) remind(w http.ResponseWriter, r *http.Request) {
	n, err := s.svc.RemindNow(r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]int{"queued": n})
}

func (s *Server) manualPayment(w http.ResponseWriter, r *http.Request) {
	var in struct {
		AmountMinor int64  `json:"amount_minor"`
		Method      string `json:"method"`
		Reference   string `json:"reference"`
	}
	if err := decode(w, r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	inv, err := s.svc.RecordManualPayment(r.PathValue("id"), in.AmountMinor, in.Method, in.Reference)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, 200, s.view(inv, true))
}

func (s *Server) listNotifications(w http.ResponseWriter, r *http.Request) {
	list := s.svc.ListNotifications(r.URL.Query().Get("status"))
	if len(list) > 200 {
		list = list[:200]
	}
	writeJSON(w, 200, list)
}

func (s *Server) retryNotification(w http.ResponseWriter, r *http.Request) {
	n, err := s.svc.RetryNotification(r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, 200, n)
}

func (s *Server) unmatched(w http.ResponseWriter, r *http.Request) {
	list := s.svc.UnmatchedPayments()
	if list == nil {
		list = []domain.Payment{}
	}
	writeJSON(w, 200, list)
}

func (s *Server) assign(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Invoice string `json:"invoice"` // invoice id or number
	}
	if err := decode(w, r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	id := in.Invoice
	for _, inv := range s.svc.ListInvoices(service.InvoiceFilter{}) { // accept either the id or the INV- number
		if inv.Number == strings.ToUpper(strings.TrimSpace(in.Invoice)) {
			id = inv.ID
		}
	}
	inv, err := s.svc.AssignPayment(r.PathValue("id"), id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, 200, s.view(inv, true))
}

func (s *Server) stats(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, s.svc.Stats()) }

func (s *Server) report(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.svc.Report())
}

func (s *Server) customers(w http.ResponseWriter, r *http.Request) {
	list := s.svc.Customers(r.URL.Query().Get("q"))
	if list == nil {
		list = []service.CustomerSummary{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) customerDetail(w http.ResponseWriter, r *http.Request) {
	customer, invoices, err := s.svc.CustomerInvoices(r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	views := make([]invoiceView, 0, len(invoices))
	for _, inv := range invoices {
		views = append(views, s.view(inv, false))
	}
	writeJSON(w, http.StatusOK, map[string]any{"customer": customer, "invoices": views})
}

func (s *Server) listRecurring(w http.ResponseWriter, r *http.Request) {
	list := s.svc.ListRecurring()
	if list == nil {
		list = []domain.RecurringInvoice{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) createRecurring(w http.ResponseWriter, r *http.Request) {
	var in service.RecurringInput
	if err := decode(w, r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	v, err := s.svc.CreateRecurring(in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, v)
}

func (s *Server) updateRecurring(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Active *bool `json:"active"`
	}
	if err := decode(w, r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	if in.Active == nil {
		s.fail(w, r, errors.Join(domain.ErrValidation, errors.New("active is required")))
		return
	}
	v, err := s.svc.SetRecurringActive(r.PathValue("id"), *in.Active)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// ---------- customer pay page ----------

type payData struct {
	Business     string
	Token        string
	Number       string
	CustomerName string
	Status       string
	Items        []payItem
	Total        string
	Paid         string
	Balance      string
	DueDate      string
	Overdue      bool
	Payable      bool
	Notes        string
	Phone        string
	MpesaOn      bool
	Paybill      string
}

type payItem struct{ Description, Qty, Amount string }

func (s *Server) payPageHandler(w http.ResponseWriter, r *http.Request) {
	pv, err := s.svc.PublicInvoice(r.PathValue("token"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	cfg := s.svc.Config()
	inv := pv.Invoice
	d := payData{
		Business: cfg.BusinessName, Token: inv.Token, Number: inv.Number, CustomerName: inv.Customer.Name,
		Status: string(inv.Status), Total: domain.FormatMoney(inv.TotalMinor, inv.Currency),
		Paid: domain.FormatMoney(inv.PaidMinor, inv.Currency), Balance: domain.FormatMoney(inv.BalanceMinor(), inv.Currency),
		DueDate: inv.DueDate, Overdue: inv.Overdue(time.Now(), cfg.Loc), Payable: inv.Payable(), Notes: inv.Notes,
		Phone: inv.Customer.Phone, MpesaOn: inv.Currency == "KES" && s.svc.MpesaEnabled(), Paybill: s.opt.Paybill,
	}
	for _, it := range inv.Items {
		d.Items = append(d.Items, payItem{it.Description, itoa(it.Quantity), domain.FormatMoney(it.Quantity*it.UnitPriceMinor, inv.Currency)})
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := s.payPage.Execute(w, d); err != nil {
		s.log.Error("render pay page", "err", err)
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func (s *Server) payMpesa(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Phone string `json:"phone"`
	}
	if err := decode(w, r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	att, err := s.svc.InitiateSTK(r.Context(), r.PathValue("token"), in.Phone)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, 202, map[string]string{"status": string(att.Status)})
}

func (s *Server) payStatus(w http.ResponseWriter, r *http.Request) {
	pv, err := s.svc.PublicInvoice(r.PathValue("token"))
	if err != nil {
		writeJSON(w, 404, map[string]string{"error": "not found"})
		return
	}
	out := map[string]any{"status": pv.Invoice.Status, "balance": domain.FormatMoney(pv.Invoice.BalanceMinor(), pv.Invoice.Currency)}
	if a := pv.Attempt; a != nil {
		out["attempt"] = map[string]string{"status": string(a.Status), "message": a.ResultDesc}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, out)
}

// ---------- Safaricom webhooks ----------

var accepted = map[string]any{"ResultCode": 0, "ResultDesc": "Accepted"}

const maxWebhookBody = 1 << 20

func readBody(r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBody+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxWebhookBody {
		return nil, errors.New("webhook body exceeds 1 MiB")
	}
	return body, nil
}

func (s *Server) stkCallback(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(r)
	if err != nil {
		http.Error(w, "bad request", 400)
		return
	}
	cb, err := mpesa.ParseSTKCallback(body)
	if err != nil {
		s.log.Warn("rejecting malformed STK callback", "err", err)
		http.Error(w, "bad request", 400)
		return
	}
	if err := s.svc.HandleSTKCallback(cb); err != nil {
		s.log.Error("STK callback processing failed", "checkout_id", cb.CheckoutRequestID, "err", err)
		http.Error(w, "internal error", 500) // non-2xx so Safaricom can retry; the reconciler is the backstop
		return
	}
	writeJSON(w, 200, accepted)
}

func (s *Server) c2bValidation(w http.ResponseWriter, r *http.Request) {
	body, _ := readBody(r)
	c, err := mpesa.ParseC2B(body)
	if err != nil || !s.svc.ValidateC2B(c.BillRefNumber) {
		writeJSON(w, 200, map[string]any{"ResultCode": "C2B00012", "ResultDesc": "Rejected"}) // C2B00012 = invalid account number
		return
	}
	writeJSON(w, 200, map[string]any{"ResultCode": "0", "ResultDesc": "Accepted"})
}

func (s *Server) c2bConfirmation(w http.ResponseWriter, r *http.Request) {
	body, _ := readBody(r)
	c, err := mpesa.ParseC2B(body)
	if err != nil {
		s.log.Warn("rejecting malformed C2B confirmation", "err", err)
		http.Error(w, "bad request", 400)
		return
	}
	if err := s.svc.HandleC2B(c); err != nil {
		s.log.Error("C2B processing failed", "trans_id", c.TransID, "err", err)
		http.Error(w, "internal error", 500)
		return
	}
	writeJSON(w, 200, accepted)
}
