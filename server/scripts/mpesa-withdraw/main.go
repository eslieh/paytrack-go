// Command mpesa-withdraw is a one-off operator script: it queries the
// shortcode's account balance, then (after you confirm) sends a B2C payment
// from the shortcode to an M-Pesa number.
//
// Daraja answers both calls asynchronously by POSTing to a ResultURL, so the
// script runs its own small HTTP listener and starts an ngrok tunnel to it
// (ngrok must be installed and authenticated: ngrok config add-authtoken …).
// From the server/ directory:
//
//	go run ./scripts/mpesa-withdraw -phone 0712345678 -amount 100
//	go run ./scripts/mpesa-withdraw -balance-only
//
// Pass -callback https://… to use an existing public URL instead of ngrok.
//
// Credentials are read from the environment, falling back to .env:
// MPESA_ENV, MPESA_CONSUMER_KEY, MPESA_CONSUMER_SECRET, MPESA_SHORTCODE,
// INITIATOR_NAME, SECURITY_CREDENTIAL (already encrypted with Safaricom's cert).
// The shortcode must have the B2C product enabled for the withdrawal.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

var verbose = new(bool)

// cleanup runs before any fatal exit (log.Fatalf skips defers).
var cleanup = func() {}

func fatalf(format string, args ...any) {
	cleanup()
	log.Fatalf(format, args...)
}

