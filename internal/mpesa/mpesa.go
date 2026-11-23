// Package mpesa is a client for Safaricom's Daraja API (STK Push + STK Push
// Query) plus parsers for the callbacks Safaricom sends back (STK result and
// Paybill/C2B confirmation).
package mpesa

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	SandboxURL = "https://sandbox.safaricom.co.ke"
	LiveURL    = "https://api.safaricom.co.ke"
)

var eat = time.FixedZone("EAT", 3*3600)

// Flex decodes a JSON value that Safaricom sometimes sends as a string and
// sometimes as a number (ResultCode, TransAmount ...).
type Flex string

func (f *Flex) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "null" {
		*f = ""
		return nil
	}
	*f = Flex(strings.Trim(s, `"`))
	return nil
}

// ErrStillProcessing is returned by STKQuery while the customer has not yet answered the prompt.
var ErrStillProcessing = errors.New("mpesa: transaction is still being processed")

type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("mpesa: HTTP %d: %s (%s)", e.Status, e.Message, e.Code)
}

type Config struct {
	BaseURL        string
	ConsumerKey    string
	ConsumerSecret string
	Shortcode      string
	Passkey        string
	HTTP           *http.Client
}

type Client struct {
	cfg Config
	mu  sync.Mutex
	tok string
	exp time.Time
}

func NewClient(cfg Config) *Client {
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 20 * time.Second}
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	return &Client{cfg: cfg}
}

func (c *Client) token(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tok != "" && time.Now().Before(c.exp) {
		return c.tok, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.BaseURL+"/oauth/v1/generate?grant_type=client_credentials", nil)
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(c.cfg.ConsumerKey, c.cfg.ConsumerSecret)
	body, status, err := c.do(req)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", parseAPIError(status, body)
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   Flex   `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.AccessToken == "" {
		return "", fmt.Errorf("mpesa: unexpected OAuth response: %.200s", body)
	}
	secs, _ := strconv.Atoi(string(out.ExpiresIn))
	if secs <= 60 {
		secs = 60
	}
	c.tok, c.exp = out.AccessToken, time.Now().Add(time.Duration(secs-60)*time.Second)
	return c.tok, nil
}

func (c *Client) do(req *http.Request) ([]byte, int, error) {
	resp, err := c.cfg.HTTP.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return b, resp.StatusCode, err
}

func parseAPIError(status int, body []byte) error {
	var e struct {
		ErrorCode    string `json:"errorCode"`
		ErrorMessage string `json:"errorMessage"`
	}
	_ = json.Unmarshal(body, &e)
	if e.ErrorMessage == "" {
		e.ErrorMessage = strings.TrimSpace(fmt.Sprintf("%.200s", body))
	}
	return &APIError{Status: status, Code: e.ErrorCode, Message: e.ErrorMessage}
}

func (c *Client) post(ctx context.Context, path string, payload any) ([]byte, int, error) {
	tok, err := c.token(ctx)
	if err != nil {
		return nil, 0, err
	}
	b, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.BaseURL+path, bytes.NewReader(b))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	return c.do(req)
}

func (c *Client) password(ts string) string {
	return base64.StdEncoding.EncodeToString([]byte(c.cfg.Shortcode + c.cfg.Passkey + ts))
}

type STKRequest struct {
	AmountShillings int64
	Phone           string // 2547XXXXXXXX
	AccountRef      string // shown to the customer; max 12 chars
	Description     string
	CallbackURL     string
}

type STKResponse struct {
	MerchantRequestID   string
	CheckoutRequestID   string
	ResponseDescription string
}

// STKPush asks Safaricom to pop a payment prompt on the customer's phone.
// It is deliberately NOT retried automatically: a retry could prompt twice.
func (c *Client) STKPush(ctx context.Context, r STKRequest) (STKResponse, error) {
	phone, err := strconv.ParseInt(r.Phone, 10, 64)
	if err != nil {
		return STKResponse{}, fmt.Errorf("mpesa: bad phone %q", r.Phone)
	}
	short, _ := strconv.ParseInt(c.cfg.Shortcode, 10, 64)
	ts := time.Now().In(eat).Format("20060102150405")
	body, status, err := c.post(ctx, "/mpesa/stkpush/v1/processrequest", map[string]any{
		"BusinessShortCode": short, "Password": c.password(ts), "Timestamp": ts,
		"TransactionType": "CustomerPayBillOnline", "Amount": r.AmountShillings,
		"PartyA": phone, "PartyB": short, "PhoneNumber": phone,
		"CallBackURL": r.CallbackURL, "AccountReference": r.AccountRef, "TransactionDesc": r.Description,
	})
	if err != nil {
		return STKResponse{}, err
	}
	if status != http.StatusOK {
		return STKResponse{}, parseAPIError(status, body)
	}
	var out struct {
		MerchantRequestID   string `json:"MerchantRequestID"`
		CheckoutRequestID   string `json:"CheckoutRequestID"`
		ResponseCode        Flex   `json:"ResponseCode"`
		ResponseDescription string `json:"ResponseDescription"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return STKResponse{}, fmt.Errorf("mpesa: unexpected STK response: %.200s", body)
	}
	if out.ResponseCode != "0" || out.CheckoutRequestID == "" {
		return STKResponse{}, &APIError{Status: status, Code: string(out.ResponseCode), Message: out.ResponseDescription}
	}
	return STKResponse{out.MerchantRequestID, out.CheckoutRequestID, out.ResponseDescription}, nil
}

