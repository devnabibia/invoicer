// Package store is a small embedded, transactional store: all data lives in
// memory and every committed transaction is appended (and fsynced) to a
// journal as ONE line, so a transaction is all-or-nothing even across crashes.
// A snapshot file bounds journal growth and startup time.
//
// It is meant for a single-process, small-business workload (thousands of
// invoices). The Reader interface is what the services depend on, so a SQL
// implementation can replace it later.
package store

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/example/invoicer/internal/domain"
)

type Reader interface {
	Invoice(id string) (domain.Invoice, bool)
	InvoiceByToken(token string) (domain.Invoice, bool)
	InvoiceByNumber(number string) (domain.Invoice, bool)
	InvoiceByIdempotencyKey(key string) (domain.Invoice, bool)
	Invoices() []domain.Invoice
	Reminders() []domain.Reminder
	Payments() []domain.Payment
	PaymentByRef(method, ref string) (domain.Payment, bool)
	Payment(id string) (domain.Payment, bool)
	Attempt(id string) (domain.Attempt, bool)
	AttemptByCheckout(checkoutID string) (domain.Attempt, bool)
	Attempts() []domain.Attempt
	Notification(id string) (domain.Notification, bool)
	NotificationByDedupKey(key string) (domain.Notification, bool)
	Notifications() []domain.Notification
	RecurringInvoices() []domain.RecurringInvoice
	RecurringInvoice(id string) (domain.RecurringInvoice, bool)
}

type Store struct {
	mu     sync.RWMutex
	dir    string
	f      *os.File
	seq    int64 // sequence number of the last committed record
	size   int64 // journal size in bytes
	broken error // set when a journal write fails: the store then refuses writes (fail-stop)

	invoices  map[string]domain.Invoice
	reminders map[string]domain.Reminder
	payments  map[string]domain.Payment
	attempts  map[string]domain.Attempt
	notifs    map[string]domain.Notification
	recurring map[string]domain.RecurringInvoice
	invSeq    int64

	byNumber, byToken, byIdem, payRef, attemptByCheckout, notifByDedup map[string]string
}

type op struct {
	K string          `json:"k"`
	V json.RawMessage `json:"v"`
}

type record struct {
	Seq int64 `json:"seq"`
	Ops []op  `json:"ops"`
}

type snapshot struct {
	Seq       int64                     `json:"seq"`
	InvSeq    int64                     `json:"inv_seq"`
	Invoices  []domain.Invoice          `json:"invoices"`
	Reminders []domain.Reminder         `json:"reminders"`
	Payments  []domain.Payment          `json:"payments"`
	Attempts  []domain.Attempt          `json:"attempts"`
	Notifs    []domain.Notification     `json:"notifications"`
	Recurring []domain.RecurringInvoice `json:"recurring_invoices,omitempty"`
}

const (
	journalName  = "journal.log"
	snapshotName = "snapshot.json"
	// Compact on startup once the journal grows past this.
	compactThreshold = 4 << 20
)

// Open loads the snapshot, replays the journal (repairing a torn final line
// left by a crash) and returns a store ready for use.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{
		dir:      dir,
		invoices: map[string]domain.Invoice{}, reminders: map[string]domain.Reminder{},
		payments: map[string]domain.Payment{}, attempts: map[string]domain.Attempt{},
		notifs: map[string]domain.Notification{}, recurring: map[string]domain.RecurringInvoice{},
		byNumber: map[string]string{}, byToken: map[string]string{}, byIdem: map[string]string{},
		payRef: map[string]string{}, attemptByCheckout: map[string]string{}, notifByDedup: map[string]string{},
	}
	if err := s.loadSnapshot(); err != nil {
		return nil, err
	}
	if err := s.replayJournal(); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, journalName), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	s.f = f
	if s.size > compactThreshold {
		if err := s.Compact(); err != nil {
			slog.Warn("startup compaction failed", "err", err)
		}
	}
	return s, nil
}

