// Command loadgen drives traffic through the real gateway and asserts the
// ledger's invariants at the end. A load test that meets its latency target
// and leaves the books wrong has failed, so this checks both.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "loadgen:", err)
		os.Exit(1)
	}
}

type config struct {
	base            string
	users           int
	rps             int
	duration        time.Duration
	operatorEmail   string
	operatorPass    string
	password        string
	out             string
	startingBalance int64
	bankShare       int
	settle          time.Duration
	allowResolving  bool
}

// bankTransfer is one transfer to another bank, accepted by the platform and
// followed to its end.
type bankTransfer struct {
	id     string
	from   *user
	amount int64
	want   string // completed or failed, by the account it goes to
}

// What the simulated switch does is chosen by the end of the account number:
// most are paid, some refused, and for some the answer is lost.
var bankAccounts = []struct{ number, want string }{
	{"0123456781", "completed"}, {"0123456782", "completed"},
	{"0123450099", "completed"}, {"0123450051", "failed"},
}

type sample struct {
	status  int
	code    string
	latency time.Duration
}

type user struct {
	email  string
	token  string
	wallet string
	sent   int64
	recv   int64
	held   int64
}

func run() error {
	cfg := config{}
	flag.StringVar(&cfg.base, "base", "http://localhost:8080/v1", "gateway base URL")
	flag.IntVar(&cfg.users, "users", 10, "how many users to create")
	flag.IntVar(&cfg.rps, "rps", 20, "requests per second")
	flag.DurationVar(&cfg.duration, "duration", 30*time.Second, "how long to run")
	flag.StringVar(&cfg.operatorEmail, "operator-email", "ops@echo.local", "operator account")
	flag.StringVar(&cfg.operatorPass, "operator-password", "operator password one", "operator password")
	flag.StringVar(&cfg.password, "password", "correct horse battery staple", "customer password")
	flag.StringVar(&cfg.out, "out", "", "write the result as JSON to this path")
	flag.Int64Var(&cfg.startingBalance, "funding-minor", 100_000, "how much each wallet is funded with")
	flag.IntVar(&cfg.bankShare, "bank-share", 30, "percentage of transfers sent to another bank")
	flag.DurationVar(&cfg.settle, "settle", 90*time.Second, "how long bank transfers may take to end after the load stops")
	flag.BoolVar(&cfg.allowResolving, "allow-resolving", false,
		"accept transfers left resolving, for a run that kills the service sending them")
	flag.Parse()

	client := &http.Client{Timeout: 10 * time.Second}
	runID := time.Now().UnixNano()

	users, err := onboard(client, cfg, runID)
	if err != nil {
		return err
	}
	fmt.Printf("onboarded %d users, funded %d minor each\n", len(users), cfg.startingBalance)

	samples, sent := drive(client, cfg, runID, users)
	summary := summarise(samples, cfg.duration)

	mismatches, err := settle(client, cfg, sent)
	if err != nil {
		return err
	}
	wrong, err := verify(client, cfg, users)
	if err != nil {
		return err
	}
	mismatches = append(mismatches, wrong...)
	if n := summary.Errors["never_answered"]; n > 0 {
		mismatches = append(mismatches, fmt.Sprintf("%d requests never got a definite answer", n))
	}
	if err := reconcile(client, cfg); err != nil {
		mismatches = append(mismatches, err.Error())
	}
	fmt.Printf("transfers to another bank: %d\n", len(sent))

	fmt.Printf("requests=%d ok=%.2f%% p50=%s p99=%s max=%s throughput=%.1f/s\n",
		summary.Total, summary.SuccessRate*100, summary.P50, summary.P99, summary.Max, summary.Throughput)
	for code, n := range summary.Errors {
		fmt.Printf("  error %s: %d\n", code, n)
	}
	if len(mismatches) > 0 {
		for i, m := range mismatches {
			if i == 20 {
				fmt.Fprintf(os.Stderr, "and %d more\n", len(mismatches)-i)
				break
			}
			fmt.Fprintln(os.Stderr, "INVARIANT:", m)
		}
	}

	if cfg.out != "" {
		report := map[string]any{
			"run_id": runID, "users": cfg.users, "rps": cfg.rps,
			"duration_seconds": cfg.duration.Seconds(), "summary": summary,
			"bank_transfers": len(sent), "mismatches": mismatches,
		}
		data, _ := json.MarshalIndent(report, "", "  ")
		if err := os.WriteFile(cfg.out, data, 0o644); err != nil {
			return err
		}
	}
	if len(mismatches) > 0 {
		return fmt.Errorf("%d balance invariants failed", len(mismatches))
	}
	return nil
}

