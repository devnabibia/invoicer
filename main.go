// invoicer: invoices, M-Pesa payment links and automatic payment reminders.
//
//	go run .                 starts with the built-in M-Pesa simulator and log-only SMS/email
//	go run . -demo           same, plus a few sample invoices
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // embed the time zone database so Africa/Nairobi works on Windows

	"github.com/example/invoicer/internal/domain"
	"github.com/example/invoicer/internal/httpapi"
	"github.com/example/invoicer/internal/mpesa"
	"github.com/example/invoicer/internal/notify"
	"github.com/example/invoicer/internal/service"
	"github.com/example/invoicer/internal/store"
)

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

type secrets struct {
	APIKey        string `json:"api_key"`
	WebhookSecret string `json:"webhook_secret"`
}

// loadSecrets returns the API key and webhook secret, generating and saving
// them on first run so webhook URLs stay stable across restarts.
func loadSecrets(dir string) (s secrets, created bool, err error) {
	path := filepath.Join(dir, "secrets.json")
	if b, rerr := os.ReadFile(path); rerr == nil {
		return s, false, json.Unmarshal(b, &s)
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return s, false, rerr
	}
	s = secrets{APIKey: "inv_" + randHex(16), WebhookSecret: randHex(16)}
	b, _ := json.MarshalIndent(s, "", "  ")
	return s, true, os.WriteFile(path, b, 0o600)
}

func parseOffsets(s string) ([]int, error) {
	var out []int
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < -60 || n > 365 {
			return nil, fmt.Errorf("bad reminder offset %q (use whole days like -3,0,7)", p)
		}
		out = append(out, n)
	}
	return out, nil
}

