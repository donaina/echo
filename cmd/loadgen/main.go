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
	flag.Parse()

	client := &http.Client{Timeout: 10 * time.Second}
	runID := time.Now().UnixNano()

	users, err := onboard(client, cfg, runID)
	if err != nil {
		return err
	}
	fmt.Printf("onboarded %d users, funded %d minor each\n", len(users), cfg.startingBalance)

	samples := drive(client, cfg, runID, users)
	summary := summarise(samples, cfg.duration)

	mismatches, err := verify(client, cfg, users)
	if err != nil {
		return err
	}

	fmt.Printf("requests=%d ok=%.2f%% p50=%s p99=%s max=%s throughput=%.1f/s\n",
		summary.Total, summary.SuccessRate*100, summary.P50, summary.P99, summary.Max, summary.Throughput)
	for code, n := range summary.Errors {
		fmt.Printf("  error %s: %d\n", code, n)
	}
	if len(mismatches) > 0 {
		for _, m := range mismatches {
			fmt.Fprintln(os.Stderr, "INVARIANT:", m)
		}
	}

	if cfg.out != "" {
		report := map[string]any{
			"run_id": runID, "users": cfg.users, "rps": cfg.rps,
			"duration_seconds": cfg.duration.Seconds(), "summary": summary,
			"mismatches": mismatches,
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

func drive(client *http.Client, cfg config, runID int64, users []*user) []sample {
	var (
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
				status, code, err := post(client, cfg.base+"/transfers/internal", from.token, map[string]any{
					"from_account": from.wallet, "to_account": to.wallet,
					"amount_minor": int64(n%5 + 1), "currency": "NGN",
				}, nil, map[string]string{"Idempotency-Key": key})
				latency := time.Since(start)
				if err != nil {
					status, code = 0, "transport"
				}
				mu.Lock()
				samples = append(samples, sample{status: status, code: code, latency: latency})
				if status == http.StatusCreated {
					from.sent += int64(n%5 + 1)
					to.recv += int64(n%5 + 1)
				}
				mu.Unlock()
			}(n, from, to)
		}
	}
	wg.Wait()
	return samples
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
		if s.status == http.StatusCreated {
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
			LedgerBalance int64 `json:"ledger_balance"`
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
