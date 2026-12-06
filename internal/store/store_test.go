package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/example/invoicer/internal/domain"
)

func inv(id, token string) domain.Invoice {
	return domain.Invoice{ID: id, Number: "INV-" + id, Token: token, Status: domain.StatusOpen, TotalMinor: 100, CreatedAt: time.Unix(0, 0).UTC()}
}

func mustUpdate(t *testing.T, s *Store, fn func(tx *Tx) error) {
	t.Helper()
	if err := s.Update(fn); err != nil {
		t.Fatal(err)
	}
}

func TestPersistenceAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	mustUpdate(t, s, func(tx *Tx) error {
		n := tx.NextInvoiceNumber()
		v := inv("a", "tok-a")
		v.Number, v.IdempotencyKey = n, "idem-1"
		tx.PutInvoice(v)
		tx.PutPayment(domain.Payment{ID: "p1", InvoiceID: "a", Method: "mpesa_stk", Reference: "RCPT1"})
		tx.PutAttempt(domain.Attempt{ID: "at1", CheckoutRequestID: "ws_CO_1"})
		tx.PutNotification(domain.Notification{ID: "n1", DedupKey: "dk1"})
		tx.PutRecurringInvoice(domain.RecurringInvoice{ID: "rec1", Frequency: "monthly", NextIssueDate: "2026-12-01", Active: true})
		return nil
	})
	s.Close()

	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	s2.View(func(r Reader) error {
		if v, ok := r.InvoiceByToken("tok-a"); !ok || v.Number != "INV-0001" {
			t.Errorf("invoice by token: %+v %v", v, ok)
		}
		if _, ok := r.InvoiceByIdempotencyKey("idem-1"); !ok {
			t.Error("idempotency index lost")
		}
		if _, ok := r.PaymentByRef("mpesa_stk", "RCPT1"); !ok {
			t.Error("payment ref index lost")
		}
		if _, ok := r.AttemptByCheckout("ws_CO_1"); !ok {
			t.Error("checkout index lost")
		}
		if _, ok := r.NotificationByDedupKey("dk1"); !ok {
			t.Error("dedup index lost")
		}
		if v, ok := r.RecurringInvoice("rec1"); !ok || v.Frequency != "monthly" || v.NextIssueDate != "2026-12-01" {
			t.Errorf("recurring schedule lost on reopen: %+v", v)
		}
		return nil
	})
	mustUpdate(t, s2, func(tx *Tx) error {
		if n := tx.NextInvoiceNumber(); n != "INV-0002" {
			t.Errorf("sequence did not survive restart: %s", n)
		}
		return nil
	})
}

