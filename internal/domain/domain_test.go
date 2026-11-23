package domain

import (
	"errors"
	"strings"
	"testing"
	"time"
)

var nairobi = time.FixedZone("EAT", 3*3600)

func TestNormalizePhone(t *testing.T) {
	good := map[string]string{
		"0712345678": "254712345678", "0112345678": "254112345678", "+254 712 345 678": "254712345678",
		"254712345678": "254712345678", "712345678": "254712345678", "(0712)-345-678": "254712345678",
	}
	for in, want := range good {
		if got, err := NormalizePhone(in); err != nil || got != want {
			t.Errorf("%q -> %q, %v (want %q)", in, got, err, want)
		}
	}
	for _, in := range []string{"", "12345", "0812345678", "25471234567", "abc", "+1 415 555 0100", "07123456789"} {
		if got, err := NormalizePhone(in); err == nil {
			t.Errorf("%q should be rejected, got %q", in, got)
		}
	}
}

func TestFormatMoney(t *testing.T) {
	for minor, want := range map[int64]string{0: "KES 0", 150000: "KES 1,500", 123456789: "KES 1,234,567.89", 50: "KES 0.50", -250000: "KES -2,500"} {
		if got := FormatMoney(minor, "KES"); got != want {
			t.Errorf("%d -> %q want %q", minor, got, want)
		}
	}
}

func TestReminderPlanAndOverdue(t *testing.T) {
	plan, err := ReminderPlan("2026-12-10", []int{-3, 0, 7}, nairobi, 9)
	if err != nil || len(plan) != 3 {
		t.Fatal(plan, err)
	}
	want := []struct {
		kind, at string
	}{{"before_due", "2026-12-07 09:00"}, {"on_due", "2026-12-10 09:00"}, {"overdue", "2026-12-17 09:00"}}
	for i, w := range want {
		if plan[i].Kind != w.kind || plan[i].At.In(nairobi).Format("2006-01-02 15:04") != w.at {
			t.Errorf("plan[%d] = %s %s, want %s %s", i, plan[i].Kind, plan[i].At.In(nairobi).Format("2006-01-02 15:04"), w.kind, w.at)
		}
	}
	// 23:30 on the due date in Nairobi is still "not overdue"; 00:30 next day is 1 day overdue.
	if n := DaysOverdue("2026-12-10", time.Date(2026, 12, 10, 23, 30, 0, 0, nairobi), nairobi); n != 0 {
		t.Errorf("same day: %d", n)
	}
	if n := DaysOverdue("2026-12-10", time.Date(2026, 12, 11, 0, 30, 0, 0, nairobi), nairobi); n != 1 {
		t.Errorf("next day: %d", n)
	}
}

func TestQuietHours(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 12, 10, h, m, 0, 0, nairobi) }
	cases := []struct {
		in   time.Time
		want string
	}{
		{at(9, 0), "2026-12-10 09:00"}, {at(20, 59), "2026-12-10 20:59"}, {at(7, 0), "2026-12-10 07:00"},
		{at(21, 0), "2026-12-11 07:00"}, {at(23, 59), "2026-12-11 07:00"}, {at(3, 30), "2026-12-10 07:00"},
	}
	for _, c := range cases {
		if got := NextAllowedSend(c.in, nairobi, 21, 7).In(nairobi).Format("2006-01-02 15:04"); got != c.want {
			t.Errorf("%s -> %s want %s", c.in.Format("15:04"), got, c.want)
		}
	}
}

func TestInvoiceBalanceAndStatus(t *testing.T) {
	i := Invoice{TotalMinor: 1000, PaidMinor: 400, Status: StatusPartial, DueDate: "2026-12-01"}
	if i.BalanceMinor() != 600 || !i.Payable() {
		t.Fatal("partial invoice should be payable with balance 600")
	}
	if !i.Overdue(time.Date(2026, 12, 5, 12, 0, 0, 0, nairobi), nairobi) {
		t.Error("should be overdue")
	}
	i.PaidMinor, i.Status = 1500, StatusPaid
	if i.BalanceMinor() != 0 || i.Payable() || i.Overdue(time.Now(), nairobi) {
		t.Error("paid invoice must not be payable/overdue; overpayment gives balance 0")
	}
}

func TestCreateInputValidation(t *testing.T) {
	ok := func() CreateInput {
		return CreateInput{Customer: Customer{Name: "Jane", Phone: "0712 345 678"},
			Items: []Item{{Description: "Logo", Quantity: 2, UnitPriceMinor: 150000}}, DueDate: "2026-12-31"}
	}
	in := ok()
	total, err := in.Normalize("KES", nairobi)
	if err != nil || total != 300000 || in.Customer.Phone != "254712345678" || in.Currency != "KES" {
		t.Fatalf("%v %d %+v", err, total, in)
	}
	bad := map[string]func(*CreateInput){
		"no name":        func(c *CreateInput) { c.Customer.Name = " " },
		"no contact":     func(c *CreateInput) { c.Customer.Phone = "" },
		"bad phone":      func(c *CreateInput) { c.Customer.Phone = "123" },
		"bad email":      func(c *CreateInput) { c.Customer.Email = "not-an-email" },
		"no items":       func(c *CreateInput) { c.Items = nil },
		"zero qty":       func(c *CreateInput) { c.Items[0].Quantity = 0 },
		"negative price": func(c *CreateInput) { c.Items[0].UnitPriceMinor = -1 },
		"zero total":     func(c *CreateInput) { c.Items[0].UnitPriceMinor = 0 },
		"cents in KES":   func(c *CreateInput) { c.Items[0].Quantity, c.Items[0].UnitPriceMinor = 1, 150050 },
		"bad date":       func(c *CreateInput) { c.DueDate = "31/12/2026" },
		"long notes":     func(c *CreateInput) { c.Notes = strings.Repeat("x", 501) },
		"huge price":     func(c *CreateInput) { c.Items[0].UnitPriceMinor = 1 << 50 },
	}
	for name, mutate := range bad {
		in := ok()
		mutate(&in)
		if _, err := in.Normalize("KES", nairobi); !errors.Is(err, ErrValidation) {
			t.Errorf("%s: want validation error, got %v", name, err)
		}
	}
	usd := ok()
	usd.Currency, usd.Items[0].UnitPriceMinor = "usd", 1050
	if _, err := usd.Normalize("KES", nairobi); err != nil {
		t.Errorf("non-KES currencies may have cents: %v", err)
	}
}
