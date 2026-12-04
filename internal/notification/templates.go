package notification

import (
	"bytes"
	"embed"
	"fmt"
	"strconv"
	"strings"
	"text/template"
	"time"
)

//go:embed templates/*.txt
var files embed.FS

// Template is one message: its subject, body and the parameters it needs.
type Template struct {
	Name    string
	Subject string
	Params  []string
	body    *template.Template
}

// The templates this stage sends. Every one is transactional: a receipt for an
// action the customer took, which they cannot opt out of.
var templates = []Template{
	{
		Name:    "transfer_receipt",
		Subject: "Your transfer of {{.Amount}}",
		Params:  []string{"Amount", "Reference", "Destination", "TransferID"},
	},
	{
		Name:    "transfer_failed",
		Subject: "Your transfer of {{.Amount}} did not go through",
		Params:  []string{"Amount", "Reference", "Destination", "Reason", "TransferID"},
	},
}

var registry = map[string]Template{}

// Load parses every template and proves it only uses the parameters it
// declares: a missing parameter is a startup failure, not a runtime one.
func Load() error {
	for _, t := range templates {
		raw, err := files.ReadFile("templates/" + t.Name + ".txt")
		if err != nil {
			return fmt.Errorf("notification: read template %s: %w", t.Name, err)
		}
		parsed, err := template.New(t.Name).Option("missingkey=error").Parse(string(raw))
		if err != nil {
			return fmt.Errorf("notification: parse template %s: %w", t.Name, err)
		}
		sample := make(map[string]string, len(t.Params))
		for _, p := range t.Params {
			sample[p] = "x"
		}
		var buf bytes.Buffer
		if err := parsed.Execute(&buf, sample); err != nil {
			return fmt.Errorf("notification: template %s needs a parameter it does not declare: %w", t.Name, err)
		}
		subject, err := template.New(t.Name + "_subject").Option("missingkey=error").Parse(t.Subject)
		if err != nil {
			return fmt.Errorf("notification: parse subject %s: %w", t.Name, err)
		}
		if err := subject.Execute(&buf, sample); err != nil {
			return fmt.Errorf("notification: subject %s needs a parameter it does not declare: %w", t.Name, err)
		}
		t.body = parsed
		registry[t.Name] = t
	}
	return nil
}

// Render fills a template. An unknown name or a missing parameter is an error:
// a message is never sent half-built.
func Render(name string, params map[string]string) (subject, body string, err error) {
	t, ok := registry[name]
	if !ok {
		return "", "", fmt.Errorf("notification: no template %q", name)
	}
	var b bytes.Buffer
	if err := t.body.Execute(&b, params); err != nil {
		return "", "", fmt.Errorf("notification: render %s: %w", name, err)
	}
	var s bytes.Buffer
	st, err := template.New(name + "_subject").Option("missingkey=error").Parse(t.Subject)
	if err != nil {
		return "", "", err
	}
	if err := st.Execute(&s, params); err != nil {
		return "", "", fmt.Errorf("notification: render subject %s: %w", name, err)
	}
	return s.String(), b.String(), nil
}

// FormatMinor renders an amount for a human. It is the one place an integer
// becomes a decimal string, and it is never used in a money path.
func FormatMinor(amount int64, currency string) string {
	exponent := 2
	switch currency {
	case "JPY", "KRW", "VND":
		exponent = 0
	case "KWD", "BHD", "JOD", "OMR":
		exponent = 3
	}
	if exponent == 0 {
		return fmt.Sprintf("%s %s", currency, strconv.FormatInt(amount, 10))
	}
	div := int64(1)
	for i := 0; i < exponent; i++ {
		div *= 10
	}
	sign := ""
	if amount < 0 {
		sign, amount = "-", -amount
	}
	whole, frac := amount/div, amount%div
	return fmt.Sprintf("%s%s %d.%0*d", sign, currency, whole, exponent, frac)
}

// MoneyParams are the parameters every money notification shares.
func MoneyParams(amount int64, currency, reference, destination, transferID string) map[string]string {
	return map[string]string{
		"Amount":      FormatMinor(amount, currency),
		"Reference":   orDash(reference),
		"Destination": destination,
		"TransferID":  transferID,
	}
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}

// FormatTime is the one place a time becomes a string for a message.
func FormatTime(t time.Time) string { return t.UTC().Format("2 January 2006, 15:04 UTC") }
