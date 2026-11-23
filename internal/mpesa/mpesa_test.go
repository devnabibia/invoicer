package mpesa

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// Payload shapes follow Safaricom's Daraja documentation.
const successCallback = `{"Body":{"stkCallback":{"MerchantRequestID":"29115-34620561-1","CheckoutRequestID":"ws_CO_191220191020363925","ResultCode":0,"ResultDesc":"The service request is processed successfully.","CallbackMetadata":{"Item":[{"Name":"Amount","Value":1.00},{"Name":"MpesaReceiptNumber","Value":"NLJ7RT61SV"},{"Name":"TransactionDate","Value":20191219102115},{"Name":"PhoneNumber","Value":254708374149}]}}}}`
const cancelledCallback = `{"Body":{"stkCallback":{"MerchantRequestID":"8555-67195-1","CheckoutRequestID":"ws_CO_27072017151044001","ResultCode":1032,"ResultDesc":"Request cancelled by user"}}}`

func TestParseSTKCallbackSuccess(t *testing.T) {
	cb, err := ParseSTKCallback([]byte(successCallback))
	if err != nil {
		t.Fatal(err)
	}
	if !cb.Success() || cb.CheckoutRequestID != "ws_CO_191220191020363925" || cb.Receipt != "NLJ7RT61SV" ||
		cb.AmountMinor != 100 || cb.Phone != "254708374149" {
		t.Fatalf("%+v", cb)
	}
	if got := cb.At.In(eat).Format("2006-01-02 15:04:05"); got != "2019-12-19 10:21:15" {
		t.Fatalf("time %s", got)
	}
}

func TestParseSTKCallbackFailureAndGarbage(t *testing.T) {
	cb, err := ParseSTKCallback([]byte(cancelledCallback))
	if err != nil || cb.Success() || cb.ResultCode != "1032" || cb.Receipt != "" || cb.AmountMinor != 0 {
		t.Fatalf("%+v %v", cb, err)
	}
	for _, bad := range []string{``, `{}`, `not json`, `{"Body":{"stkCallback":{"ResultCode":0}}}`} {
		if _, err := ParseSTKCallback([]byte(bad)); err == nil {
			t.Errorf("%q should fail", bad)
		}
	}
	if _, err := ParseSTKCallback([]byte(`{"Body":{"stkCallback":{"CheckoutRequestID":"x","ResultCode":0,"CallbackMetadata":{"Item":[{"Name":"Amount","Value":"abc"}]}}}}`)); err == nil {
		t.Error("non-numeric amount must be rejected")
	}
}

func TestParseC2B(t *testing.T) {
	c, err := ParseC2B([]byte(`{"TransactionType":"Pay Bill","TransID":"RKTQDM7W6S","TransTime":"20191122063845","TransAmount":"150.50","BusinessShortCode":"600638","BillRefNumber":"INV-0001","MSISDN":"254708374149","FirstName":"John"}`))
	if err != nil {
		t.Fatal(err)
	}
	if m, err := c.AmountMinor(); err != nil || m != 15050 || c.BillRefNumber != "INV-0001" {
		t.Fatalf("%+v %d %v", c, m, err)
	}
	if c.Time().In(eat).Hour() != 6 {
		t.Error("time not parsed")
	}
	n, _ := ParseC2B([]byte(`{"TransID":"X","TransAmount":20}`)) // numeric amount variant
	if m, _ := n.AmountMinor(); m != 2000 {
		t.Errorf("numeric TransAmount: %d", m)
	}
	if _, err := ParseC2B([]byte(`{"TransAmount":"5"}`)); err == nil {
		t.Error("missing TransID must fail")
	}
	bad := C2BConfirmation{TransAmount: "-5"}
	if _, err := bad.AmountMinor(); err == nil {
		t.Error("negative amount must fail")
	}
}

type cbRecorder struct {
	mu     sync.Mutex
	bodies [][]byte
	ch     chan struct{}
}

func newRecorder() (*cbRecorder, *httptest.Server) {
	r := &cbRecorder{ch: make(chan struct{}, 10)}
	return r, httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.bodies = append(r.bodies, b)
		r.mu.Unlock()
		r.ch <- struct{}{}
	}))
}

func newClient(t *testing.T, delay time.Duration) (*Client, *Simulator) {
	sim := NewSimulator(delay)
	srv := httptest.NewServer(sim.Handler())
	t.Cleanup(srv.Close)
	return NewClient(Config{BaseURL: srv.URL, ConsumerKey: "k", ConsumerSecret: "s", Shortcode: "174379", Passkey: "pk"}), sim
}

