package service

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/example/invoicer/internal/domain"
	"github.com/example/invoicer/internal/mpesa"
	"github.com/example/invoicer/internal/store"
)

// applyPayment records a payment against an invoice inside tx: it updates the
// invoice status, cancels reminders once paid, and queues a receipt. Callers
// must have already checked for duplicates.
func (s *Service) applyPayment(tx *store.Tx, inv *domain.Invoice, p domain.Payment, now time.Time) {
	p.InvoiceID = inv.ID
	tx.PutPayment(p)

	inv.PaidMinor += p.AmountMinor
	if inv.Status != domain.StatusVoid { // money for a voided invoice is recorded but needs a manual refund
		if inv.PaidMinor >= inv.TotalMinor {
			inv.Status = domain.StatusPaid
			if inv.PaidAt == nil {
				t := now
				inv.PaidAt = &t
			}
		} else {
			inv.Status = domain.StatusPartial
		}
	}
	tx.PutInvoice(*inv)

	if inv.Status == domain.StatusPaid || inv.Status == domain.StatusVoid {
		s.cancelOutstanding(tx, inv.ID)
	}
	s.enqueue(tx, *inv, domain.KindReceipt, "receipt|"+p.ID, s.receiptMessage(*inv, p), now)
}

// RecordManualPayment records cash or bank-transfer payments.
func (s *Service) RecordManualPayment(invoiceID string, amountMinor int64, method, reference string) (inv domain.Invoice, err error) {
	if method != domain.MethodCash && method != domain.MethodBank {
		return inv, fmt.Errorf("%w: method must be cash or bank", domain.ErrValidation)
	}
	if amountMinor <= 0 || amountMinor > 100_000_000_000 {
		return inv, fmt.Errorf("%w: amount_minor must be positive", domain.ErrValidation)
	}
	reference = strings.TrimSpace(reference)
	err = s.st.Update(func(tx *store.Tx) error {
		var ok bool
		if inv, ok = tx.Invoice(invoiceID); !ok {
			return ErrNotFound
		}
		if _, dup := tx.PaymentByRef(method, reference); dup {
			return nil // same bank reference submitted twice: idempotent
		}
		if !inv.Payable() {
			return ErrNotPayable
		}
		if amountMinor > inv.BalanceMinor() {
			return fmt.Errorf("%w: payment exceeds outstanding balance", ErrConflict)
		}
		now := s.now()
		s.applyPayment(tx, &inv, domain.Payment{ID: newID(), AmountMinor: amountMinor, Method: method,
			Reference: reference, ReceivedAt: now, CreatedAt: now}, now)
		return nil
	})
	return
}

// AssignPayment attaches an unmatched payment to an invoice.
func (s *Service) AssignPayment(paymentID, invoiceID string) (inv domain.Invoice, err error) {
	err = s.st.Update(func(tx *store.Tx) error {
		p, ok := tx.Payment(paymentID)
		if !ok {
			return ErrNotFound
		}
		if p.InvoiceID != "" {
			return fmt.Errorf("%w: payment is already assigned", ErrConflict)
		}
		if inv, ok = tx.Invoice(invoiceID); !ok {
			return ErrNotFound
		}
		if !inv.Payable() {
			return ErrNotPayable
		}
		if p.AmountMinor > inv.BalanceMinor() {
			return fmt.Errorf("%w: payment exceeds outstanding balance", ErrConflict)
		}
		s.applyPayment(tx, &inv, p, s.now())
		return nil
	})
	return
}

// ---------- M-Pesa STK Push ----------

func ceilShillings(minor int64) int64 {
	n := (minor + 99) / 100
	if n < 1 {
		n = 1
	}
	return n
}

