// Package service holds the business logic: invoice lifecycle, payment
// handling and the three background workers (scheduler, dispatcher, reconciler).
package service

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/example/invoicer/internal/domain"
	"github.com/example/invoicer/internal/mpesa"
	"github.com/example/invoicer/internal/notify"
	"github.com/example/invoicer/internal/store"
)

var (
	ErrNotFound        = errors.New("not found")
	ErrNotPayable      = errors.New("invoice is not payable (already paid or void)")
	ErrConflict        = errors.New("conflict")
	ErrMpesaDisabled   = errors.New("M-Pesa payments are not enabled")
	ErrTooManyAttempts = errors.New("too many payment attempts for this invoice, try again later")
)

type Config struct {
	BusinessName        string
	BaseURL             string // public URL used in links and webhook callbacks, no trailing slash
	Currency            string
	Loc                 *time.Location
	ReminderOffsets     []int // days relative to the due date, e.g. -3,0,3,7
	ReminderHour        int   // local hour at which reminders go out
	QuietStart          int   // no SMS between QuietStart:00 and QuietEnd:00 local time
	QuietEnd            int
	MaxDeliveryAttempts int
	WebhookSecret       string
	ReconcileAfter      time.Duration // ask Safaricom about a prompt this long after it was sent
	AttemptTimeout      time.Duration // give up on a prompt that never resolves
}

