package service

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/example/invoicer/internal/domain"
	"github.com/example/invoicer/internal/store"
)

type RecurringInput struct {
	Customer  domain.Customer `json:"customer"`
	Items     []domain.Item   `json:"items"`
	Currency  string          `json:"currency"`
	Notes     string          `json:"notes"`
	Frequency string          `json:"frequency"`
	StartDate string          `json:"start_date"`
	DueInDays int             `json:"due_in_days"`
}

func advanceDate(date, frequency string, loc *time.Location) string {
	d, _ := time.ParseInLocation(domain.DateLayout, date, loc)
	switch frequency {
	case "weekly":
		d = d.AddDate(0, 0, 7)
	case "monthly":
		day := d.Day()
		first := time.Date(d.Year(), d.Month()+1, 1, 0, 0, 0, 0, loc)
		last := first.AddDate(0, 1, -1).Day()
		if day > last {
			day = last
		}
		d = time.Date(first.Year(), first.Month(), day, 0, 0, 0, 0, loc)
	case "yearly":
		year, month, day := d.Year()+1, d.Month(), d.Day()
		first := time.Date(year, month, 1, 0, 0, 0, 0, loc)
		last := first.AddDate(0, 1, -1).Day()
		if day > last {
			day = last
		}
		d = time.Date(year, month, day, 0, 0, 0, 0, loc)
	}
	return d.Format(domain.DateLayout)
}

func (s *Service) CreateRecurring(in RecurringInput) (domain.RecurringInvoice, error) {
	in.Frequency = strings.ToLower(strings.TrimSpace(in.Frequency))
	if in.Frequency != "weekly" && in.Frequency != "monthly" && in.Frequency != "yearly" {
		return domain.RecurringInvoice{}, fmt.Errorf("%w: frequency must be weekly, monthly or yearly", domain.ErrValidation)
	}
	if in.DueInDays < 0 || in.DueInDays > 90 {
		return domain.RecurringInvoice{}, fmt.Errorf("%w: due_in_days must be between 0 and 90", domain.ErrValidation)
	}
	start, err := time.ParseInLocation(domain.DateLayout, in.StartDate, s.cfg.Loc)
	if err != nil || start.Format(domain.DateLayout) != in.StartDate {
		return domain.RecurringInvoice{}, fmt.Errorf("%w: start_date must look like 2026-12-31", domain.ErrValidation)
	}

	due := start.AddDate(0, 0, in.DueInDays).Format(domain.DateLayout)
	create := domain.CreateInput{
		Customer: in.Customer,
		Items:    in.Items,
		Currency: in.Currency,
		DueDate:  due,
		Notes:    in.Notes,
	}
	if _, err := create.Normalize(s.cfg.Currency, s.cfg.Loc); err != nil {
		return domain.RecurringInvoice{}, err
	}

	v := domain.RecurringInvoice{
		ID:            newID(),
		Customer:      create.Customer,
		Items:         create.Items,
		Currency:      create.Currency,
		Notes:         create.Notes,
		Frequency:     in.Frequency,
		NextIssueDate: in.StartDate,
		DueInDays:     in.DueInDays,
		Active:        true,
		CreatedAt:     s.now(),
	}
	err = s.st.Update(func(tx *store.Tx) error {
		tx.PutRecurringInvoice(v)
		return nil
	})
	return v, err
}

func (s *Service) ListRecurring() []domain.RecurringInvoice {
	var out []domain.RecurringInvoice
	_ = s.st.View(func(r store.Reader) error {
		out = r.RecurringInvoices()
		return nil
	})
	sort.Slice(out, func(i, j int) bool {
		return out[i].NextIssueDate < out[j].NextIssueDate
	})
	return out
}

func (s *Service) SetRecurringActive(id string, active bool) (domain.RecurringInvoice, error) {
	var out domain.RecurringInvoice
	err := s.st.Update(func(tx *store.Tx) error {
		var ok bool
		if out, ok = tx.RecurringInvoice(id); !ok {
			return ErrNotFound
		}
		out.Active = active
		tx.PutRecurringInvoice(out)
		return nil
	})
	return out, err
}

// RecurringTick is idempotent across restarts: every generated invoice uses a
// stable schedule/date idempotency key before the schedule advances.
func (s *Service) RecurringTick() {
	today := s.now().In(s.cfg.Loc).Format(domain.DateLayout)
	for _, schedule := range s.ListRecurring() {
		if !schedule.Active || schedule.NextIssueDate > today {
			continue
		}
		for catchup := 0; catchup < 6 && schedule.Active && schedule.NextIssueDate <= today; catchup++ {
			issue, err := time.ParseInLocation(domain.DateLayout, schedule.NextIssueDate, s.cfg.Loc)
			if err != nil {
				s.log.Error("invalid recurring issue date", "schedule_id", schedule.ID, "err", err)
				break
			}
			in := domain.CreateInput{
				Customer: schedule.Customer,
				Items:    schedule.Items,
				Currency: schedule.Currency,
				Notes:    schedule.Notes,
				DueDate:  issue.AddDate(0, 0, schedule.DueInDays).Format(domain.DateLayout),
			}
			inv, _, err := s.CreateInvoice(in, "recurring|"+schedule.ID+"|"+schedule.NextIssueDate)
			if err != nil {
				s.log.Error("recurring invoice creation failed", "schedule_id", schedule.ID, "err", err)
				break
			}

			next := advanceDate(schedule.NextIssueDate, schedule.Frequency, s.cfg.Loc)
			err = s.st.Update(func(tx *store.Tx) error {
				current, ok := tx.RecurringInvoice(schedule.ID)
				if !ok {
					return ErrNotFound
				}
				// Preserve a pause made while the invoice was being created.
				current.NextIssueDate = next
				current.LastCreatedInvoiceID = inv.ID
				tx.PutRecurringInvoice(current)
				schedule = current
				return nil
			})
			if err != nil {
				s.log.Error("recurring schedule advance failed", "schedule_id", schedule.ID, "err", err)
				break
			}
		}
	}
}