// InitiateSTK sends a payment prompt for the invoice's remaining balance to phone.
//
// Order matters for crash safety: the attempt is saved BEFORE calling Safaricom, so
// a crash can never leave an untracked prompt on a customer's phone.
func (s *Service) InitiateSTK(ctx context.Context, token, rawPhone string) (domain.Attempt, error) {
	if s.payer == nil {
		return domain.Attempt{}, ErrMpesaDisabled
	}
	phone, err := domain.NormalizePhone(rawPhone)
	if err != nil {
		return domain.Attempt{}, fmt.Errorf("%w: %v", domain.ErrValidation, err)
	}

	var att domain.Attempt
	var inv domain.Invoice
	reused := false
	err = s.st.Update(func(tx *store.Tx) error {
		var ok bool
		if inv, ok = tx.InvoiceByToken(token); !ok {
			return ErrNotFound
		}
		if !inv.Payable() {
			return ErrNotPayable
		}
		now := s.now()
		recent := 0
		for _, a := range tx.Attempts() {
			if a.InvoiceID != inv.ID {
				continue
			}
			if (a.Status == domain.AttemptPending || a.Status == domain.AttemptInitiating) && now.Sub(a.CreatedAt) < 60*time.Second {
				att, reused = a, true // double-click: do not prompt the customer twice
				return nil
			}
			if now.Sub(a.CreatedAt) < time.Hour {
				recent++
			}
		}
		if recent >= 5 {
			return ErrTooManyAttempts
		}
		att = domain.Attempt{ID: newID(), InvoiceID: inv.ID, Phone: phone,
			AmountMinor: ceilShillings(inv.BalanceMinor()) * 100,
			Status:      domain.AttemptInitiating, CreatedAt: now, UpdatedAt: now}
		tx.PutAttempt(att)
		return nil
	})
	if err != nil || reused {
		return att, err
	}

	resp, perr := s.payer.STKPush(ctx, mpesa.STKRequest{
		AmountShillings: att.AmountMinor / 100, Phone: phone, AccountRef: inv.Number,
		Description: "Invoice " + inv.Number, CallbackURL: s.cfg.BaseURL + "/hooks/stk/" + s.cfg.WebhookSecret,
	})
	uerr := s.st.Update(func(tx *store.Tx) error {
		cur, ok := tx.Attempt(att.ID)
		if !ok {
			return ErrNotFound
		}
		cur.UpdatedAt = s.now()
		if perr != nil {
			cur.Status, cur.ResultDesc = domain.AttemptFailed, perr.Error()
		} else {
			cur.Status, cur.CheckoutRequestID, cur.MerchantRequestID = domain.AttemptPending, resp.CheckoutRequestID, resp.MerchantRequestID
		}
		tx.PutAttempt(cur)
		att = cur
		return nil
	})
	if perr != nil {
		s.log.Error("STK push failed", "invoice", inv.Number, "err", perr)
		return att, fmt.Errorf("could not reach M-Pesa: %w", perr)
	}
	return att, uerr
}

// PublicView is what the customer-facing pay page needs.
type PublicView struct {
	Invoice domain.Invoice
	Attempt *domain.Attempt // most recent prompt, if any
}

func (s *Service) PublicInvoice(token string) (PublicView, error) {
	var v PublicView
	err := s.st.View(func(r store.Reader) error {
		inv, ok := r.InvoiceByToken(token)
		if !ok {
			return ErrNotFound
		}
		v.Invoice = inv
		for _, a := range r.Attempts() {
			if a.InvoiceID == inv.ID && (v.Attempt == nil || a.CreatedAt.After(v.Attempt.CreatedAt)) {
				a := a
				v.Attempt = &a
			}
		}
		return nil
	})
	return v, err
}

// settle is the outcome of an STK prompt, learned from a callback or from a status query.
type settle struct {
	CheckoutID  string
	Success     bool
	Code, Desc  string
	Receipt     string // empty when learned via query (the query API does not return it)
	Phone       string
	AmountMinor int64
	At          time.Time
}

// HandleSTKCallback processes Safaricom's result callback. It is idempotent:
// Safaricom may deliver the same callback several times, or after we already
// learned the outcome through STK Query.
func (s *Service) HandleSTKCallback(cb mpesa.STKCallback) error {
	return s.settleSTK(settle{CheckoutID: cb.CheckoutRequestID, Success: cb.Success(), Code: cb.ResultCode,
		Desc: cb.ResultDesc, Receipt: cb.Receipt, Phone: cb.Phone, AmountMinor: cb.AmountMinor, At: cb.At})
}

