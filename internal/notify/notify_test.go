package notify

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAfricasTalkingSuccessAndFailures(t *testing.T) {
	var gotForm map[string]string
	var gotKey string
	mode := "ok"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		gotForm = map[string]string{"username": r.PostForm.Get("username"), "to": r.PostForm.Get("to"), "message": r.PostForm.Get("message"), "from": r.PostForm.Get("from")}
		gotKey = r.Header.Get("apiKey")
		switch mode {
		case "ok":
			io.WriteString(w, `{"SMSMessageData":{"Message":"Sent to 1/1 Total Cost: KES 0.8000","Recipients":[{"statusCode":101,"number":"+254712345678","status":"Success","cost":"KES 0.8000"}]}}`)
		case "rejected":
			io.WriteString(w, `{"SMSMessageData":{"Message":"Sent to 0/1","Recipients":[{"statusCode":403,"number":"+254712345678","status":"InvalidPhoneNumber"}]}}`)
		case "empty":
			io.WriteString(w, `{"SMSMessageData":{"Message":"InvalidSenderId","Recipients":[]}}`)
		case "http":
			http.Error(w, "bad key", 401)
		}
	}))
	defer srv.Close()

	at := &AfricasTalking{Username: "acme", APIKey: "secret-key", SenderID: "ACME", BaseURL: srv.URL}
	if err := at.Send(context.Background(), Message{To: "254712345678", Body: "Hello"}); err != nil {
		t.Fatal(err)
	}
	if gotKey != "secret-key" || gotForm["to"] != "+254712345678" || gotForm["message"] != "Hello" || gotForm["username"] != "acme" || gotForm["from"] != "ACME" {
		t.Fatalf("%v key=%q", gotForm, gotKey)
	}
	for _, m := range []string{"rejected", "empty", "http"} {
		mode = m
		if err := at.Send(context.Background(), Message{To: "254712345678", Body: "x"}); err == nil {
			t.Errorf("%s: must be reported as a failure so the dispatcher retries", m)
		}
	}
}

// fakeSMTP is a minimal server that records the DATA section of one message.
func fakeSMTP(t *testing.T) (addr string, data func() string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var mu sync.Mutex
	var got string
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		r := bufio.NewReader(c)
		w := func(s string) { io.WriteString(c, s+"\r\n") }
		w("220 fake ESMTP")
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			cmd := strings.ToUpper(strings.TrimSpace(line))
			switch {
			case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
				w("250 fake")
			case strings.HasPrefix(cmd, "MAIL"), strings.HasPrefix(cmd, "RCPT"):
				w("250 OK")
			case cmd == "DATA":
				w("354 go ahead")
				var b strings.Builder
				for {
					l, _ := r.ReadString('\n')
					if l == ".\r\n" {
						break
					}
					b.WriteString(l)
				}
				mu.Lock()
				got = b.String()
				mu.Unlock()
				w("250 queued")
			case cmd == "QUIT":
				w("221 bye")
				return
			default:
				w("250 OK")
			}
		}
	}()
	return ln.Addr().String(), func() string { mu.Lock(); defer mu.Unlock(); return got }
}

func TestSMTPSendsWellFormedMessageAndBlocksHeaderInjection(t *testing.T) {
	addr, data := fakeSMTP(t)
	host, port, _ := net.SplitHostPort(addr)
	s := &SMTP{Host: host, Port: port, From: "billing@acme.example"}
	err := s.Send(context.Background(), Message{
		To:      "jane@example.com\r\nBcc: attacker@evil.example", // header injection attempt
		Subject: "Invoice INV-0001 — due soon\r\nX-Evil: 1",
		Body:    "Hi Jane,\r\nPay here.",
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for data() == "" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	msg := data()
	for _, want := range []string{"From: billing@acme.example", "Subject: =?utf-8?q?", "Content-Type: text/plain; charset=\"utf-8\"", "Hi Jane,"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message missing %q:\n%s", want, msg)
		}
	}
	for _, bad := range []string{"\r\nBcc:", "\r\nX-Evil:"} {
		if strings.Contains(msg, bad) {
			t.Fatalf("header injection succeeded (%q):\n%s", bad, msg)
		}
	}
	if err := (&SMTP{}).Send(context.Background(), Message{To: "a@b.c"}); err == nil {
		t.Error("unconfigured SMTP must error")
	}
}