func main() {
	envFile := flag.String("env", ".env", "env file to load (existing environment wins)")
	phone := flag.String("phone", "", "recipient M-Pesa number (07.., 01.., +254.., 254..)")
	amount := flag.Int64("amount", 0, "amount in whole KES to send")
	shortcode := flag.String("shortcode", "", "paying shortcode (default MPESA_SHORTCODE)")
	callback := flag.String("callback", "", "public HTTPS base URL forwarding to -listen (default: start an ngrok tunnel)")
	listen := flag.String("listen", ":9799", "local address for the result listener")
	balanceOnly := flag.Bool("balance-only", false, "only check the balance, do not withdraw")
	commandID := flag.String("command", "BusinessPayment", "B2C CommandID: BusinessPayment, SalaryPayment or PromotionPayment")
	b2cPath := flag.String("b2c-path", "/mpesa/b2c/v3/paymentrequest", "B2C endpoint (use /mpesa/b2c/v1/paymentrequest if your app only has v1)")
	remarks := flag.String("remarks", "Withdrawal", "remarks sent with the requests")
	wait := flag.Duration("wait", 3*time.Minute, "how long to wait for each result")
	yes := flag.Bool("yes", false, "skip the confirmation prompt")
	verbose = flag.Bool("v", false, "print every raw callback body")
	flag.Parse()

	loadEnvFile(*envFile)

	baseURL := map[string]string{"sandbox": "https://sandbox.safaricom.co.ke", "production": "https://api.safaricom.co.ke"}[os.Getenv("MPESA_ENV")]
	if u := os.Getenv("DARAJA_BASE_URL"); u != "" {
		baseURL = strings.TrimRight(u, "/")
	}
	if *shortcode == "" {
		*shortcode = os.Getenv("MPESA_SHORTCODE")
	}
	c := &client{
		baseURL:   baseURL,
		key:       os.Getenv("MPESA_CONSUMER_KEY"),
		secret:    os.Getenv("MPESA_CONSUMER_SECRET"),
		initiator: os.Getenv("INITIATOR_NAME"),
		cred:      os.Getenv("SECURITY_CREDENTIAL"),
		http:      &http.Client{Timeout: 30 * time.Second},
	}

	var problems []string
	need := func(ok bool, msg string) {
		if !ok {
			problems = append(problems, msg)
		}
	}
	need(baseURL != "", `MPESA_ENV must be "sandbox" or "production"`)
	need(c.key != "" && c.secret != "", "MPESA_CONSUMER_KEY / MPESA_CONSUMER_SECRET")
	need(c.initiator != "", "INITIATOR_NAME")
	need(c.cred != "", "SECURITY_CREDENTIAL")
	need(*shortcode != "", "MPESA_SHORTCODE or -shortcode")
	need(*callback == "" || strings.HasPrefix(*callback, "https://"), "-callback must be an https URL")
	msisdn, perr := normalizePhone(*phone)
	if !*balanceOnly {
		need(perr == nil, "-phone: "+errString(perr))
		need(*amount > 0, "-amount (> 0)")
	}
	if len(problems) > 0 {
		fatalf("missing/invalid:\n  - %s", strings.Join(problems, "\n  - "))
	}
	results := startListener(*listen)

	if *callback == "" {
		url, stop, err := startNgrok(*listen)
		if err != nil {
			fatalf("ngrok: %v", err)
		}
		cleanup = stop
		defer stop()
		*callback = url
	}
	cb := strings.TrimRight(*callback, "/")
	fmt.Printf("Callbacks → %s (forwarding to %s)\n", cb, *listen)
	ctx := context.Background()

	fmt.Printf("Environment: %s  Shortcode: %s  Initiator: %s\n\n", os.Getenv("MPESA_ENV"), *shortcode, c.initiator)

	// ---------------------------------------------------------- balance
	fmt.Println("→ Requesting account balance…")
	ack, err := c.post(ctx, "/mpesa/accountbalance/v1/query", map[string]string{
		"Initiator":          c.initiator,
		"SecurityCredential": c.cred,
		"CommandID":          "AccountBalance",
		"PartyA":             *shortcode,
		"IdentifierType":     "4",
		"Remarks":            *remarks,
		"QueueTimeOutURL":    cb + "/balance/timeout",
		"ResultURL":          cb + "/balance/result",
	})
	if err != nil {
		fatalf("balance request failed: %v", err)
	}
	fmt.Printf("  accepted (ConversationID %s); waiting for result…\n", ack.ConversationID)
	res, err := awaitResult(results, ack.ConversationID, *wait)
	if err != nil {
		fatalf("balance: %v", err)
	}
	if res.ResultCode != 0 {
		fatalf("balance query failed: %d %s", res.ResultCode, res.ResultDesc)
	}
	accounts := parseBalances(res.param("AccountBalance"))
	if len(accounts) == 0 {
		fmt.Printf("\nNo balances could be read from Safaricom's result. Raw callback:\n%s\n", res.Raw)
	}
	fmt.Println("\nBalances:")
	for _, a := range accounts {
		fmt.Printf("  %-28s %s %s\n", a.name, a.currency, a.available)
	}
	fmt.Println()

	if *balanceOnly {
		return
	}

	// B2C pays out of the Utility Account.
	for _, a := range accounts {
		if strings.EqualFold(a.name, "Utility Account") {
			if v, err := strconv.ParseFloat(a.available, 64); err == nil && v < float64(*amount) {
				fmt.Printf("⚠  Utility Account (%s) is below the requested %d; the payment will probably fail.\n\n", a.available, *amount)
			}
		}
	}

	// ---------------------------------------------------------- withdraw
	fmt.Printf("About to send KES %d from %s to %s (%s, %s).\n", *amount, *shortcode, msisdn, *commandID, os.Getenv("MPESA_ENV"))
	if !*yes && !confirm("Type YES to send: ") {
		fmt.Println("Aborted; nothing sent.")
		return
	}

	ack, err = c.post(ctx, *b2cPath, map[string]string{
		"OriginatorConversationID": newID(),
		"InitiatorName":            c.initiator,
		"SecurityCredential":       c.cred,
		"CommandID":                *commandID,
		"Amount":                   strconv.FormatInt(*amount, 10),
		"PartyA":                   *shortcode,
		"PartyB":                   msisdn,
		"Remarks":                  *remarks,
		"QueueTimeOutURL":          cb + "/b2c/timeout",
		"ResultURL":                cb + "/b2c/result",
		"Occasion":                 *remarks,
	})
	if err != nil {
		fatalf("B2C request failed (nothing was sent if this is a validation error): %v", err)
	}
	fmt.Printf("  accepted (ConversationID %s); waiting for result…\n", ack.ConversationID)
	res, err = awaitResult(results, ack.ConversationID, *wait)
	if err != nil {
		// Accepted but no result seen: the payment may still have gone through.
		fatalf("B2C: %v\n  The request WAS accepted. Check the M-Pesa org portal or a transaction status query for ConversationID %s before retrying.", err, ack.ConversationID)
	}
	if res.ResultCode != 0 {
		fatalf("B2C failed: %d %s", res.ResultCode, res.ResultDesc)
	}
	fmt.Println("\n✓ Payment completed")
	fmt.Printf("  Receipt:     %s\n", res.TransactionID)
	for _, k := range []string{"TransactionAmount", "ReceiverPartyPublicName", "TransactionCompletedDateTime", "B2CUtilityAccountAvailableFunds", "B2CWorkingAccountAvailableFunds"} {
		if v := res.param(k); v != "" {
			fmt.Printf("  %-12s %s\n", k+":", v)
		}
	}
}