func (s *Store) loadSnapshot() error {
	b, err := os.ReadFile(filepath.Join(s.dir, snapshotName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var snap snapshot
	if err := json.Unmarshal(b, &snap); err != nil {
		return fmt.Errorf("snapshot is corrupt: %w", err)
	}
	s.seq, s.invSeq = snap.Seq, snap.InvSeq
	for _, v := range snap.Invoices {
		s.putInvoice(v)
	}
	for _, v := range snap.Reminders {
		s.reminders[v.ID] = v
	}
	for _, v := range snap.Payments {
		s.putPayment(v)
	}
	for _, v := range snap.Attempts {
		s.putAttempt(v)
	}
	for _, v := range snap.Notifs {
		s.putNotif(v)
	}
	for _, v := range snap.Recurring {
		s.recurring[v.ID] = v
	}
	return nil
}

func (s *Store) replayJournal() error {
	path := filepath.Join(s.dir, journalName)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()

	br := bufio.NewReaderSize(f, 1<<20)
	var good int64
	for {
		line, rerr := br.ReadBytes('\n')
		complete := len(line) > 0 && line[len(line)-1] == '\n'
		if complete {
			var rec record
			if err := json.Unmarshal(line, &rec); err != nil {
				if _, perr := br.Peek(1); perr == io.EOF { // damaged LAST line: a torn write
					slog.Warn("journal: dropping damaged final record", "offset", good)
					break
				}
				return fmt.Errorf("journal corrupted at byte %d: %w", good, err)
			}
			if rec.Seq > s.seq {
				for _, o := range rec.Ops {
					if err := s.applyOp(o); err != nil {
						return fmt.Errorf("journal record %d: %w", rec.Seq, err)
					}
				}
				s.seq = rec.Seq
			}
			good += int64(len(line))
		} else if len(line) > 0 {
			slog.Warn("journal: dropping torn final record", "offset", good, "bytes", len(line))
		}
		if rerr != nil {
			if rerr != io.EOF {
				return rerr
			}
			break
		}
	}
	s.size = good
	return f.Truncate(good)
}

func (s *Store) applyOp(o op) error {
	switch o.K {
	case "invoice":
		var v domain.Invoice
		if err := json.Unmarshal(o.V, &v); err != nil {
			return err
		}
		s.putInvoice(v)
	case "reminder":
		var v domain.Reminder
		if err := json.Unmarshal(o.V, &v); err != nil {
			return err
		}
		s.reminders[v.ID] = v
	case "payment":
		var v domain.Payment
		if err := json.Unmarshal(o.V, &v); err != nil {
			return err
		}
		s.putPayment(v)
	case "attempt":
		var v domain.Attempt
		if err := json.Unmarshal(o.V, &v); err != nil {
			return err
		}
		s.putAttempt(v)
	case "recurring":
		var v domain.RecurringInvoice
		if err := json.Unmarshal(o.V, &v); err != nil {
			return err
		}
		s.recurring[v.ID] = v
	case "notif":
		var v domain.Notification
		if err := json.Unmarshal(o.V, &v); err != nil {
			return err
		}
		s.putNotif(v)
	case "invseq":
		var n int64
		if err := json.Unmarshal(o.V, &n); err != nil {
			return err
		}
		if n > s.invSeq {
			s.invSeq = n
		}
	default:
		return fmt.Errorf("unknown op %q", o.K)
	}
	return nil
}

// put* keep the secondary indexes in step with the primary maps.
func (s *Store) putInvoice(v domain.Invoice) {
	s.invoices[v.ID] = v
	s.byNumber[v.Number] = v.ID
	s.byToken[v.Token] = v.ID
	if v.IdempotencyKey != "" {
		s.byIdem[v.IdempotencyKey] = v.ID
	}
}

func payKey(method, ref string) string { return method + "|" + ref }

func (s *Store) putPayment(v domain.Payment) {
	s.payments[v.ID] = v
	if v.Reference != "" {
		s.payRef[payKey(v.Method, v.Reference)] = v.ID
	}
}

func (s *Store) putAttempt(v domain.Attempt) {
	s.attempts[v.ID] = v
	if v.CheckoutRequestID != "" {
		s.attemptByCheckout[v.CheckoutRequestID] = v.ID
	}
}

func (s *Store) putNotif(v domain.Notification) {
	s.notifs[v.ID] = v
	s.notifByDedup[v.DedupKey] = v.ID
}

// ---------- transactions ----------

// Tx is a read-your-writes transaction. Nothing becomes visible to other
// goroutines, or durable, until Update's callback returns nil and the journal
// write succeeds.
type Tx struct {
	s         *Store
	invoices  map[string]domain.Invoice
	reminders map[string]domain.Reminder
	payments  map[string]domain.Payment
	attempts  map[string]domain.Attempt
	notifs    map[string]domain.Notification
	recurring map[string]domain.RecurringInvoice
	invSeq    int64
	seqUsed   bool
}

func (s *Store) newTx() *Tx {
	return &Tx{
		s: s, invoices: map[string]domain.Invoice{}, reminders: map[string]domain.Reminder{},
		payments: map[string]domain.Payment{}, attempts: map[string]domain.Attempt{},
		notifs: map[string]domain.Notification{}, recurring: map[string]domain.RecurringInvoice{}, invSeq: s.invSeq,
	}
}

// Update runs fn atomically under the write lock.
func (s *Store) Update(fn func(tx *Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.broken != nil {
		return s.broken
	}
	tx := s.newTx()
	if err := fn(tx); err != nil {
		return err
	}
	return s.commit(tx)
}

// View runs fn against a consistent read-only view. fn must not call Update.
func (s *Store) View(fn func(r Reader) error) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return fn(s.newTx())
}

func sortedKeys[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func marshalOps[T any](kind string, m map[string]T, ops *[]op) error {
	for _, k := range sortedKeys(m) {
		b, err := json.Marshal(m[k])
		if err != nil {
			return err
		}
		*ops = append(*ops, op{K: kind, V: b})
	}
	return nil
}

func (s *Store) commit(tx *Tx) error {
	var ops []op
	for _, step := range []func() error{
		func() error { return marshalOps("invoice", tx.invoices, &ops) },
		func() error { return marshalOps("reminder", tx.reminders, &ops) },
		func() error { return marshalOps("payment", tx.payments, &ops) },
		func() error { return marshalOps("attempt", tx.attempts, &ops) },
		func() error { return marshalOps("notif", tx.notifs, &ops) },
		func() error { return marshalOps("recurring", tx.recurring, &ops) },
	} {
		if err := step(); err != nil {
			return err
		}
	}
	if tx.seqUsed {
		b, _ := json.Marshal(tx.invSeq)
		ops = append(ops, op{K: "invseq", V: b})
	}
	if len(ops) == 0 {
		return nil
	}

	rec := record{Seq: s.seq + 1, Ops: ops}
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	if _, err := s.f.Write(line); err != nil {
		s.broken = fmt.Errorf("store: journal write failed, refusing further writes: %w", err)
		return s.broken
	}
	if err := s.f.Sync(); err != nil {
		s.broken = fmt.Errorf("store: journal fsync failed, refusing further writes: %w", err)
		return s.broken
	}

	// Durable. Now make it visible.
	s.seq = rec.Seq
	s.size += int64(len(line))
	for _, v := range tx.invoices {
		s.putInvoice(v)
	}
	for k, v := range tx.reminders {
		s.reminders[k] = v
	}
	for _, v := range tx.payments {
		s.putPayment(v)
	}
	for _, v := range tx.attempts {
		s.putAttempt(v)
	}
	for _, v := range tx.notifs {
		s.putNotif(v)
	}
	for k, v := range tx.recurring {
		s.recurring[k] = v
	}
	if tx.seqUsed {
		s.invSeq = tx.invSeq
	}
	return nil
}

// Compact writes a snapshot of everything and empties the journal.
func (s *Store) Compact() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.broken != nil {
		return s.broken
	}
	snap := snapshot{Seq: s.seq, InvSeq: s.invSeq}
	for _, v := range s.invoices {
		snap.Invoices = append(snap.Invoices, v)
	}
	for _, v := range s.reminders {
		snap.Reminders = append(snap.Reminders, v)
	}
	for _, v := range s.payments {
		snap.Payments = append(snap.Payments, v)
	}
	for _, v := range s.attempts {
		snap.Attempts = append(snap.Attempts, v)
	}
	for _, v := range s.notifs {
		snap.Notifs = append(snap.Notifs, v)
	}
	for _, v := range s.recurring {
		snap.Recurring = append(snap.Recurring, v)
	}
	b, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, snapshotName+".tmp")
	if err := writeFileSync(tmp, b); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(s.dir, snapshotName)); err != nil {
		return err
	}
	// If we crash right here the old journal is replayed on top of the new
	// snapshot, but records with seq <= snapshot.seq are skipped. Safe.
	s.f.Close()
	f, err := os.OpenFile(filepath.Join(s.dir, journalName), os.O_WRONLY|os.O_TRUNC|os.O_CREATE, 0o600)
	if err != nil {
		s.broken = fmt.Errorf("store: cannot reopen journal after compaction: %w", err)
		return s.broken
	}
	s.f, s.size = f, 0
	return nil
}

