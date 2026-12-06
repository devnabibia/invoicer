package service

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/example/invoicer/internal/domain"
	"github.com/example/invoicer/internal/mpesa"
	"github.com/example/invoicer/internal/notify"
	"github.com/example/invoicer/internal/store"
)

// Run starts the scheduler, dispatcher and reconciler and blocks until ctx is cancelled.
func (s *Service) Run(ctx context.Context) {
	var wg sync.WaitGroup
	loop := func(every time.Duration, tick func(context.Context)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t := time.NewTicker(every)
			defer t.Stop()
			tick(ctx) // run once immediately: catches up after downtime
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					tick(ctx)
				}
			}
		}()
	}
	loop(30*time.Second, s.SchedulerTick)
	loop(time.Minute, func(context.Context) { s.RecurringTick() })
	loop(2*time.Second, s.DispatchTick)
	loop(30*time.Second, s.ReconcileTick)
	wg.Wait()
}

// ---------- scheduler: reminders -> outbox ----------

// SchedulerTick turns reminders that have come due into outbox rows.
// If several reminders for one invoice are due at once (e.g. the server was off
// for a week) only the newest is sent; the rest are marked skipped.
func (s *Service) SchedulerTick(ctx context.Context) {
	err := s.st.Update(func(tx *store.Tx) error {
		now := s.now()
		byInvoice := map[string][]domain.Reminder{}
		for _, r := range tx.Reminders() {
			if r.Status == domain.ReminderScheduled && !r.DueAt.After(now) {
				byInvoice[r.InvoiceID] = append(byInvoice[r.InvoiceID], r)
			}
		}
		for invID, rs := range byInvoice {
			sort.Slice(rs, func(i, j int) bool { return rs[i].DueAt.Before(rs[j].DueAt) })
			inv, ok := tx.Invoice(invID)
			for i, r := range rs {
				switch {
				case !ok || !inv.Payable():
					r.Status = domain.ReminderCancelled
				case i < len(rs)-1:
					r.Status = domain.ReminderSkipped
				default:
					r.Status = domain.ReminderQueued
					s.enqueue(tx, inv, domain.KindReminder, "reminder|"+r.ID, s.reminderMessage(inv, now), now)
				}
				tx.PutReminder(r)
			}
		}
		return nil
	})
	if err != nil {
		s.log.Error("scheduler tick failed", "err", err)
	}
}

// ---------- dispatcher: outbox -> SMS / email ----------

var backoff = []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, 30 * time.Minute, 2 * time.Hour, 6 * time.Hour}

func retryDelay(attempts int) time.Duration {
	i := attempts - 1
	if i < 0 {
		i = 0
	}
	if i >= len(backoff) {
		i = len(backoff) - 1
	}
	return backoff[i]
}

// DispatchTick delivers due notifications. Delivery is at-least-once: if the
// process dies after the provider accepted a message but before we record it,
// that message is sent again on restart.
func (s *Service) DispatchTick(ctx context.Context) {
	var due []domain.Notification
	now := s.now()
	_ = s.st.View(func(r store.Reader) error {
		for _, n := range r.Notifications() {
			if n.Status == domain.NotifPending && !n.NextAttemptAt.After(now) {
				due = append(due, n)
			}
		}
		return nil
	})
	sort.Slice(due, func(i, j int) bool { return due[i].NextAttemptAt.Before(due[j].NextAttemptAt) })
	if len(due) > 25 {
		due = due[:25]
	}
	for _, n := range due {
		if ctx.Err() != nil {
			return
		}
		s.deliver(ctx, n)
	}
}