// ---------------------------------------------------------------- Daraja

type client struct {
	baseURL, key, secret, initiator, cred string
	http                                  *http.Client
	token                                 string
}

type ack struct {
	ConversationID           string `json:"ConversationID"`
	OriginatorConversationID string `json:"OriginatorConversationID"`
	ResponseCode             string `json:"ResponseCode"`
	ResponseDescription      string `json:"ResponseDescription"`
	ErrorCode                string `json:"errorCode"`
	ErrorMessage             string `json:"errorMessage"`
}

func (c *client) accessToken(ctx context.Context) (string, error) {
	if c.token != "" {
		return c.token, nil
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/oauth/v1/generate?grant_type=client_credentials", nil)
	req.SetBasicAuth(c.key, c.secret)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &out) != nil || out.AccessToken == "" {
		return "", fmt.Errorf("oauth: status %d: %s", resp.StatusCode, body)
	}
	c.token = out.AccessToken
	return c.token, nil
}

func (c *client) post(ctx context.Context, path string, in any) (ack, error) {
	tok, err := c.accessToken(ctx)
	if err != nil {
		return ack{}, err
	}
	payload, _ := json.Marshal(in)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return ack{}, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	var a ack
	if json.Unmarshal(body, &a) != nil {
		return ack{}, fmt.Errorf("status %d: %s", resp.StatusCode, body)
	}
	if resp.StatusCode != http.StatusOK || a.ResponseCode != "0" || a.ConversationID == "" {
		if a.ErrorCode != "" {
			return ack{}, fmt.Errorf("status %d: %s %s", resp.StatusCode, a.ErrorCode, a.ErrorMessage)
		}
		return ack{}, fmt.Errorf("status %d: %s", resp.StatusCode, body)
	}
	return a, nil
}

// ---------------------------------------------------------------- results

type result struct {
	Kind                     string // "result" or "timeout"
	Raw                      []byte // the callback body as received
	ResultCode               int    `json:"ResultCode"`
	ResultDesc               string `json:"ResultDesc"`
	ConversationID           string `json:"ConversationID"`
	OriginatorConversationID string `json:"OriginatorConversationID"`
	TransactionID            string `json:"TransactionID"`
	ResultParameters         struct {
		ResultParameter json.RawMessage `json:"ResultParameter"`
	} `json:"ResultParameters"`
}

// param returns a ResultParameter value by key; Daraja sends either a
// single object or an array.
func (r result) param(key string) string {
	type kv struct {
		Key   string `json:"Key"`
		Value any    `json:"Value"`
	}
	var list []kv
	if json.Unmarshal(r.ResultParameters.ResultParameter, &list) != nil {
		var one kv
		if json.Unmarshal(r.ResultParameters.ResultParameter, &one) == nil {
			list = []kv{one}
		}
	}
	for _, p := range list {
		if p.Key == key {
			return fmt.Sprint(p.Value)
		}
	}
	return ""
}