type QueryResult struct {
	ResultCode string // "0" = paid
	ResultDesc string
}

// STKQuery asks Safaricom what happened to a prompt. It is how we recover from lost callbacks.
func (c *Client) STKQuery(ctx context.Context, checkoutID string) (QueryResult, error) {
	short, _ := strconv.ParseInt(c.cfg.Shortcode, 10, 64)
	ts := time.Now().In(eat).Format("20060102150405")
	body, status, err := c.post(ctx, "/mpesa/stkpushquery/v1/query", map[string]any{
		"BusinessShortCode": short, "Password": c.password(ts), "Timestamp": ts, "CheckoutRequestID": checkoutID,
	})
	if err != nil {
		return QueryResult{}, err
	}
	if status != http.StatusOK {
		apiErr := parseAPIError(status, body).(*APIError)
		if apiErr.Code == "500.001.1001" || strings.Contains(strings.ToLower(apiErr.Message), "being processed") {
			return QueryResult{}, ErrStillProcessing
		}
		return QueryResult{}, apiErr
	}
	var out struct {
		ResultCode Flex   `json:"ResultCode"`
		ResultDesc string `json:"ResultDesc"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.ResultCode == "" {
		return QueryResult{}, fmt.Errorf("mpesa: unexpected query response: %.200s", body)
	}
	return QueryResult{string(out.ResultCode), out.ResultDesc}, nil
}

// ---------- callbacks ----------

type STKCallback struct {
	MerchantRequestID string
	CheckoutRequestID string
	ResultCode        string // "0" = success
	ResultDesc        string
	AmountMinor       int64 // 0 when the payment failed
	Receipt           string
	Phone             string
	At                time.Time
}

func (c STKCallback) Success() bool { return c.ResultCode == "0" }

// ParseSTKCallback decodes the body Safaricom POSTs to your CallBackURL.
func ParseSTKCallback(body []byte) (STKCallback, error) {
	var raw struct {
		Body struct {
			Callback struct {
				MerchantRequestID string `json:"MerchantRequestID"`
				CheckoutRequestID string `json:"CheckoutRequestID"`
				ResultCode        Flex   `json:"ResultCode"`
				ResultDesc        string `json:"ResultDesc"`
				Metadata          struct {
					Item []struct {
						Name  string `json:"Name"`
						Value Flex   `json:"Value"`
					} `json:"Item"`
				} `json:"CallbackMetadata"`
			} `json:"stkCallback"`
		} `json:"Body"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return STKCallback{}, fmt.Errorf("mpesa: malformed STK callback: %w", err)
	}
	cb := raw.Body.Callback
	if cb.CheckoutRequestID == "" || cb.ResultCode == "" {
		return STKCallback{}, errors.New("mpesa: STK callback is missing CheckoutRequestID/ResultCode")
	}
	out := STKCallback{MerchantRequestID: cb.MerchantRequestID, CheckoutRequestID: cb.CheckoutRequestID,
		ResultCode: string(cb.ResultCode), ResultDesc: cb.ResultDesc}
	for _, it := range cb.Metadata.Item {
		v := string(it.Value)
		switch it.Name {
		case "Amount":
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return STKCallback{}, fmt.Errorf("mpesa: bad Amount %q", v)
			}
			out.AmountMinor = int64(math.Round(f * 100))
		case "MpesaReceiptNumber":
			out.Receipt = v
		case "PhoneNumber":
			out.Phone = v
		case "TransactionDate":
			if t, err := time.ParseInLocation("20060102150405", v, eat); err == nil {
				out.At = t
			}
		}
	}
	return out, nil
}

// C2BConfirmation is what Safaricom sends when a customer pays your Paybill/Till directly.
type C2BConfirmation struct {
	TransactionType string `json:"TransactionType"`
	TransID         string `json:"TransID"`
	TransTime       string `json:"TransTime"`
	TransAmount     Flex   `json:"TransAmount"`
	ShortCode       Flex   `json:"BusinessShortCode"`
	BillRefNumber   string `json:"BillRefNumber"` // the account number the customer typed: we ask for the invoice number
	MSISDN          string `json:"MSISDN"`
	FirstName       string `json:"FirstName"`
}

func ParseC2B(body []byte) (C2BConfirmation, error) {
	var c C2BConfirmation
	if err := json.Unmarshal(body, &c); err != nil {
		return c, fmt.Errorf("mpesa: malformed C2B payload: %w", err)
	}
	if c.TransID == "" {
		return c, errors.New("mpesa: C2B payload has no TransID")
	}
	return c, nil
}

func (c C2BConfirmation) AmountMinor() (int64, error) {
	f, err := strconv.ParseFloat(string(c.TransAmount), 64)
	if err != nil || f <= 0 || f > 1e9 {
		return 0, fmt.Errorf("mpesa: bad TransAmount %q", c.TransAmount)
	}
	return int64(math.Round(f * 100)), nil
}

func (c C2BConfirmation) Time() time.Time {
	if t, err := time.ParseInLocation("20060102150405", c.TransTime, eat); err == nil {
		return t
	}
	return time.Time{}
}
