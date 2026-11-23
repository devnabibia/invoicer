package service

import (
	"fmt"
	"strings"
	"time"

	"github.com/example/invoicer/internal/domain"
)

func firstName(full string) string {
	if f := strings.Fields(full); len(f) > 0 {
		return f[0]
	}
	return "there"
}

// reminderMessage describes the invoice's state AT SEND TIME ("due today", "5 days overdue"),
// not at scheduling time, so a late-delivered reminder is never misleading.
func (s *Service) reminderMessage(inv domain.Invoice, now time.Time) func(channel string) (string, string) {
	bal := domain.FormatMoney(inv.BalanceMinor(), inv.Currency)
	link := s.PayURL(inv)
	over := domain.DaysOverdue(inv.DueDate, now, s.cfg.Loc)

	var when, subjectTail string
	switch {
	case over > 0:
		plural := "s"
		if over == 1 {
			plural = ""
		}
		when = fmt.Sprintf("was due on %s and is %d day%s overdue", inv.DueDate, over, plural)
		subjectTail = fmt.Sprintf("OVERDUE by %d day%s", over, plural)
	case over == 0:
		when, subjectTail = "is due today", "due today"
	default:
		when, subjectTail = "is due on "+inv.DueDate, "due "+inv.DueDate
	}

	return func(channel string) (string, string) {
		if channel == domain.ChannelSMS {
			return "", fmt.Sprintf("%s: Hi %s, invoice %s for %s %s. Pay securely: %s",
				s.cfg.BusinessName, firstName(inv.Customer.Name), inv.Number, bal, when, link)
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Hi %s,\n\nThis is a reminder that invoice %s from %s for %s %s.\n\n",
			firstName(inv.Customer.Name), inv.Number, s.cfg.BusinessName, bal, when)
		for _, it := range inv.Items {
			fmt.Fprintf(&b, "  - %s x%d  %s\n", it.Description, it.Quantity, domain.FormatMoney(it.Quantity*it.UnitPriceMinor, inv.Currency))
		}
		fmt.Fprintf(&b, "\nPay with M-Pesa or view the invoice: %s\n", link)
		fmt.Fprintf(&b, "Paybill customers: use account number %s.\n\nThank you,\n%s\n", inv.Number, s.cfg.BusinessName)
		return fmt.Sprintf("Invoice %s from %s: %s", inv.Number, s.cfg.BusinessName, subjectTail), b.String()
	}
}

func (s *Service) receiptMessage(inv domain.Invoice, p domain.Payment) func(channel string) (string, string) {
	paid := domain.FormatMoney(p.AmountMinor, inv.Currency)
	var tail string
	if inv.Status == domain.StatusPaid {
		tail = "Invoice paid in full. Thank you!"
	} else {
		tail = "Balance remaining: " + domain.FormatMoney(inv.BalanceMinor(), inv.Currency) + "."
	}
	ref := ""
	if p.Reference != "" && !strings.HasPrefix(p.Reference, "stkq:") {
		ref = " Ref " + p.Reference + "."
	}
	return func(channel string) (string, string) {
		line := fmt.Sprintf("%s: Received %s for invoice %s.%s %s", s.cfg.BusinessName, paid, inv.Number, ref, tail)
		if channel == domain.ChannelSMS {
			return "", line
		}
		return fmt.Sprintf("Payment received for invoice %s", inv.Number),
			fmt.Sprintf("Hi %s,\n\n%s\n\nThank you,\n%s\n", firstName(inv.Customer.Name), line, s.cfg.BusinessName)
	}
}
