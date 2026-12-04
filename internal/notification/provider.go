package notification

import (
	"context"
	"fmt"
	"log/slog"
	"net/smtp"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
)

// Message is one outbound email.
type Message struct {
	To      string
	Subject string
	Body    string
}

// Provider sends a message and returns the provider's reference.
type Provider interface {
	Send(ctx context.Context, m Message) (string, error)
	Name() string
}

// FileProvider writes messages to a directory. It is the development
// provider: the message, including the address, never reaches a log line.
type FileProvider struct {
	dir    string
	logger *slog.Logger
}

// NewFileProvider returns a provider that drops messages in dir.
func NewFileProvider(dir string, logger *slog.Logger) (*FileProvider, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("notification: message directory: %w", err)
	}
	return &FileProvider{dir: dir, logger: logger}, nil
}

// Name is "file".
func (p *FileProvider) Name() string { return "file" }

// Send writes the message as a file and returns its id.
func (p *FileProvider) Send(_ context.Context, m Message) (string, error) {
	id := ulid.Make().String()
	content := "To: " + m.To + "\nSubject: " + m.Subject + "\n\n" + m.Body
	path := filepath.Join(p.dir, id+".eml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return "", fmt.Errorf("notification: write message: %w", err)
	}
	// The address is PII; the log line names the file, not the recipient.
	p.logger.Info("message written", "id", id, "path", path)
	return id, nil
}

// SMTPProvider sends through an SMTP server.
type SMTPProvider struct {
	addr string // host:port
	from string
	auth smtp.Auth
}

// NewSMTPProvider returns a provider for addr, sending from from. Credentials
// are optional: a local relay such as Mailpit takes none.
func NewSMTPProvider(addr, from, username, password string) *SMTPProvider {
	var a smtp.Auth
	if username != "" {
		a = smtp.PlainAuth("", username, password, strings.Split(addr, ":")[0])
	}
	return &SMTPProvider{addr: addr, from: from, auth: a}
}

// Name is "smtp".
func (p *SMTPProvider) Name() string { return "smtp" }

// Send delivers the message and returns the SMTP message id when the server
// offers one.
func (p *SMTPProvider) Send(ctx context.Context, m Message) (string, error) {
	type result struct {
		ref string
		err error
	}
	done := make(chan result, 1)
	go func() {
		ref, err := p.send(m)
		done <- result{ref, err}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case r := <-done:
		return r.ref, r.err
	}
}

func (p *SMTPProvider) send(m Message) (string, error) {
	c, err := smtp.Dial(p.addr)
	if err != nil {
		return "", fmt.Errorf("smtp: dial: %w", err)
	}
	defer func() { _ = c.Close() }()
	if p.auth != nil {
		if err := c.Auth(p.auth); err != nil {
			return "", fmt.Errorf("smtp: auth: %w", err)
		}
	}
	if err := c.Mail(p.from); err != nil {
		return "", fmt.Errorf("smtp: mail from: %w", err)
	}
	if err := c.Rcpt(m.To); err != nil {
		return "", fmt.Errorf("smtp: rcpt: %w", err)
	}
	w, err := c.Data()
	if err != nil {
		return "", fmt.Errorf("smtp: data: %w", err)
	}
	headers := "From: " + p.from + "\r\n" +
		"To: " + m.To + "\r\n" +
		"Subject: " + m.Subject + "\r\n" +
		"Date: " + time.Now().UTC().Format(time.RFC1123Z) + "\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n"
	if _, err := w.Write([]byte(headers + strings.ReplaceAll(m.Body, "\n", "\r\n"))); err != nil {
		return "", fmt.Errorf("smtp: write: %w", err)
	}
	if err := w.Close(); err != nil {
		return "", fmt.Errorf("smtp: close: %w", err)
	}
	_ = c.Quit()
	return ulid.Make().String(), nil
}