func main() {
	var (
		addr     = flag.String("addr", env("INVOICER_ADDR", "127.0.0.1:8080"), "listen address")
		baseURL  = flag.String("base-url", env("INVOICER_BASE_URL", ""), "public URL used in pay links and webhook callbacks (default http://<addr>)")
		dataDir  = flag.String("data", env("INVOICER_DATA", "data"), "directory for the database and secrets")
		business = flag.String("business", env("INVOICER_BUSINESS", "My Business"), "business name shown to customers")
		tzName   = flag.String("tz", env("INVOICER_TZ", "Africa/Nairobi"), "business time zone")
		offsets  = flag.String("reminders", env("INVOICER_REMINDERS", "-3,0,3,7,14"), "reminder days relative to the due date")
		currency = flag.String("currency", "KES", "default currency")
		demo     = flag.Bool("demo", false, "create sample invoices if the database is empty")
		apiKey   = flag.String("api-key", env("INVOICER_API_KEY", ""), "admin API key (default: generated and stored in data/secrets.json)")

		mpesaMode  = flag.String("mpesa", env("INVOICER_MPESA", "simulate"), "off | simulate | sandbox | live")
		mpesaKey   = flag.String("mpesa-key", env("MPESA_CONSUMER_KEY", ""), "Daraja consumer key")
		mpesaSec   = flag.String("mpesa-secret", env("MPESA_CONSUMER_SECRET", ""), "Daraja consumer secret")
		mpesaShort = flag.String("mpesa-shortcode", env("MPESA_SHORTCODE", "174379"), "Paybill/Till shortcode")
		mpesaPass  = flag.String("mpesa-passkey", env("MPESA_PASSKEY", ""), "Lipa na M-Pesa passkey")
		simDelay   = flag.Duration("sim-delay", 4*time.Second, "simulator: how long the fake customer takes to answer")

		smsMode = flag.String("sms", env("INVOICER_SMS", "log"), "log | africastalking")
		atUser  = flag.String("at-username", env("AT_USERNAME", ""), "Africa's Talking username")
		atKey   = flag.String("at-key", env("AT_API_KEY", ""), "Africa's Talking API key")
		atFrom  = flag.String("at-sender", env("AT_SENDER_ID", ""), "Africa's Talking sender id (optional)")

		smtpHost = flag.String("smtp-host", env("SMTP_HOST", ""), "SMTP host (empty = log emails instead of sending)")
		smtpPort = flag.String("smtp-port", env("SMTP_PORT", "587"), "SMTP port")
		smtpUser = flag.String("smtp-user", env("SMTP_USER", ""), "SMTP username")
		smtpPass = flag.String("smtp-pass", env("SMTP_PASS", ""), "SMTP password")
		smtpFrom = flag.String("smtp-from", env("SMTP_FROM", ""), "From address")
	)
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	slog.SetDefault(log)
	fatal := func(msg string, err error) {
		log.Error(msg, "err", err)
		os.Exit(1)
	}

	loc, err := time.LoadLocation(*tzName)
	if err != nil {
		fatal("unknown time zone", err)
	}
	offs, err := parseOffsets(*offsets)
	if err != nil {
		fatal("bad -reminders", err)
	}
	if err := os.MkdirAll(*dataDir, 0o700); err != nil {
		fatal("cannot create data directory", err)
	}
	sec, created, err := loadSecrets(*dataDir)
	if err != nil {
		fatal("cannot load secrets", err)
	}
	if *apiKey != "" {
		sec.APIKey = *apiKey
	}
	if *baseURL == "" {
		*baseURL = "http://" + *addr
	}

	st, err := store.Open(*dataDir)
	if err != nil {
		fatal("cannot open database", err)
	}
	defer st.Close()

	// ---- M-Pesa ----
	var payer service.Payer
	var sim *mpesa.Simulator
	switch *mpesaMode {
	case "off":
	case "simulate":
		sim = mpesa.NewSimulator(*simDelay)
		ln, lerr := net.Listen("tcp", "127.0.0.1:0")
		if lerr != nil {
			fatal("cannot start the M-Pesa simulator", lerr)
		}
		go func() { _ = http.Serve(ln, sim.Handler()) }()
		payer = mpesa.NewClient(mpesa.Config{BaseURL: "http://" + ln.Addr().String(), ConsumerKey: "sim", ConsumerSecret: "sim", Shortcode: *mpesaShort, Passkey: "sim"})
		log.Warn("M-Pesa SIMULATOR is on: no real money moves. Use -mpesa sandbox|live with credentials for real payments.")
	case "sandbox", "live":
		if *mpesaKey == "" || *mpesaSec == "" || *mpesaPass == "" {
			fatal("M-Pesa credentials missing", errors.New("set -mpesa-key, -mpesa-secret and -mpesa-passkey (or MPESA_* env vars)"))
		}
		base := mpesa.SandboxURL
		if *mpesaMode == "live" {
			base = mpesa.LiveURL
		}
		payer = mpesa.NewClient(mpesa.Config{BaseURL: base, ConsumerKey: *mpesaKey, ConsumerSecret: *mpesaSec, Shortcode: *mpesaShort, Passkey: *mpesaPass})
		if strings.HasPrefix(*baseURL, "http://localhost") || strings.HasPrefix(*baseURL, "http://127.") {
			log.Warn("Safaricom cannot reach a localhost callback URL: expose this server (e.g. with ngrok/cloudflared) and pass -base-url https://your-public-url")
		}
	default:
		fatal("bad -mpesa", fmt.Errorf("unknown mode %q", *mpesaMode))
	}

	// ---- notifications ----
	senders := map[string]notify.Sender{}
	switch *smsMode {
	case "log":
		senders["sms"] = notify.LogSender{Channel: "sms", Log: log}
	case "africastalking":
		if *atUser == "" || *atKey == "" {
			fatal("Africa's Talking credentials missing", errors.New("set -at-username and -at-key"))
		}
		senders["sms"] = &notify.AfricasTalking{Username: *atUser, APIKey: *atKey, SenderID: *atFrom}
	default:
		fatal("bad -sms", fmt.Errorf("unknown mode %q", *smsMode))
	}
	if *smtpHost != "" {
		if *smtpFrom == "" {
			fatal("-smtp-from is required with -smtp-host", errors.New("missing from address"))
		}
		senders["email"] = &notify.SMTP{Host: *smtpHost, Port: *smtpPort, User: *smtpUser, Pass: *smtpPass, From: *smtpFrom}
	} else {
		senders["email"] = notify.LogSender{Channel: "email", Log: log}
	}

	svc := service.New(st, service.Config{
		BusinessName: *business, BaseURL: *baseURL, Currency: *currency, Loc: loc,
		ReminderOffsets: offs, WebhookSecret: sec.WebhookSecret,
	}, payer, senders, log)

	if *demo {
		seedDemo(svc, loc)
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           httpapi.New(svc, httpapi.Options{APIKey: sec.APIKey, WebhookSecret: sec.WebhookSecret, Paybill: *mpesaShort}, log).Handler(),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 2 * time.Minute,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go svc.Run(ctx)
	go func() { // keep the journal small
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if st.JournalSize() > 1<<20 {
					if err := st.Compact(); err != nil {
						log.Error("compaction failed", "err", err)
					}
				}
			}
		}
	}()
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()

	fmt.Println()
	fmt.Println("  Invoicer is running")
	fmt.Printf("  Dashboard:  %s/\n", *baseURL)
	if created {
		fmt.Printf("  API key:    %s   (generated just now; saved in %s)\n", sec.APIKey, filepath.Join(*dataDir, "secrets.json"))
	} else {
		fmt.Printf("  API key:    see %s\n", filepath.Join(*dataDir, "secrets.json"))
	}
	fmt.Printf("  M-Pesa:     %s    Webhooks: %s/hooks/stk/<secret>\n\n", *mpesaMode, *baseURL)

	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		fatal("server failed", err)
	}
	if sim != nil {
		sim.Wait()
	}
	log.Info("shut down cleanly")
}

// seedDemo creates a few invoices so the dashboard is not empty on first run.
func seedDemo(svc *service.Service, loc *time.Location) {
	if len(svc.ListInvoices(service.InvoiceFilter{})) > 0 {
		return
	}
	day := func(offset int) string { return time.Now().In(loc).AddDate(0, 0, offset).Format(domain.DateLayout) }
	mk := func(name, phone, email, desc string, kes int64, due string) domain.Invoice {
		inv, _, err := svc.CreateInvoice(domain.CreateInput{
			Customer: domain.Customer{Name: name, Phone: phone, Email: email},
			Items:    []domain.Item{{Description: desc, Quantity: 1, UnitPriceMinor: kes * 100}}, DueDate: due,
		}, "demo-"+name)
		if err != nil {
			slog.Warn("demo seed failed", "err", err)
		}
		return inv
	}
	mk("Achieng Otieno", "0712345678", "", "Logo design", 15000, day(7))
	mk("Kisumu Fresh Grocers", "0700111222", "orders@kisumufresh.example", "Monthly delivery contract", 48500, day(-6))
	part := mk("Wanjiku Mwangi", "0733445566", "", "Wedding photography", 60000, day(3))
	if part.ID != "" {
		_, _ = svc.RecordManualPayment(part.ID, 20000*100, domain.MethodCash, "")
	}
}