func onboard(client *http.Client, cfg config, runID int64) ([]*user, error) {
	operator, err := login(client, cfg.base, cfg.operatorEmail, cfg.operatorPass)
	if err != nil {
		return nil, fmt.Errorf("operator login (run `make seed-operator` first): %w", err)
	}
	users := make([]*user, 0, cfg.users)
	for i := 0; i < cfg.users; i++ {
		email := fmt.Sprintf("load-%d-%d@example.test", runID, i)
		if err := expect(client, cfg.base+"/auth/register", "", map[string]any{
			"email": email, "password": cfg.password,
		}, nil, nil); err != nil {
			return nil, fmt.Errorf("register %s: %w", email, err)
		}
		token, err := login(client, cfg.base, email, cfg.password)
		if err != nil {
			return nil, fmt.Errorf("login %s: %w", email, err)
		}
		var wallet struct {
			ID string `json:"id"`
		}
		if err := expect(client, cfg.base+"/wallets", token, map[string]any{"currency": "NGN"}, &wallet, nil); err != nil {
			return nil, fmt.Errorf("create wallet %s: %w", email, err)
		}
		if err := expect(client, cfg.base+"/wallets/"+wallet.ID+"/fund", operator, map[string]any{
			"amount_minor": cfg.startingBalance, "currency": "NGN", "reference": "load",
		}, nil, map[string]string{"Idempotency-Key": "load-fund-" + email}); err != nil {
			return nil, fmt.Errorf("fund %s: %w", email, err)
		}
		users = append(users, &user{email: email, token: token, wallet: wallet.ID})
	}
	return users, nil
}

func drive(client *http.Client, cfg config, runID int64, users []*user) ([]sample, []bankTransfer) {
	var (
		sent    []bankTransfer
		mu      sync.Mutex
		samples []sample
		wg      sync.WaitGroup
		seq     int
	)
	inflight := make(chan struct{}, 64)
	interval := time.Second / time.Duration(max(cfg.rps, 1))
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	deadline := time.After(cfg.duration)

loop:
	for {
		select {
		case <-deadline:
			break loop
		case <-ticker.C:
			mu.Lock()
			seq++
			n := seq
			mu.Unlock()
			from := users[n%len(users)]
			to := users[(n+1)%len(users)]
			inflight <- struct{}{}
			wg.Add(1)
			go func(n int, from, to *user) {
				defer func() { <-inflight; wg.Done() }()
				key := fmt.Sprintf("load-%d-%d", runID, n)
				start := time.Now()
				amount := int64(n%5 + 1)
				path, body := "/transfers/internal", map[string]any{
					"from_account": from.wallet, "to_account": to.wallet,
					"amount_minor": amount, "currency": "NGN",
				}
				bank := bankAccounts[n%len(bankAccounts)]
				if n%100 < cfg.bankShare {
					path, body = "/transfers", map[string]any{
						"from_account": from.wallet, "destination": bank.number,
						"amount_minor": amount, "currency": "NGN",
					}
				}
				var accepted struct {
					ID string `json:"id"`
				}
				status, code := insist(client, cfg.base+path, from.token, body, &accepted, key)
				latency := time.Since(start)
				mu.Lock()
				samples = append(samples, sample{status: status, code: code, latency: latency})
				switch status {
				case http.StatusCreated:
					from.sent += amount
					to.recv += amount
				case http.StatusAccepted:
					sent = append(sent, bankTransfer{id: accepted.ID, from: from, amount: amount, want: bank.want})
				}
				mu.Unlock()
			}(n, from, to)
		}
	}
	wg.Wait()
	return samples, sent
}

// insist repeats a request that got no definite answer, with the same key,
// as a client must: the first attempt may have moved the money. A key whose
// request died is freed after a minute, so it insists for longer than that.
func insist(client *http.Client, url, token string, body, out any, key string) (status int, code string) {
	deadline := time.Now().Add(100 * time.Second)
	for wait := time.Second / 4; ; wait = min(2*wait, 5*time.Second) {
		status, code, err := post(client, url, token, body, out, map[string]string{"Idempotency-Key": key})
		if err != nil {
			status, code = 0, "transport"
		}
		if status != 0 && status < 500 && code != "request_in_progress" {
			return status, code
		}
		if time.Now().After(deadline) {
			return 0, "never_answered"
		}
		time.Sleep(wait)
	}
}