func (s *Service) deliver(ctx context.Context, n domain.Notification) {
	// Race guard: a reminder queued before the customer paid must not go out after.
	if n.Kind == domain.KindReminder {
		stale := false
		_ = s.st.View(func(r store.Reader) error {
			inv, ok := r.Invoice(n.InvoiceID)
			stale = !ok || !inv.Payable()
			return nil
		})
		if stale {
			s.finishNotification(n.ID, func(cur *domain.Notification) { cur.Status = domain.NotifCancelled })
			return
		}
	}

	var sendErr error
	if sender := s.senders[n.Channel]; sender == nil {
		sendErr = errors.New("no sender configured for channel " + n.Channel)
	} else {
		sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		sendErr = sender.Send(sctx, notify.Message{To: n.To, Subject: n.Subject, Body: n.Body})
		cancel()
	}

	s.finishNotification(n.ID, func(cur *domain.Notification) {
		now := s.now()
		cur.Attempts++
		if sendErr == nil {
			cur.Status, cur.LastError = domain.NotifSent, ""
			cur.SentAt = &now
			return
		}
		cur.LastError = sendErr.Error()
		if cur.Attempts >= s.cfg.MaxDeliveryAttempts {
			cur.Status = domain.NotifFailed // dead letter: visible in the dashboard, retryable by hand
			s.log.Error("notification gave up", "id", cur.ID, "channel", cur.Channel, "attempts", cur.Attempts, "err", sendErr)
			return
		}
		next := now.Add(retryDelay(cur.Attempts))
		if cur.Channel == domain.ChannelSMS {
			next = domain.NextAllowedSend(next, s.cfg.Loc, s.cfg.QuietStart, s.cfg.QuietEnd)
		}
		cur.NextAttemptAt = next
		s.log.Warn("notification failed, will retry", "id", cur.ID, "channel", cur.Channel, "attempt", cur.Attempts, "retry_at", next, "err", sendErr)
	})
}

// finishNotification re-reads the row inside a transaction so a concurrent cancel is not overwritten.
func (s *Service) finishNotification(id string, mutate func(*domain.Notification)) {
	err := s.st.Update(func(tx *store.Tx) error {
		cur, ok := tx.Notification(id)
		if !ok || cur.Status != domain.NotifPending {
			return nil
		}
		mutate(&cur)
		tx.PutNotification(cur)
		return nil
	})
	if err != nil {
		s.log.Error("could not record notification result", "id", id, "err", err)
	}
}

// ---------- reconciler: lost callbacks ----------

// ReconcileTick asks Safaricom about STK prompts whose callback never arrived.
// Callbacks DO get lost in the real world (your server was down, a proxy
// dropped it); without this a customer could pay and the invoice stay unpaid.
func (s *Service) ReconcileTick(ctx context.Context) {
	if s.payer == nil {
		return
	}
	now := s.now()
	var stale []domain.Attempt
	_ = s.st.View(func(r store.Reader) error {
		for _, a := range r.Attempts() {
			if (a.Status == domain.AttemptPending || a.Status == domain.AttemptInitiating) && now.Sub(a.CreatedAt) >= s.cfg.ReconcileAfter {
				stale = append(stale, a)
			}
		}
		return nil
	})

	for _, a := range stale {
		if ctx.Err() != nil {
			return
		}
		if a.CheckoutRequestID == "" { // we never got an answer from Safaricom: the prompt was never sent
			s.expire(a, domain.AttemptFailed, "prompt was never sent")
			continue
		}
		qctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		res, err := s.payer.STKQuery(qctx, a.CheckoutRequestID)
		cancel()
		switch {
		case errors.Is(err, mpesa.ErrStillProcessing):
			if now.Sub(a.CreatedAt) > s.cfg.AttemptTimeout {
				s.expire(a, domain.AttemptTimeout, "no answer from customer")
			}
		case err != nil:
			s.log.Warn("STK query failed", "checkout_id", a.CheckoutRequestID, "err", err)
		default:
			s.log.Info("recovered STK result via query", "checkout_id", a.CheckoutRequestID, "code", res.ResultCode)
			if e := s.settleSTK(settle{CheckoutID: a.CheckoutRequestID, Success: res.ResultCode == "0",
				Code: res.ResultCode, Desc: res.ResultDesc}); e != nil {
				s.log.Error("settling queried result failed", "err", e)
			}
		}
	}
}

func (s *Service) expire(a domain.Attempt, status domain.AttemptStatus, why string) {
	_ = s.st.Update(func(tx *store.Tx) error {
		cur, ok := tx.Attempt(a.ID)
		if !ok || (cur.Status != domain.AttemptPending && cur.Status != domain.AttemptInitiating) {
			return nil
		}
		cur.Status, cur.ResultDesc, cur.UpdatedAt = status, why, s.now()
		tx.PutAttempt(cur)
		return nil
	})
}
