// Package domain holds the invoicing types and the pure rules around them
// (validation, phone numbers, reminder scheduling). It has no I/O.
package domain

import (
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"
)

type Status string

const (
	StatusOpen    Status = "open"
	StatusPartial Status = "partially_paid"
	StatusPaid    Status = "paid"
	StatusVoid    Status = "void"
)

const DateLayout = "2006-01-02"

type Customer struct {
	Name  string `json:"name"`
	Phone string `json:"phone,omitempty"` // normalised: 2547XXXXXXXX
	Email string `json:"email,omitempty"`
}

type Item struct {
	Description    string `json:"description"`
	Quantity       int64  `json:"quantity"`
	UnitPriceMinor int64  `json:"unit_price_minor"` // minor units: 150000 = KES 1,500.00
}

type Invoice struct {
	ID             string     `json:"id"`
	Number         string     `json:"number"`
	Token          string     `json:"token"` // unguessable capability for the public pay page
	Customer       Customer   `json:"customer"`
	Items          []Item     `json:"items"`
	Currency       string     `json:"currency"`
	TotalMinor     int64      `json:"total_minor"`
	PaidMinor      int64      `json:"paid_minor"`
	Status         Status     `json:"status"`
	IssueDate      string     `json:"issue_date"`
	DueDate        string     `json:"due_date"`
	Notes          string     `json:"notes,omitempty"`
	IdempotencyKey string     `json:"idempotency_key,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	PaidAt         *time.Time `json:"paid_at,omitempty"`
}

func (i Invoice) BalanceMinor() int64 {
	if b := i.TotalMinor - i.PaidMinor; b > 0 {
		return b
	}
	return 0
}

// Payable reports whether the invoice can still receive a payment attempt.
func (i Invoice) Payable() bool {
	return (i.Status == StatusOpen || i.Status == StatusPartial) && i.BalanceMinor() > 0
}

// Overdue reports whether the due date has passed (in the business time zone).
func (i Invoice) Overdue(now time.Time, loc *time.Location) bool {
	return i.Payable() && DaysOverdue(i.DueDate, now, loc) > 0
}

type ReminderStatus string

const (
	ReminderScheduled ReminderStatus = "scheduled"
	ReminderQueued    ReminderStatus = "queued"
	ReminderSkipped   ReminderStatus = "skipped"
	ReminderCancelled ReminderStatus = "cancelled"
)

type Reminder struct {
	ID         string         `json:"id"`
	InvoiceID  string         `json:"invoice_id"`
	Kind       string         `json:"kind"` // before_due | on_due | overdue
	OffsetDays int            `json:"offset_days"`
	DueAt      time.Time      `json:"due_at"`
	Status     ReminderStatus `json:"status"`
}

const (
	MethodMpesaSTK = "mpesa_stk"
	MethodMpesaC2B = "mpesa_c2b"
	MethodCash     = "cash"
	MethodBank     = "bank"
)

// RecurringInvoice stores a durable invoice template and its next generation time.
type RecurringInvoice struct {
	ID                   string    `json:"id"`
	Customer             Customer  `json:"customer"`
	Items                []Item    `json:"items"`
	Currency             string    `json:"currency"`
	Notes                string    `json:"notes,omitempty"`
	Frequency            string    `json:"frequency"`
	NextIssueDate        string    `json:"next_issue_date"`
	DueInDays            int       `json:"due_in_days"`
	Active               bool      `json:"active"`
	CreatedAt            time.Time `json:"created_at"`
	LastCreatedInvoiceID string    `json:"last_created_invoice_id,omitempty"`
}

type Payment struct {
	ID          string    `json:"id"`
	InvoiceID   string    `json:"invoice_id"` // empty = received but not yet matched to an invoice
	AmountMinor int64     `json:"amount_minor"`
	Method      string    `json:"method"`
	Reference   string    `json:"reference,omitempty"` // M-Pesa receipt number etc.; unique per method
	Phone       string    `json:"phone,omitempty"`
	AttemptID   string    `json:"attempt_id,omitempty"`
	ReceivedAt  time.Time `json:"received_at"`
	CreatedAt   time.Time `json:"created_at"`
}

type AttemptStatus string

const (
	AttemptInitiating AttemptStatus = "initiating"
	AttemptPending    AttemptStatus = "pending"
	AttemptSucceeded  AttemptStatus = "succeeded"
	AttemptFailed     AttemptStatus = "failed"
	AttemptTimeout    AttemptStatus = "timeout"
)

// Attempt is one M-Pesa STK Push prompt sent to a customer's phone.
type Attempt struct {
	ID                string        `json:"id"`
	InvoiceID         string        `json:"invoice_id"`
	Phone             string        `json:"phone"`
	AmountMinor       int64         `json:"amount_minor"`
	CheckoutRequestID string        `json:"checkout_request_id,omitempty"`
	MerchantRequestID string        `json:"merchant_request_id,omitempty"`
	Status            AttemptStatus `json:"status"`
	ResultCode        string        `json:"result_code,omitempty"`
	ResultDesc        string        `json:"result_desc,omitempty"`
	CreatedAt         time.Time     `json:"created_at"`
	UpdatedAt         time.Time     `json:"updated_at"`
}

type NotifStatus string

const (
	NotifPending   NotifStatus = "pending"
	NotifSent      NotifStatus = "sent"
	NotifFailed    NotifStatus = "failed" // retries exhausted: the dead-letter state
	NotifCancelled NotifStatus = "cancelled"
)

const (
	KindReminder = "reminder"
	KindReceipt  = "receipt"
)

const (
	ChannelSMS   = "sms"
	ChannelEmail = "email"
)

// Notification is a row in the outbox: persisted in the same transaction as the
// state change that caused it, then delivered (and retried) by the dispatcher.
type Notification struct {
	ID            string      `json:"id"`
	InvoiceID     string      `json:"invoice_id"`
	Kind          string      `json:"kind"`
	Channel       string      `json:"channel"`
	To            string      `json:"to"`
	Subject       string      `json:"subject,omitempty"`
	Body          string      `json:"body"`
	Status        NotifStatus `json:"status"`
	Attempts      int         `json:"attempts"`
	NextAttemptAt time.Time   `json:"next_attempt_at"`
	LastError     string      `json:"last_error,omitempty"`
	DedupKey      string      `json:"dedup_key"`
	CreatedAt     time.Time   `json:"created_at"`
	SentAt        *time.Time  `json:"sent_at,omitempty"`
}

// ---------- validation ----------

var ErrValidation = errors.New("validation failed")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrValidation, fmt.Sprintf(format, a...))
}

type CreateInput struct {
	Customer Customer `json:"customer"`
	Items    []Item   `json:"items"`
	DueDate  string   `json:"due_date"`
	Currency string   `json:"currency"`
	Notes    string   `json:"notes"`
}

// Normalize validates the input and canonicalises it in place. It returns the total.
func (in *CreateInput) Normalize(defaultCurrency string, loc *time.Location) (total int64, err error) {
	in.Customer.Name = strings.TrimSpace(in.Customer.Name)
	if in.Customer.Name == "" || len(in.Customer.Name) > 100 {
		return 0, invalid("customer.name is required (max 100 characters)")
	}
	in.Customer.Email = strings.TrimSpace(in.Customer.Email)
	if in.Customer.Email != "" {
		a, perr := mail.ParseAddress(in.Customer.Email)
		if perr != nil || a.Address != in.Customer.Email {
			return 0, invalid("customer.email is not a valid address")
		}
	}
	if strings.TrimSpace(in.Customer.Phone) != "" {
		if in.Customer.Phone, err = NormalizePhone(in.Customer.Phone); err != nil {
			return 0, invalid("%v", err)
		}
	}
	if in.Customer.Phone == "" && in.Customer.Email == "" {
		return 0, invalid("customer needs a phone or an email so reminders can be delivered")
	}

	if len(in.Items) == 0 || len(in.Items) > 50 {
		return 0, invalid("items: between 1 and 50 line items are required")
	}
	for i := range in.Items {
		it := &in.Items[i]
		it.Description = strings.TrimSpace(it.Description)
		switch {
		case it.Description == "" || len(it.Description) > 200:
			return 0, invalid("items[%d].description is required (max 200 characters)", i)
		case it.Quantity < 1 || it.Quantity > 1_000_000:
			return 0, invalid("items[%d].quantity must be between 1 and 1,000,000", i)
		case it.UnitPriceMinor < 0 || it.UnitPriceMinor > 100_000_000_000:
			return 0, invalid("items[%d].unit_price_minor is out of range", i)
		}
		total += it.Quantity * it.UnitPriceMinor
	}
	if total <= 0 {
		return 0, invalid("invoice total must be greater than zero")
	}

	in.Currency = strings.ToUpper(strings.TrimSpace(in.Currency))
	if in.Currency == "" {
		in.Currency = defaultCurrency
	}
	if len(in.Currency) != 3 {
		return 0, invalid("currency must be a 3-letter code")
	}
	if in.Currency == "KES" && total%100 != 0 {
		return 0, invalid("KES invoices must be in whole shillings (total_minor must be a multiple of 100)")
	}
	if _, perr := time.ParseInLocation(DateLayout, in.DueDate, loc); perr != nil {
		return 0, invalid("due_date must look like 2026-12-31")
	}
	if len(in.Notes) > 500 {
		return 0, invalid("notes: max 500 characters")
	}
	return total, nil
}

// NormalizePhone converts common Kenyan formats (0712 345 678, +254712345678,
// 712345678) to 2547XXXXXXXX / 2541XXXXXXXX, the format Safaricom expects.
func NormalizePhone(s string) (string, error) {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '+' || r == ' ' || r == '-' || r == '(' || r == ')':
		default:
			return "", fmt.Errorf("phone %q contains invalid characters", s)
		}
	}
	d := b.String()
	switch {
	case len(d) == 10 && d[0] == '0':
		d = "254" + d[1:]
	case len(d) == 9 && (d[0] == '7' || d[0] == '1'):
		d = "254" + d
	}
	if len(d) != 12 || !strings.HasPrefix(d, "254") || (d[3] != '7' && d[3] != '1') {
		return "", fmt.Errorf("phone %q is not a valid Kenyan mobile number", s)
	}
	return d, nil
}

// ---------- money & dates ----------

// FormatMoney renders minor units: "KES 1,500" (cents are shown only when non-zero).
func FormatMoney(minor int64, currency string) string {
	sign := ""
	if minor < 0 {
		sign, minor = "-", -minor
	}
	whole, cents := minor/100, minor%100
	s := fmt.Sprintf("%d", whole)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if cents != 0 {
		s += fmt.Sprintf(".%02d", cents)
	}
	return currency + " " + sign + s
}

// DaysOverdue is the number of whole calendar days past the due date (<=0 if not yet due).
func DaysOverdue(dueDate string, now time.Time, loc *time.Location) int {
	due, err := time.ParseInLocation(DateLayout, dueDate, loc)
	if err != nil {
		return 0
	}
	n := now.In(loc)
	today := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, loc)
	return int(today.Sub(due).Hours() / 24)
}

type ReminderSpec struct {
	Kind   string
	Offset int
	At     time.Time
}

// ReminderPlan turns offsets in days relative to the due date (-3, 0, 7 ...) into send times.
func ReminderPlan(dueDate string, offsets []int, loc *time.Location, hour int) ([]ReminderSpec, error) {
	due, err := time.ParseInLocation(DateLayout, dueDate, loc)
	if err != nil {
		return nil, err
	}
	out := make([]ReminderSpec, 0, len(offsets))
	for _, off := range offsets {
		d := due.AddDate(0, 0, off)
		kind := "on_due"
		if off < 0 {
			kind = "before_due"
		} else if off > 0 {
			kind = "overdue"
		}
		out = append(out, ReminderSpec{Kind: kind, Offset: off,
			At: time.Date(d.Year(), d.Month(), d.Day(), hour, 0, 0, 0, loc)})
	}
	return out, nil
}

// NextAllowedSend pushes t out of the quiet window [quietStart, quietEnd) so
// customers are not woken by an SMS at 3am.
func NextAllowedSend(t time.Time, loc *time.Location, quietStart, quietEnd int) time.Time {
	lt := t.In(loc)
	h := lt.Hour()
	if h >= quietEnd && h < quietStart {
		return t
	}
	day := lt
	if h >= quietStart {
		day = lt.AddDate(0, 0, 1)
	}
	return time.Date(day.Year(), day.Month(), day.Day(), quietEnd, 0, 0, 0, loc)
}