// settle follows every bank transfer to its end and books what it did to its
// sender. One that does not end, or ends the wrong way, is a mismatch.
func settle(client *http.Client, cfg config, sent []bankTransfer) ([]string, error) {
	var mismatches []string
	deadline := time.Now().Add(cfg.settle)
	resolving := 0
	for _, t := range sent {
		var got struct {
			Status string `json:"status"`
		}
		for {
			if err := get(client, cfg.base+"/transfers/"+t.id, t.from.token, &got); err != nil {
				return nil, fmt.Errorf("read transfer %s: %w", t.id, err)
			}
			if got.Status == "completed" || got.Status == "failed" || time.Now().After(deadline) {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		switch {
		case got.Status == "completed":
			t.from.sent += t.amount
		case got.Status != "failed":
			t.from.held += t.amount
		}
		if got.Status == "resolving" && cfg.allowResolving {
			resolving++
		} else if got.Status != t.want {
			mismatches = append(mismatches, fmt.Sprintf("transfer %s is %s, expected %s", t.id, got.Status, t.want))
		}
	}
	if resolving > 0 {
		fmt.Printf("left resolving: %d\n", resolving)
	}
	return mismatches, nil
}

// reconcile closes the day with the switch and asks recon whether the ledger
// moved the same amount.
func reconcile(client *http.Client, cfg config) error {
	operator, err := login(client, cfg.base, cfg.operatorEmail, cfg.operatorPass)
	if err != nil {
		return fmt.Errorf("operator login: %w", err)
	}
	if err := expect(client, cfg.base+"/settlement/cycles", operator, map[string]any{"currency": "NGN"}, nil, nil); err != nil {
		return fmt.Errorf("close the settlement cycle: %w", err)
	}
	var run struct {
		Unexplained *int `json:"unexplained"`
	}
	if err := expect(client, cfg.base+"/recon/runs", operator,
		map[string]any{"kind": "rail-daily", "currency": "NGN"}, &run, nil); err != nil {
		return fmt.Errorf("rail reconciliation: %w", err)
	}
	if run.Unexplained == nil || *run.Unexplained != 0 {
		return fmt.Errorf("the ledger and the switch disagree about today")
	}
	return nil
}

type summary struct {
	Total       int            `json:"total"`
	SuccessRate float64        `json:"success_rate"`
	P50         string         `json:"p50"`
	P99         string         `json:"p99"`
	Max         string         `json:"max"`
	Throughput  float64        `json:"throughput_per_second"`
	Errors      map[string]int `json:"errors"`
}

func summarise(samples []sample, window time.Duration) summary {
	out := summary{Total: len(samples), Errors: map[string]int{}}
	if len(samples) == 0 {
		return out
	}
	latencies := make([]time.Duration, 0, len(samples))
	ok := 0
	for _, s := range samples {
		latencies = append(latencies, s.latency)
		if s.status == http.StatusCreated || s.status == http.StatusAccepted {
			ok++
		} else if s.code != "" {
			out.Errors[s.code]++
		} else {
			out.Errors[fmt.Sprintf("status_%d", s.status)]++
		}
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	out.SuccessRate = float64(ok) / float64(len(samples))
	out.P50 = latencies[len(latencies)*50/100].Round(time.Microsecond).String()
	out.P99 = latencies[min(len(latencies)-1, len(latencies)*99/100)].Round(time.Microsecond).String()
	out.Max = latencies[len(latencies)-1].Round(time.Microsecond).String()
	out.Throughput = float64(len(samples)) / window.Seconds()
	return out
}

// verify asserts the ledger's own promise: what a user sent and received must
// equal the change in their balance. A duplicate or a lost movement shows up
// here even when every response was a 2xx.
func verify(client *http.Client, cfg config, users []*user) ([]string, error) {
	var mismatches []string
	for _, u := range users {
		var wallet struct {
			LedgerBalance    int64 `json:"ledger_balance"`
			AvailableBalance int64 `json:"available_balance"`
		}
		if err := get(client, cfg.base+"/wallets/"+u.wallet, u.token, &wallet); err != nil {
			return nil, fmt.Errorf("read %s: %w", u.email, err)
		}
		expected := cfg.startingBalance - u.sent + u.recv
		if wallet.LedgerBalance != expected {
			mismatches = append(mismatches, fmt.Sprintf(
				"%s balance %d, expected %d (sent %d, received %d)",
				u.email, wallet.LedgerBalance, expected, u.sent, u.recv))
		}
		if held := wallet.LedgerBalance - wallet.AvailableBalance; held != u.held {
			mismatches = append(mismatches, fmt.Sprintf(
				"%s has %d held, expected %d", u.email, held, u.held))
		}
	}
	return mismatches, nil
}

// post sends a JSON body, decoding the response into out when out is not nil.
// It returns the status and the problem code, never an error for a refused
// request: the caller decides what a non-2xx means.
func post(client *http.Client, url, token string, body, out any, headers map[string]string) (int, string, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return 0, "", err
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "transport", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var problem struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(raw, &problem)
	if resp.StatusCode >= 300 {
		if problem.Code != "" {
			return resp.StatusCode, problem.Code, nil
		}
		return resp.StatusCode, fmt.Sprintf("status_%d", resp.StatusCode), nil
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, "", err
		}
	}
	return resp.StatusCode, "", nil
}

// expect posts and insists on a 2xx.
func expect(client *http.Client, url, token string, body, out any, headers map[string]string) error {
	status, code, err := post(client, url, token, body, out, headers)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("status %d %s", status, code)
	}
	return nil
}

func login(client *http.Client, base, email, password string) (string, error) {
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := expect(client, base+"/auth/login", "", map[string]any{
		"email": email, "password": password,
	}, &out, nil); err != nil {
		return "", err
	}
	return out.AccessToken, nil
}

func get(client *http.Client, url, token string, out any) error {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