func (s *Service) settleSTK(r settle) error {
	return s.st.Update(func(tx *store.Tx) error {
		att, ok := tx.AttemptByCheckout(r.CheckoutID)
		if !ok {
			s.log.Warn("STK result for an unknown prompt (ignored)", "checkout_id", r.CheckoutID)
			return nil
		}
		now := s.now()

		if att.Status == domain.AttemptSucceeded { // duplicate or late callback
			if r.Success && r.Receipt != "" {
				for _, p := range tx.Payments() { // upgrade the provisional reference to the real receipt number
					if p.AttemptID == att.ID && strings.HasPrefix(p.Reference, "stkq:") {
						p.Reference = r.Receipt
						tx.PutPayment(p)
					}
				}
			}
			return nil
		}

		att.ResultCode, att.ResultDesc, att.UpdatedAt = r.Code, r.Desc, now
		if !r.Success {
			att.Status = domain.AttemptFailed
			if r.Code == "1037" {
				att.Status = domain.AttemptTimeout
			}
			tx.PutAttempt(att)
			return nil
		}

		ref := r.Receipt
		if ref == "" {
			ref = "stkq:" + r.CheckoutID
		}
		att.Status = domain.AttemptSucceeded
		tx.PutAttempt(att)
		if _, dup := tx.PaymentByRef(domain.MethodMpesaSTK, ref); dup {
			return nil
		}
		inv, ok := tx.Invoice(att.InvoiceID)
		if !ok {
			return fmt.Errorf("attempt %s references missing invoice %s", att.ID, att.InvoiceID)
		}
		amount := r.AmountMinor
		if amount <= 0 {
			amount = att.AmountMinor
		}
		if amount != att.AmountMinor {
			s.log.Warn("customer paid a different amount than requested", "invoice", inv.Number, "requested", att.AmountMinor, "paid", amount)
		}
		phone := r.Phone
		if phone == "" {
			phone = att.Phone
		}
		received := r.At
		if received.IsZero() {
			received = now
		}
		s.applyPayment(tx, &inv, domain.Payment{ID: newID(), AmountMinor: amount, Method: domain.MethodMpesaSTK,
			Reference: ref, Phone: phone, AttemptID: att.ID, ReceivedAt: received, CreatedAt: now}, now)
		return nil
	})
}

// ---------- M-Pesa Paybill (C2B) ----------

// matchInvoiceRef maps what the customer typed as the Paybill account number to an invoice.
// "INV-0007", "inv0007", "inv 7" and "7" all match invoice INV-0007.
func matchInvoiceRef(r store.Reader, ref string) (domain.Invoice, bool) {
	ref = strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(ref), " ", ""))
	if inv, ok := r.InvoiceByNumber(ref); ok {
		return inv, true
	}
	digits := strings.TrimPrefix(strings.TrimPrefix(ref, "INV"), "-")
	if n, err := strconv.Atoi(digits); err == nil && n > 0 {
		return r.InvoiceByNumber(fmt.Sprintf("INV-%04d", n))
	}
	return domain.Invoice{}, false
}

// ValidateC2B answers Safaricom's optional validation request: reject payments to unknown accounts.
func (s *Service) ValidateC2B(billRef string) (ok bool) {
	_ = s.st.View(func(r store.Reader) error {
		inv, found := matchInvoiceRef(r, billRef)
		ok = found && inv.Status != domain.StatusVoid
		return nil
	})
	return ok
}

// HandleC2B records a Paybill payment. Idempotent on the M-Pesa TransID. A
// payment that matches no invoice is kept as "unmatched" instead of being dropped.
func (s *Service) HandleC2B(c mpesa.C2BConfirmation) error {
	amount, err := c.AmountMinor()
	if err != nil {
		return err
	}
	return s.st.Update(func(tx *store.Tx) error {
		if _, dup := tx.PaymentByRef(domain.MethodMpesaC2B, c.TransID); dup {
			return nil
		}
		now := s.now()
		received := c.Time()
		if received.IsZero() {
			received = now
		}
		pay := domain.Payment{ID: newID(), AmountMinor: amount, Method: domain.MethodMpesaC2B,
			Reference: c.TransID, Phone: c.MSISDN, ReceivedAt: received, CreatedAt: now}
		inv, ok := matchInvoiceRef(tx, c.BillRefNumber)
		if !ok {
			s.log.Warn("Paybill payment matches no invoice; kept as unmatched", "trans_id", c.TransID, "account", c.BillRefNumber, "amount_minor", amount)
			tx.PutPayment(pay)
			return nil
		}
		s.applyPayment(tx, &inv, pay, now)
		return nil
	})
}