func (c *Config) setDefaults() {
	if c.Currency == "" {
		c.Currency = "KES"
	}
	if c.Loc == nil {
		c.Loc = time.FixedZone("EAT", 3*3600)
	}
	if c.ReminderHour == 0 {
		c.ReminderHour = 9
	}
	if c.QuietStart == 0 && c.QuietEnd == 0 {
		c.QuietStart, c.QuietEnd = 21, 7
	}
	if c.MaxDeliveryAttempts == 0 {
		c.MaxDeliveryAttempts = 5
	}
	if c.ReconcileAfter == 0 {
		c.ReconcileAfter = 90 * time.Second
	}
	if c.AttemptTimeout == 0 {
		c.AttemptTimeout = 15 * time.Minute
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
}

// Payer is the slice of the M-Pesa client the service needs (an interface so tests can fake it).
type Payer interface {
	STKPush(ctx context.Context, r mpesa.STKRequest) (mpesa.STKResponse, error)
	STKQuery(ctx context.Context, checkoutID string) (mpesa.QueryResult, error)
}

type Service struct {
	st      *store.Store
	cfg     Config
	payer   Payer
	senders map[string]notify.Sender
	now     func() time.Time
	log     *slog.Logger
}

// New builds a service. payer may be nil (M-Pesa disabled). senders is keyed by "sms" / "email".
func New(st *store.Store, cfg Config, payer Payer, senders map[string]notify.Sender, log *slog.Logger) *Service {
	cfg.setDefaults()
	if log == nil {
		log = slog.Default()
	}
	return &Service{st: st, cfg: cfg, payer: payer, senders: senders, now: time.Now, log: log}
}

// SetClock replaces the time source (tests).
func (s *Service) SetClock(f func() time.Time) { s.now = f }

func (s *Service) Config() Config { return s.cfg }

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func newToken() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (s *Service) PayURL(inv domain.Invoice) string { return s.cfg.BaseURL + "/pay/" + inv.Token }

// ---------- invoices ----------

// CreateInvoice stores the invoice and its reminder schedule in one transaction.
// With a non-empty idemKey a retried request returns the original invoice (created=false).
func (s *Service) CreateInvoice(in domain.CreateInput, idemKey string) (inv domain.Invoice, created bool, err error) {
	total, err := in.Normalize(s.cfg.Currency, s.cfg.Loc)
	if err != nil {
		return domain.Invoice{}, false, err
	}
	err = s.st.Update(func(tx *store.Tx) error {
		if existing, ok := tx.InvoiceByIdempotencyKey(idemKey); ok {
			inv = existing
			return nil
		}
		now := s.now()
		inv = domain.Invoice{
			ID: newID(), Number: tx.NextInvoiceNumber(), Token: newToken(),
			Customer: in.Customer, Items: in.Items, Currency: in.Currency,
			TotalMinor: total, Status: domain.StatusOpen,
			IssueDate: now.In(s.cfg.Loc).Format(domain.DateLayout), DueDate: in.DueDate,
			Notes: in.Notes, IdempotencyKey: idemKey, CreatedAt: now,
		}
		tx.PutInvoice(inv)
		plan, perr := domain.ReminderPlan(in.DueDate, s.cfg.ReminderOffsets, s.cfg.Loc, s.cfg.ReminderHour)
		if perr != nil {
			return perr
		}
		for _, spec := range plan {
			if spec.At.After(now) { // never schedule reminders in the past
				tx.PutReminder(domain.Reminder{ID: newID(), InvoiceID: inv.ID, Kind: spec.Kind,
					OffsetDays: spec.Offset, DueAt: spec.At, Status: domain.ReminderScheduled})
			}
		}
		created = true
		return nil
	})
	return inv, created, err
}

func (s *Service) GetInvoice(id string) (inv domain.Invoice, err error) {
	err = s.st.View(func(r store.Reader) error {
		var ok bool
		if inv, ok = r.Invoice(id); !ok {
			return ErrNotFound
		}
		return nil
	})
	return
}

type InvoiceFilter struct {
	Status string // open | partially_paid | paid | void | unpaid | overdue | "" (all)
	Query  string // matches number, customer name, phone, email
}

func (s *Service) ListInvoices(f InvoiceFilter) []domain.Invoice {
	var out []domain.Invoice
	q := strings.ToLower(strings.TrimSpace(f.Query))
	now := s.now()
	_ = s.st.View(func(r store.Reader) error {
		for _, inv := range r.Invoices() {
			switch f.Status {
			case "":
			case "unpaid":
				if !inv.Payable() {
					continue
				}
			case "overdue":
				if !inv.Overdue(now, s.cfg.Loc) {
					continue
				}
			default:
				if string(inv.Status) != f.Status {
					continue
				}
			}
			if q != "" && !strings.Contains(strings.ToLower(inv.Number+" "+inv.Customer.Name+" "+inv.Customer.Phone+" "+inv.Customer.Email), q) {
				continue
			}
			out = append(out, inv)
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

func (s *Service) VoidInvoice(id string) (inv domain.Invoice, err error) {
	err = s.st.Update(func(tx *store.Tx) error {
		var ok bool
		if inv, ok = tx.Invoice(id); !ok {
			return ErrNotFound
		}
		if inv.Status == domain.StatusPaid || inv.PaidMinor > 0 {
			return fmt.Errorf("%w: an invoice that has received payments cannot be voided", ErrConflict)
		}
		inv.Status = domain.StatusVoid
		tx.PutInvoice(inv)
		s.cancelOutstanding(tx, inv.ID)
		return nil
	})
	return
}

// cancelOutstanding stops future and queued reminders for an invoice that no longer needs them.
func (s *Service) cancelOutstanding(tx *store.Tx, invoiceID string) {
	for _, r := range tx.Reminders() {
		if r.InvoiceID == invoiceID && r.Status == domain.ReminderScheduled {
			r.Status = domain.ReminderCancelled
			tx.PutReminder(r)
		}
	}
	for _, n := range tx.Notifications() {
		if n.InvoiceID == invoiceID && n.Kind == domain.KindReminder && n.Status == domain.NotifPending {
			n.Status = domain.NotifCancelled
			tx.PutNotification(n)
		}
	}
}

// RemindNow queues an immediate reminder (the "nudge" button).
func (s *Service) RemindNow(id string) (queued int, err error) {
	err = s.st.Update(func(tx *store.Tx) error {
		inv, ok := tx.Invoice(id)
		if !ok {
			return ErrNotFound
		}
		if !inv.Payable() {
			return ErrNotPayable
		}
		now := s.now()
		queued = s.enqueue(tx, inv, domain.KindReminder, fmt.Sprintf("manual|%s|%d", inv.ID, now.UnixNano()), s.reminderMessage(inv, now), now)
		return nil
	})
	return
}

func (s *Service) PaymentsFor(invoiceID string) []domain.Payment {
	var out []domain.Payment
	_ = s.st.View(func(r store.Reader) error {
		for _, p := range r.Payments() {
			if p.InvoiceID == invoiceID {
				out = append(out, p)
			}
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].ReceivedAt.Before(out[j].ReceivedAt) })
	return out
}

// UnmatchedPayments are payments that arrived (e.g. Paybill with a mistyped account number) but match no invoice.
func (s *Service) UnmatchedPayments() []domain.Payment {
	var out []domain.Payment
	_ = s.st.View(func(r store.Reader) error {
		for _, p := range r.Payments() {
			if p.InvoiceID == "" {
				out = append(out, p)
			}
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].ReceivedAt.After(out[j].ReceivedAt) })
	return out
}

type Stats struct {
	Currency         string `json:"currency"`
	OutstandingMinor int64  `json:"outstanding_minor"`
	OverdueMinor     int64  `json:"overdue_minor"`
	PaidThisMonth    int64  `json:"paid_this_month_minor"`
	OpenCount        int    `json:"open_count"`
	OverdueCount     int    `json:"overdue_count"`
	PaidCount        int    `json:"paid_count"`
	FailedNotifs     int    `json:"failed_notifications"`
	UnmatchedCount   int    `json:"unmatched_payments"`
}

func (s *Service) Stats() Stats {
	st := Stats{Currency: s.cfg.Currency}
	now := s.now()
	ln := now.In(s.cfg.Loc)
	_ = s.st.View(func(r store.Reader) error {
		for _, inv := range r.Invoices() {
			switch {
			case inv.Status == domain.StatusPaid:
				st.PaidCount++
			case inv.Payable():
				st.OpenCount++
				st.OutstandingMinor += inv.BalanceMinor()
				if inv.Overdue(now, s.cfg.Loc) {
					st.OverdueCount++
					st.OverdueMinor += inv.BalanceMinor()
				}
			}
		}
		for _, p := range r.Payments() {
			if p.InvoiceID == "" {
				st.UnmatchedCount++
				continue
			}
			pt := p.ReceivedAt.In(s.cfg.Loc)
			if pt.Year() == ln.Year() && pt.Month() == ln.Month() {
				st.PaidThisMonth += p.AmountMinor
			}
		}
		for _, n := range r.Notifications() {
			if n.Status == domain.NotifFailed {
				st.FailedNotifs++
			}
		}
		return nil
	})
	return st
}

// ---------- notifications (outbox writes) ----------

// enqueue adds one outbox row per available channel. It is called inside the
// same transaction as the state change that caused it, so a notification can
// never exist without its cause, nor be lost because of it. The dedup key makes
// enqueueing idempotent.
func (s *Service) enqueue(tx *store.Tx, inv domain.Invoice, kind, dedup string, build func(channel string) (subject, body string), at time.Time) int {
	type target struct{ channel, to string }
	var targets []target
	if inv.Customer.Phone != "" {
		targets = append(targets, target{domain.ChannelSMS, inv.Customer.Phone})
	}
	if inv.Customer.Email != "" {
		targets = append(targets, target{domain.ChannelEmail, inv.Customer.Email})
	}
	n := 0
	for _, t := range targets {
		key := dedup + "|" + t.channel
		if _, exists := tx.NotificationByDedupKey(key); exists {
			continue
		}
		next := at
		if t.channel == domain.ChannelSMS {
			next = domain.NextAllowedSend(at, s.cfg.Loc, s.cfg.QuietStart, s.cfg.QuietEnd)
		}
		subject, body := build(t.channel)
		tx.PutNotification(domain.Notification{
			ID: newID(), InvoiceID: inv.ID, Kind: kind, Channel: t.channel, To: t.to,
			Subject: subject, Body: body, Status: domain.NotifPending,
			NextAttemptAt: next, DedupKey: key, CreatedAt: at,
		})
		n++
	}
	return n
}

func (s *Service) ListNotifications(status string) []domain.Notification {
	var out []domain.Notification
	_ = s.st.View(func(r store.Reader) error {
		for _, n := range r.Notifications() {
			if status == "" || string(n.Status) == status {
				out = append(out, n)
			}
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// RetryNotification puts a dead-lettered notification back in the queue.
func (s *Service) RetryNotification(id string) (n domain.Notification, err error) {
	err = s.st.Update(func(tx *store.Tx) error {
		var ok bool
		if n, ok = tx.Notification(id); !ok {
			return ErrNotFound
		}
		if n.Status != domain.NotifFailed {
			return fmt.Errorf("%w: only failed notifications can be retried", ErrConflict)
		}
		n.Status, n.Attempts, n.NextAttemptAt, n.LastError = domain.NotifPending, 0, s.now(), ""
		tx.PutNotification(n)
		return nil
	})
	return
}

// MpesaEnabled reports whether the pay page may offer M-Pesa STK Push.
func (s *Service) MpesaEnabled() bool { return s.payer != nil }
