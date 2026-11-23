package mpesa

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Simulator is a stand-in for Safaricom's Daraja API so the whole payment
// flow can be exercised without credentials. The customer's "reaction" is
// chosen by the last four digits of the phone number:
//
//	0000  customer cancels the prompt        (ResultCode 1032)
//	1111  insufficient funds                 (ResultCode 1)
//	2222  paid, but the callback is LOST     (only STK Query reveals it)
//	3333  customer's phone unreachable       (ResultCode 1037)
//	other paid successfully
type Simulator struct {
	Delay  time.Duration // how long the "customer" takes to answer the prompt
	Client *http.Client

	mu     sync.Mutex
	pushes map[string]*simPush
	wg     sync.WaitGroup
}

type simPush struct {
	phone, callbackURL, merchantID, receipt string
	amount                                  int64
	resolved                                bool
	code, desc                              string
}

func NewSimulator(delay time.Duration) *Simulator {
	return &Simulator{Delay: delay, Client: &http.Client{Timeout: 10 * time.Second}, pushes: map[string]*simPush{}}
}

// Wait blocks until every scheduled callback has been delivered (or failed).
func (s *Simulator) Wait() { s.wg.Wait() }

func randID(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return strings.ToUpper(hex.EncodeToString(b))
}

func (s *Simulator) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /oauth/v1/generate", func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := r.BasicAuth(); !ok {
			writeJSON(w, 400, map[string]string{"errorCode": "400.008.01", "errorMessage": "Invalid Authentication passed"})
			return
		}
		writeJSON(w, 200, map[string]string{"access_token": "sim-" + randID(6), "expires_in": "3599"})
	})
	mux.HandleFunc("POST /mpesa/stkpush/v1/processrequest", s.handlePush)
	mux.HandleFunc("POST /mpesa/stkpushquery/v1/query", s.handleQuery)
	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Simulator) handlePush(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		writeJSON(w, 401, map[string]string{"errorCode": "404.001.03", "errorMessage": "Invalid Access Token"})
		return
	}
	var in struct {
		Amount      int64  `json:"Amount"`
		PhoneNumber int64  `json:"PhoneNumber"`
		CallBackURL string `json:"CallBackURL"`
		Password    string `json:"Password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Amount < 1 || in.CallBackURL == "" || in.Password == "" {
		writeJSON(w, 400, map[string]string{"errorCode": "400.002.02", "errorMessage": "Bad Request - Invalid Amount/CallBackURL"})
		return
	}
	phone := formatInt(in.PhoneNumber)
	if len(phone) != 12 || !strings.HasPrefix(phone, "254") {
		writeJSON(w, 400, map[string]string{"errorCode": "400.002.02", "errorMessage": "Bad Request - Invalid PhoneNumber"})
		return
	}
	p := &simPush{phone: phone, amount: in.Amount, callbackURL: in.CallBackURL,
		merchantID: "mr-" + randID(4), receipt: "SIM" + randID(4)}
	checkout := "ws_CO_" + time.Now().In(eat).Format("20060102150405") + randID(3)
	s.mu.Lock()
	s.pushes[checkout] = p
	s.mu.Unlock()

	s.wg.Add(1)
	go s.resolve(checkout, p)
	writeJSON(w, 200, map[string]string{
		"MerchantRequestID": p.merchantID, "CheckoutRequestID": checkout, "ResponseCode": "0",
		"ResponseDescription": "Success. Request accepted for processing", "CustomerMessage": "Success. Request accepted for processing",
	})
}

func formatInt(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func (s *Simulator) resolve(checkout string, p *simPush) {
	defer s.wg.Done()
	time.Sleep(s.Delay)

	code, desc, lost := "0", "The service request is processed successfully.", false
	switch {
	case strings.HasSuffix(p.phone, "0000"):
		code, desc = "1032", "Request cancelled by user"
	case strings.HasSuffix(p.phone, "1111"):
		code, desc = "1", "The balance is insufficient for the transaction"
	case strings.HasSuffix(p.phone, "2222"):
		lost = true
	case strings.HasSuffix(p.phone, "3333"):
		code, desc = "1037", "DS timeout user cannot be reached"
	}
	s.mu.Lock()
	p.resolved, p.code, p.desc = true, code, desc
	s.mu.Unlock()
	if lost {
		return
	}

	cb := map[string]any{"MerchantRequestID": p.merchantID, "CheckoutRequestID": checkout, "ResultCode": jsonCode(code), "ResultDesc": desc}
	if code == "0" {
		cb["CallbackMetadata"] = map[string]any{"Item": []map[string]any{
			{"Name": "Amount", "Value": float64(p.amount)},
			{"Name": "MpesaReceiptNumber", "Value": p.receipt},
			{"Name": "TransactionDate", "Value": json.Number(time.Now().In(eat).Format("20060102150405"))},
			{"Name": "PhoneNumber", "Value": json.Number(p.phone)},
		}}
	}
	b, _ := json.Marshal(map[string]any{"Body": map[string]any{"stkCallback": cb}})
	resp, err := s.Client.Post(p.callbackURL, "application/json", bytes.NewReader(b))
	if err == nil {
		resp.Body.Close()
	}
}

func jsonCode(c string) json.Number { return json.Number(c) }

func (s *Simulator) handleQuery(w http.ResponseWriter, r *http.Request) {
	var in struct {
		CheckoutRequestID string `json:"CheckoutRequestID"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	s.mu.Lock()
	p := s.pushes[in.CheckoutRequestID]
	var resolved bool
	var code, desc string
	if p != nil {
		resolved, code, desc = p.resolved, p.code, p.desc
	}
	s.mu.Unlock()
	switch {
	case p == nil:
		writeJSON(w, 404, map[string]string{"errorCode": "500.001.1001", "errorMessage": "Invalid CheckoutRequestID"})
	case !resolved:
		writeJSON(w, 500, map[string]string{"requestId": "sim", "errorCode": "500.001.1001", "errorMessage": "The transaction is being processed"})
	default:
		writeJSON(w, 200, map[string]string{
			"ResponseCode": "0", "ResponseDescription": "The service request has been accepted successfully",
			"MerchantRequestID": p.merchantID, "CheckoutRequestID": in.CheckoutRequestID,
			"ResultCode": code, "ResultDesc": desc,
		})
	}
}