func TestClientAgainstSimulatorSuccess(t *testing.T) {
	c, sim := newClient(t, 10*time.Millisecond)
	rec, cbSrv := newRecorder()
	defer cbSrv.Close()

	resp, err := c.STKPush(context.Background(), STKRequest{AmountShillings: 1500, Phone: "254712345678", AccountRef: "INV-0001", Description: "Invoice", CallbackURL: cbSrv.URL})
	if err != nil || resp.CheckoutRequestID == "" {
		t.Fatalf("%+v %v", resp, err)
	}
	<-rec.ch
	cb, err := ParseSTKCallback(rec.bodies[0])
	if err != nil || !cb.Success() || cb.AmountMinor != 150000 || cb.Phone != "254712345678" || cb.CheckoutRequestID != resp.CheckoutRequestID {
		t.Fatalf("%+v %v", cb, err)
	}
	q, err := c.STKQuery(context.Background(), resp.CheckoutRequestID)
	if err != nil || q.ResultCode != "0" {
		t.Fatalf("%+v %v", q, err)
	}
	sim.Wait()
}

func TestSimulatorOutcomesAndLostCallback(t *testing.T) {
	c, sim := newClient(t, 10*time.Millisecond)
	rec, cbSrv := newRecorder()
	defer cbSrv.Close()
	push := func(phone string) string {
		r, err := c.STKPush(context.Background(), STKRequest{AmountShillings: 10, Phone: phone, AccountRef: "X", CallbackURL: cbSrv.URL})
		if err != nil {
			t.Fatal(err)
		}
		return r.CheckoutRequestID
	}

	cancelled := push("254700000000")
	<-rec.ch
	if cb, _ := ParseSTKCallback(rec.bodies[0]); cb.ResultCode != "1032" {
		t.Errorf("want cancelled, got %+v", cb)
	}

	lost := push("254712342222") // paid but callback never arrives
	sim.Wait()
	select {
	case <-rec.ch:
		if len(rec.bodies) > 1 {
			t.Error("lost-callback scenario delivered a callback")
		}
	default:
	}
	if q, err := c.STKQuery(context.Background(), lost); err != nil || q.ResultCode != "0" {
		t.Errorf("query must reveal the payment: %+v %v", q, err)
	}
	if q, _ := c.STKQuery(context.Background(), cancelled); q.ResultCode != "1032" {
		t.Errorf("query of cancelled: %+v", q)
	}
}

func TestStillProcessingAndAPIErrors(t *testing.T) {
	c, _ := newClient(t, 2*time.Second) // customer is slow
	rec, cbSrv := newRecorder()
	defer cbSrv.Close()
	r, err := c.STKPush(context.Background(), STKRequest{AmountShillings: 10, Phone: "254712345678", AccountRef: "X", CallbackURL: cbSrv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.STKQuery(context.Background(), r.CheckoutRequestID); !errors.Is(err, ErrStillProcessing) {
		t.Fatalf("want ErrStillProcessing, got %v", err)
	}
	_ = rec

	var apiErr *APIError
	if _, err := c.STKPush(context.Background(), STKRequest{AmountShillings: 0, Phone: "254712345678", CallbackURL: cbSrv.URL}); !errors.As(err, &apiErr) || apiErr.Status != 400 {
		t.Fatalf("want 400 APIError, got %v", err)
	}
	if _, err := c.STKPush(context.Background(), STKRequest{AmountShillings: 5, Phone: "12345", CallbackURL: cbSrv.URL}); err == nil {
		t.Fatal("bad phone must fail")
	}
}

func TestTokenIsCached(t *testing.T) {
	var hits int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/oauth/v1/generate" {
			hits++
			json.NewEncoder(w).Encode(map[string]string{"access_token": "t", "expires_in": "3599"})
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"ResponseCode": "0", "CheckoutRequestID": "c", "MerchantRequestID": "m"})
	}))
	defer srv.Close()
	c := NewClient(Config{BaseURL: srv.URL, ConsumerKey: "k", ConsumerSecret: "s", Shortcode: "1", Passkey: "p"})
	for i := 0; i < 3; i++ {
		if _, err := c.STKPush(context.Background(), STKRequest{AmountShillings: 1, Phone: "254712345678", CallbackURL: "http://x"}); err != nil {
			t.Fatal(err)
		}
	}
	if hits != 1 {
		t.Fatalf("OAuth called %d times, want 1", hits)
	}
}