func TestFailedTransactionLeavesNothingBehind(t *testing.T) {
	s, _ := Open(t.TempDir())
	defer s.Close()
	boom := errors.New("boom")
	err := s.Update(func(tx *Tx) error {
		tx.PutInvoice(inv("x", "tx"))
		tx.NextInvoiceNumber()
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	s.View(func(r Reader) error {
		if len(r.Invoices()) != 0 {
			t.Error("aborted transaction leaked an invoice")
		}
		return nil
	})
	mustUpdate(t, s, func(tx *Tx) error {
		if n := tx.NextInvoiceNumber(); n != "INV-0001" {
			t.Errorf("aborted tx consumed a number: %s", n)
		}
		return nil
	})
}

func TestReadYourWritesInsideTx(t *testing.T) {
	s, _ := Open(t.TempDir())
	defer s.Close()
	mustUpdate(t, s, func(tx *Tx) error {
		tx.PutInvoice(inv("a", "ta"))
		if _, ok := tx.InvoiceByToken("ta"); !ok {
			t.Error("tx cannot see its own new invoice by token")
		}
		v, _ := tx.Invoice("a")
		v.PaidMinor = 50
		tx.PutInvoice(v)
		if got := tx.Invoices(); len(got) != 1 || got[0].PaidMinor != 50 {
			t.Errorf("merged listing wrong: %+v", got)
		}
		return nil
	})
}

func TestTornTailIsRepaired(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir)
	mustUpdate(t, s, func(tx *Tx) error { tx.PutInvoice(inv("a", "ta")); return nil })
	mustUpdate(t, s, func(tx *Tx) error { tx.PutInvoice(inv("b", "tb")); return nil })
	s.Close()

	f, _ := os.OpenFile(filepath.Join(dir, journalName), os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(`{"seq":3,"ops":[{"k":"invoice","v":{"id":"c","numb`) // crash mid-write
	f.Close()

	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("open after torn write: %v", err)
	}
	s2.View(func(r Reader) error {
		if len(r.Invoices()) != 2 {
			t.Errorf("want 2 invoices, got %d", len(r.Invoices()))
		}
		return nil
	})
	mustUpdate(t, s2, func(tx *Tx) error { tx.PutInvoice(inv("d", "td")); return nil })
	s2.Close()

	s3, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	s3.View(func(r Reader) error {
		if _, ok := r.InvoiceByToken("td"); !ok || len(r.Invoices()) != 3 {
			t.Errorf("write after repair was lost: %d invoices", len(r.Invoices()))
		}
		return nil
	})
}

func TestCorruptionInTheMiddleIsFatal(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir)
	mustUpdate(t, s, func(tx *Tx) error { tx.PutInvoice(inv("a", "ta")); return nil })
	mustUpdate(t, s, func(tx *Tx) error { tx.PutInvoice(inv("b", "tb")); return nil })
	s.Close()
	p := filepath.Join(dir, journalName)
	b, _ := os.ReadFile(p)
	b[5] = '#' // damage the FIRST record, which is followed by valid data
	os.WriteFile(p, b, 0o600)
	if _, err := Open(dir); err == nil {
		t.Fatal("silently skipping mid-journal corruption would lose data; Open must fail")
	}
}

func TestCompactionKeepsEverythingAndShrinksJournal(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir)
	for i := 0; i < 50; i++ {
		mustUpdate(t, s, func(tx *Tx) error {
			v, ok := tx.Invoice("a")
			if !ok {
				v = inv("a", "ta")
			}
			v.PaidMinor++
			tx.PutInvoice(v)
			return nil
		})
	}
	before := s.JournalSize()
	if err := s.Compact(); err != nil {
		t.Fatal(err)
	}
	if s.JournalSize() != 0 || before == 0 {
		t.Fatalf("journal size before=%d after=%d", before, s.JournalSize())
	}
	mustUpdate(t, s, func(tx *Tx) error { tx.PutInvoice(inv("b", "tb")); return nil }) // post-compaction write
	s.Close()

	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	s2.View(func(r Reader) error {
		a, _ := r.Invoice("a")
		if a.PaidMinor != 50 || len(r.Invoices()) != 2 {
			t.Errorf("after compaction+reopen: a.paid=%d invoices=%d", a.PaidMinor, len(r.Invoices()))
		}
		return nil
	})
}

func TestStaleJournalAfterSnapshotIsIgnored(t *testing.T) {
	// Simulates a crash between "snapshot renamed" and "journal truncated":
	// the old journal is still there and must not be applied twice.
	dir := t.TempDir()
	s, _ := Open(dir)
	mustUpdate(t, s, func(tx *Tx) error {
		v := inv("a", "ta")
		v.PaidMinor = 10
		tx.PutInvoice(v)
		return nil
	})
	oldJournal, _ := os.ReadFile(filepath.Join(dir, journalName))
	s.Compact()
	mustUpdate(t, s, func(tx *Tx) error {
		v, _ := tx.Invoice("a")
		v.PaidMinor = 99
		tx.PutInvoice(v)
		return nil
	})
	s.Close()
	// Put the pre-compaction journal back in front of the newer record.
	cur, _ := os.ReadFile(filepath.Join(dir, journalName))
	os.WriteFile(filepath.Join(dir, journalName), append(oldJournal, cur...), 0o600)

	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	s2.View(func(r Reader) error {
		if a, _ := r.Invoice("a"); a.PaidMinor != 99 {
			t.Errorf("stale record overwrote newer state: paid=%d", a.PaidMinor)
		}
		return nil
	})
}