func startListener(addr string) <-chan result {
	ch := make(chan result, 16)
	handle := func(kind string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(io.LimitReader(r.Body, 256<<10))
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"ResultCode":0,"ResultDesc":"Accepted"}`)
			var env struct {
				Result result `json:"Result"`
			}
			if err := json.Unmarshal(body, &env); err != nil {
				log.Printf("unparseable callback on %s: %s", r.URL.Path, body)
				return
			}
			env.Result.Kind = kind
			env.Result.Raw = body
			if *verbose {
				log.Printf("callback %s:\n%s", r.URL.Path, body)
			}
			ch <- env.Result
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /balance/result", handle("result"))
	mux.HandleFunc("POST /balance/timeout", handle("timeout"))
	mux.HandleFunc("POST /b2c/result", handle("result"))
	mux.HandleFunc("POST /b2c/timeout", handle("timeout"))
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("listener: %v", err)
		}
	}()
	return ch
}

// startNgrok runs `ngrok http <port>` and returns the public HTTPS URL,
// read from ngrok's JSON log, plus a function that stops the tunnel.
func startNgrok(listen string) (string, func(), error) {
	port := listen
	if i := strings.LastIndex(listen, ":"); i >= 0 {
		port = listen[i+1:]
	}
	cmd := exec.Command("ngrok", "http", port, "--log", "stdout", "--log-format", "json")
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", nil, err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return "", nil, fmt.Errorf("%w (is ngrok installed and on PATH?)", err)
	}
	stop := func() {
		if cmd.Process != nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}

	found := make(chan string, 1)
	failed := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			var l struct {
				Lvl string `json:"lvl"`
				Msg string `json:"msg"`
				URL string `json:"url"`
				Err string `json:"err"`
			}
			if json.Unmarshal(sc.Bytes(), &l) != nil {
				continue
			}
			switch {
			case l.Msg == "started tunnel" && strings.HasPrefix(l.URL, "https://"):
				found <- l.URL
			case (l.Lvl == "eror" || l.Lvl == "crit") && l.Err != "":
				select {
				case failed <- l.Err:
				default:
				}
			}
		}
		select {
		case failed <- "ngrok exited":
		default:
		}
	}()

	fmt.Println("→ Starting ngrok tunnel…")
	select {
	case u := <-found:
		return u, stop, nil
	case e := <-failed:
		stop()
		return "", nil, fmt.Errorf("%s\n  (a free ngrok account allows one agent at a time: stop your other ngrok, or pass -callback with its URL after adding a tunnel to %s)", e, listen)
	case <-time.After(20 * time.Second):
		stop()
		return "", nil, errors.New("timed out waiting for the tunnel URL")
	}
}

func awaitResult(ch <-chan result, conversationID string, wait time.Duration) (result, error) {
	deadline := time.After(wait)
	for {
		select {
		case r := <-ch:
			if r.ConversationID != conversationID {
				log.Printf("ignoring callback for other conversation %s", r.ConversationID)
				continue
			}
			if r.Kind == "timeout" {
				return r, fmt.Errorf("Safaricom queue timeout: %s", r.ResultDesc)
			}
			return r, nil
		case <-deadline:
			return result{}, fmt.Errorf("no result after %s (is -callback reaching this listener?)", wait)
		}
	}
}

type balance struct{ name, currency, available string }

// parseBalances reads either the documented form
// "Working Account&KES&700.00&700.00&0.00&0.00|Utility Account&KES&…"
// or the braced form "{Working Account|KES|700.00|…}&{Utility Account|KES|…}".
func parseBalances(s string) []balance {
	s = strings.TrimSpace(s)
	acctSep, fieldSep := "|", "&"
	if strings.HasPrefix(s, "{") {
		acctSep, fieldSep = "&", "|"
	}
	var out []balance
	for _, acct := range strings.Split(s, acctSep) {
		f := strings.Split(strings.Trim(strings.TrimSpace(acct), "{}"), fieldSep)
		if len(f) >= 3 {
			out = append(out, balance{f[0], f[1], f[2]})
		}
	}
	return out
}

// ---------------------------------------------------------------- helpers

func normalizePhone(p string) (string, error) {
	p = strings.NewReplacer(" ", "", "-", "", "+", "").Replace(p)
	switch {
	case len(p) == 10 && (strings.HasPrefix(p, "07") || strings.HasPrefix(p, "01")):
		p = "254" + p[1:]
	case len(p) == 9 && (p[0] == '7' || p[0] == '1'):
		p = "254" + p
	}
	if len(p) != 12 || !strings.HasPrefix(p, "254") {
		return "", fmt.Errorf("%q is not a Kenyan mobile number", p)
	}
	if _, err := strconv.ParseUint(p, 10, 64); err != nil {
		return "", fmt.Errorf("%q is not numeric", p)
	}
	return p, nil
}

func confirm(prompt string) bool {
	fmt.Print(prompt)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.TrimSpace(line) == "YES"
}

func newID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func errString(err error) string {
	if err == nil {
		return "required"
	}
	return err.Error()
}

// loadEnvFile sets KEY=VALUE pairs from path without overriding variables
// already in the environment. A missing file is not an error.
func loadEnvFile(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(strings.TrimPrefix(k, "export "))
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		if _, set := os.LookupEnv(k); !set {
			os.Setenv(k, v)
		}
	}
}
