package web

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/smtp"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lcommit/codeshow/internal/config"
)

// Mailer sends one plain-text email.
type Mailer interface {
	Send(ctx context.Context, to, subject, body string) error
}

// NewMailer returns the configured mailer: file capture (capture_dir), SMTP, or none.
func NewMailer(c config.EmailAuth) Mailer {
	switch {
	case c.CaptureDir != "":
		return &captureMailer{dir: c.CaptureDir, from: c.From}
	case c.SMTPHost != "":
		return &smtpMailer{c: c}
	}
	return noMailer{}
}

type noMailer struct{}

func (noMailer) Send(context.Context, string, string, string) error {
	return errors.New("email is not configured")
}

func message(from, to, subject, body string) ([]byte, error) {
	for _, v := range []string{from, to, subject} {
		if strings.ContainsAny(v, "\r\n") {
			return nil, errors.New("header injection attempt")
		}
	}
	if _, err := mail.ParseAddress(to); err != nil {
		return nil, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nAuto-Submitted: auto-generated\r\n\r\n%s",
		from, to, subject, time.Now().UTC().Format(time.RFC1123Z), body)
	return []byte(b.String()), nil
}

// captureMailer writes each mail to <dir>/<time>-<n>.eml (0600) instead of sending it.
type captureMailer struct {
	dir, from string
}

func (m *captureMailer) Send(_ context.Context, to, subject, body string) error {
	msg, err := message(m.from, to, subject, body)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		return err
	}
	name := strconv.FormatInt(time.Now().UnixNano(), 10) + ".eml"
	return os.WriteFile(filepath.Join(m.dir, name), msg, 0o600)
}

// smtpMailer sends through an SMTP relay: implicit TLS on port 465, otherwise STARTTLS (required
// whenever credentials are configured; net/smtp refuses PLAIN auth without TLS).
type smtpMailer struct {
	c config.EmailAuth
}

func (m *smtpMailer) Send(ctx context.Context, to, subject, body string) error {
	msg, err := message(m.c.From, to, subject, body)
	if err != nil {
		return err
	}
	from, err := mail.ParseAddress(m.c.From)
	if err != nil {
		return fmt.Errorf("from address: %w", err)
	}
	addr := net.JoinHostPort(m.c.SMTPHost, strconv.Itoa(m.c.SMTPPort))
	d := net.Dialer{Timeout: 15 * time.Second}
	var conn net.Conn
	if m.c.SMTPPort == 465 {
		conn, err = tls.DialWithDialer(&d, "tcp", addr, &tls.Config{ServerName: m.c.SMTPHost})
	} else {
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	cl, err := smtp.NewClient(conn, m.c.SMTPHost)
	if err != nil {
		conn.Close()
		return err
	}
	defer cl.Close()
	if m.c.SMTPPort != 465 {
		if ok, _ := cl.Extension("STARTTLS"); ok {
			if err := cl.StartTLS(&tls.Config{ServerName: m.c.SMTPHost}); err != nil {
				return err
			}
		} else if m.c.SMTPUser != "" || !isLoopbackHost(m.c.SMTPHost) {
			// A sign-in link is a credential too: only a relay on this machine may get it in clear.
			return errors.New("SMTP server does not offer STARTTLS; refusing to send a sign-in link in clear text")
		}
	}
	if m.c.SMTPUser != "" {
		if err := cl.Auth(smtp.PlainAuth("", m.c.SMTPUser, m.c.SMTPPassword, m.c.SMTPHost)); err != nil {
			return err
		}
	}
	if err := cl.Mail(from.Address); err != nil {
		return err
	}
	if err := cl.Rcpt(to); err != nil {
		return err
	}
	wc, err := cl.Data()
	if err != nil {
		return err
	}
	if _, err := wc.Write(msg); err != nil {
		return err
	}
	if err := wc.Close(); err != nil {
		return err
	}
	return cl.Quit()
}

// isLoopbackHost reports whether an SMTP host is this machine (a local relay such as postfix).
func isLoopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}