type CustomerSummary struct {
	ID               string         `json:"id"`
	Customer         domain.Customer `json:"customer"`
	InvoiceCount     int            `json:"invoice_count"`
	OutstandingMinor int64          `json:"outstanding_minor"`
	PaidMinor        int64          `json:"paid_minor"`
	LastInvoiceAt    time.Time      `json:"last_invoice_at"`
}

func customerID(c domain.Customer) string {
	key := strings.ToLower(strings.TrimSpace(c.Phone))
	if key == "" {
		key = strings.ToLower(strings.TrimSpace(c.Email))
	}
	if key == "" {
		key = strings.ToLower(strings.TrimSpace(c.Name))
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:12])
}

func (s *Service) Customers(query string) []CustomerSummary {
	q := strings.ToLower(strings.TrimSpace(query))
	byID := map[string]*CustomerSummary{}
	_ = s.st.View(func(r store.Reader) error {
		for _, inv := range r.Invoices() {
			id := customerID(inv.Customer)
			v := byID[id]
			if v == nil {
				v = &CustomerSummary{ID: id, Customer: inv.Customer}
				byID[id] = v
			}
			v.InvoiceCount++
			latest := inv.CreatedAt.After(v.LastInvoiceAt)
			v.PaidMinor += inv.PaidMinor
			if inv.Payable() {
				v.OutstandingMinor += inv.BalanceMinor()
			}
			if latest {
				v.LastInvoiceAt = inv.CreatedAt
				v.Customer = inv.Customer
			}
		}
		return nil
	})

	out := make([]CustomerSummary, 0, len(byID))
	for _, v := range byID {
		hay := strings.ToLower(v.Customer.Name + " " + v.Customer.Phone + " " + v.Customer.Email)
		if q == "" || strings.Contains(hay, q) {
			out = append(out, *v)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].LastInvoiceAt.After(out[j].LastInvoiceAt)
	})
	return out
}

func (s *Service) CustomerInvoices(id string) (CustomerSummary, []domain.Invoice, error) {
	for _, c := range s.Customers("") {
		if c.ID == id {
			var invoices []domain.Invoice
			for _, inv := range s.ListInvoices(InvoiceFilter{}) {
				if customerID(inv.Customer) == id {
					invoices = append(invoices, inv)
				}
			}
			return c, invoices, nil
		}
	}
	return CustomerSummary{}, nil, ErrNotFound
}

type MonthReport struct {
	Month          string `json:"month"`
	InvoicedMinor  int64  `json:"invoiced_minor"`
	CollectedMinor int64  `json:"collected_minor"`
	InvoiceCount   int    `json:"invoice_count"`
}

type BusinessReport struct {
	Currency               string           `json:"currency"`
	GeneratedAt            time.Time        `json:"generated_at"`
	OutstandingMinor       int64            `json:"outstanding_minor"`
	OverdueMinor           int64            `json:"overdue_minor"`
	CollectedAllTimeMinor  int64            `json:"collected_all_time_minor"`
	Monthly                []MonthReport    `json:"monthly"`
	ByPaymentMethod        map[string]int64 `json:"by_payment_method_minor"`
}

func (s *Service) Report() BusinessReport {
	now := s.now().In(s.cfg.Loc)
	firstMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, s.cfg.Loc).AddDate(0, -11, 0)
	out := BusinessReport{
		Currency:        s.cfg.Currency,
		GeneratedAt:     s.now(),
		ByPaymentMethod: map[string]int64{},
		Monthly:         make([]MonthReport, 12),
	}
	index := make(map[string]int, 12)
	for i := 0; i < 12; i++ {
		d := firstMonth.AddDate(0, i, 0)
		key := d.Format("2006-01")
		index[key] = i
		out.Monthly[i].Month = key
	}

	_ = s.st.View(func(r store.Reader) error {
		for _, inv := range r.Invoices() {
			if inv.Currency != out.Currency {
				continue
			}
			if inv.Payable() {
				out.OutstandingMinor += inv.BalanceMinor()
				if inv.Overdue(now, s.cfg.Loc) {
					out.OverdueMinor += inv.BalanceMinor()
				}
			}
			key := inv.CreatedAt.In(s.cfg.Loc).Format("2006-01")
			if i, ok := index[key]; ok {
				out.Monthly[i].InvoicedMinor += inv.TotalMinor
				out.Monthly[i].InvoiceCount++
			}
		}
		for _, p := range r.Payments() {
			if p.InvoiceID == "" {
				continue
			}
			inv, ok := r.Invoice(p.InvoiceID)
			if !ok || inv.Currency != out.Currency {
				continue
			}
			out.CollectedAllTimeMinor += p.AmountMinor
			out.ByPaymentMethod[p.Method] += p.AmountMinor
			key := p.ReceivedAt.In(s.cfg.Loc).Format("2006-01")
			if i, ok := index[key]; ok {
				out.Monthly[i].CollectedMinor += p.AmountMinor
			}
		}
		return nil
	})
	return out
}