func (s *Store) JournalSize() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.size
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil {
		return nil
	}
	err := s.f.Sync()
	if cerr := s.f.Close(); err == nil {
		err = cerr
	}
	s.f = nil
	s.broken = errors.New("store: closed")
	return err
}

func writeFileSync(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// ---------- Tx: writes ----------

func (t *Tx) PutInvoice(v domain.Invoice)           { t.invoices[v.ID] = v }
func (t *Tx) PutReminder(v domain.Reminder)         { t.reminders[v.ID] = v }
func (t *Tx) PutPayment(v domain.Payment)           { t.payments[v.ID] = v }
func (t *Tx) PutAttempt(v domain.Attempt)           { t.attempts[v.ID] = v }
func (t *Tx) PutNotification(v domain.Notification) { t.notifs[v.ID] = v }
func (t *Tx) PutRecurringInvoice(v domain.RecurringInvoice) {
	t.recurring[v.ID] = v
}

// NextInvoiceNumber returns INV-0001, INV-0002 ... Gap-free unless a transaction aborts.
func (t *Tx) NextInvoiceNumber() string {
	t.invSeq++
	t.seqUsed = true
	return fmt.Sprintf("INV-%04d", t.invSeq)
}

// ---------- Tx: reads (overlay first, then committed state) ----------

func (t *Tx) Invoice(id string) (domain.Invoice, bool) {
	if v, ok := t.invoices[id]; ok {
		return v, true
	}
	v, ok := t.s.invoices[id]
	return v, ok
}

func (t *Tx) invoiceBy(match func(domain.Invoice) bool, idx map[string]string, key string) (domain.Invoice, bool) {
	for _, v := range t.invoices {
		if match(v) {
			return v, true
		}
	}
	if id, ok := idx[key]; ok {
		return t.Invoice(id)
	}
	return domain.Invoice{}, false
}

func (t *Tx) InvoiceByToken(token string) (domain.Invoice, bool) {
	return t.invoiceBy(func(v domain.Invoice) bool { return v.Token == token }, t.s.byToken, token)
}

func (t *Tx) InvoiceByNumber(n string) (domain.Invoice, bool) {
	return t.invoiceBy(func(v domain.Invoice) bool { return v.Number == n }, t.s.byNumber, n)
}

func (t *Tx) InvoiceByIdempotencyKey(k string) (domain.Invoice, bool) {
	if k == "" {
		return domain.Invoice{}, false
	}
	return t.invoiceBy(func(v domain.Invoice) bool { return v.IdempotencyKey == k }, t.s.byIdem, k)
}

func merged[T any](base, over map[string]T) []T {
	out := make([]T, 0, len(base)+len(over))
	for k, v := range base {
		if o, ok := over[k]; ok {
			out = append(out, o)
		} else {
			out = append(out, v)
		}
	}
	for k, v := range over {
		if _, ok := base[k]; !ok {
			out = append(out, v)
		}
	}
	return out
}

func (t *Tx) Invoices() []domain.Invoice           { return merged(t.s.invoices, t.invoices) }
func (t *Tx) Reminders() []domain.Reminder         { return merged(t.s.reminders, t.reminders) }
func (t *Tx) Payments() []domain.Payment           { return merged(t.s.payments, t.payments) }
func (t *Tx) Attempts() []domain.Attempt           { return merged(t.s.attempts, t.attempts) }
func (t *Tx) Notifications() []domain.Notification { return merged(t.s.notifs, t.notifs) }
func (t *Tx) RecurringInvoices() []domain.RecurringInvoice {
	return merged(t.s.recurring, t.recurring)
}

func (t *Tx) RecurringInvoice(id string) (domain.RecurringInvoice, bool) {
	if v, ok := t.recurring[id]; ok {
		return v, true
	}
	v, ok := t.s.recurring[id]
	return v, ok
}

func (t *Tx) Payment(id string) (domain.Payment, bool) {
	if v, ok := t.payments[id]; ok {
		return v, true
	}
	v, ok := t.s.payments[id]
	return v, ok
}

func (t *Tx) PaymentByRef(method, ref string) (domain.Payment, bool) {
	if ref == "" {
		return domain.Payment{}, false
	}
	for _, v := range t.payments {
		if v.Method == method && v.Reference == ref {
			return v, true
		}
	}
	if id, ok := t.s.payRef[payKey(method, ref)]; ok {
		return t.Payment(id)
	}
	return domain.Payment{}, false
}

func (t *Tx) Attempt(id string) (domain.Attempt, bool) {
	if v, ok := t.attempts[id]; ok {
		return v, true
	}
	v, ok := t.s.attempts[id]
	return v, ok
}

func (t *Tx) AttemptByCheckout(cid string) (domain.Attempt, bool) {
	if cid == "" {
		return domain.Attempt{}, false
	}
	for _, v := range t.attempts {
		if v.CheckoutRequestID == cid {
			return v, true
		}
	}
	if id, ok := t.s.attemptByCheckout[cid]; ok {
		return t.Attempt(id)
	}
	return domain.Attempt{}, false
}

func (t *Tx) Notification(id string) (domain.Notification, bool) {
	if v, ok := t.notifs[id]; ok {
		return v, true
	}
	v, ok := t.s.notifs[id]
	return v, ok
}

func (t *Tx) NotificationByDedupKey(key string) (domain.Notification, bool) {
	for _, v := range t.notifs {
		if v.DedupKey == key {
			return v, true
		}
	}
	if id, ok := t.s.notifByDedup[key]; ok {
		return t.Notification(id)
	}
	return domain.Notification{}, false
}
