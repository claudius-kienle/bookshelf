package mailer

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"os"
	"regexp"
	"strings"
	"time"

	"bookshelf/internal/config"
)

type Mailer struct {
	cfg config.Config
}

func New(cfg config.Config) *Mailer {
	return &Mailer{cfg: cfg}
}

func (m *Mailer) Configured() bool {
	return m.cfg.SMTPConfigured()
}

func (m *Mailer) FromAddress() string {
	return m.cfg.SMTPFrom
}

var unsafeFilenameRe = regexp.MustCompile(`[^a-zA-Z0-9._ -]+`)

func SafeFilename(title string) string {
	name := strings.TrimSpace(unsafeFilenameRe.ReplaceAllString(title, ""))
	name = strings.Join(strings.Fields(name), " ")
	if name == "" {
		name = "book"
	}
	if len(name) > 80 {
		name = strings.TrimSpace(name[:80])
	}
	if !strings.HasSuffix(strings.ToLower(name), ".epub") {
		name += ".epub"
	}
	return name
}

// SendEPUB emails an EPUB file as an attachment to a device email (e.g. PocketBook @pbsync.com).
func (m *Mailer) SendEPUB(toEmail, bookTitle, filePath string) error {
	if !m.Configured() {
		return errors.New("SMTP is not configured on the server (set SMTP_HOST and SMTP_FROM)")
	}
	toEmail = strings.TrimSpace(toEmail)
	if !strings.Contains(toEmail, "@") {
		return errors.New("invalid recipient email address")
	}

	epubBytes, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("read epub file: %w", err)
	}

	filename := SafeFilename(bookTitle)
	msg, err := buildMIMEMessage(m.cfg.SMTPFrom, toEmail, bookTitle, filename, epubBytes)
	if err != nil {
		return err
	}

	return m.sendMail(toEmail, msg)
}

// SendLoginEmail sends a passwordless sign-in email containing both a 6-digit code and a clickable magic link.
func (m *Mailer) SendLoginEmail(toEmail, userName, code, magicLink string) error {
	if !m.Configured() {
		return errors.New("SMTP is not configured on the server (set SMTP_HOST and SMTP_FROM)")
	}
	toEmail = strings.TrimSpace(toEmail)
	if !strings.Contains(toEmail, "@") {
		return errors.New("invalid recipient email address")
	}

	clean := func(s string) string {
		return strings.NewReplacer("\r", "", "\n", "").Replace(s)
	}

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "From: %s\r\n", clean(m.cfg.SMTPFrom))
	fmt.Fprintf(&buf, "To: %s\r\n", clean(toEmail))
	fmt.Fprintf(&buf, "Subject: Your Bookshelf sign-in code: %s\r\n", clean(code))
	fmt.Fprintf(&buf, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	fmt.Fprintf(&buf, "MIME-Version: 1.0\r\n")
	fmt.Fprintf(&buf, "Content-Type: text/plain; charset=utf-8\r\n")
	fmt.Fprintf(&buf, "\r\n")
	fmt.Fprintf(&buf, "Hi %s,\r\n\r\n", clean(userName))
	fmt.Fprintf(&buf, "Your 6-digit Bookshelf sign-in code is:\r\n\r\n    %s\r\n\r\n", clean(code))
	fmt.Fprintf(&buf, "Or click this link to sign in directly:\r\n%s\r\n\r\n", clean(magicLink))
	fmt.Fprintf(&buf, "This code and link expire in 15 minutes and can only be used once.\r\n")

	return m.sendMail(toEmail, buf.Bytes())
}

func buildMIMEMessage(from, to, subject, filename string, attachment []byte) ([]byte, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	boundary := "bookshelf-" + hex.EncodeToString(b)

	// Clean headers against CRLF injection
	clean := func(s string) string {
		return strings.NewReplacer("\r", "", "\n", "").Replace(s)
	}

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "From: %s\r\n", clean(from))
	fmt.Fprintf(&buf, "To: %s\r\n", clean(to))
	fmt.Fprintf(&buf, "Subject: %s\r\n", clean(subject))
	fmt.Fprintf(&buf, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	fmt.Fprintf(&buf, "MIME-Version: 1.0\r\n")
	fmt.Fprintf(&buf, "Content-Type: multipart/mixed; boundary=%q\r\n", boundary)
	fmt.Fprintf(&buf, "\r\n")

	fmt.Fprintf(&buf, "--%s\r\n", boundary)
	fmt.Fprintf(&buf, "Content-Type: text/plain; charset=utf-8\r\n")
	fmt.Fprintf(&buf, "\r\n")
	fmt.Fprintf(&buf, "Sent from Bookshelf: %s\r\n\r\n", clean(subject))

	fmt.Fprintf(&buf, "--%s\r\n", boundary)
	fmt.Fprintf(&buf, "Content-Type: application/epub+zip; name=%q\r\n", clean(filename))
	fmt.Fprintf(&buf, "Content-Transfer-Encoding: base64\r\n")
	fmt.Fprintf(&buf, "Content-Disposition: attachment; filename=%q\r\n", clean(filename))
	fmt.Fprintf(&buf, "\r\n")

	// Wrap base64 lines at 76 chars per RFC 2045
	encoded := base64.StdEncoding.EncodeToString(attachment)
	for i := 0; i < len(encoded); i += 76 {
		end := i + 76
		if end > len(encoded) {
			end = len(encoded)
		}
		buf.WriteString(encoded[i:end])
		buf.WriteString("\r\n")
	}

	fmt.Fprintf(&buf, "--%s--\r\n", boundary)
	return buf.Bytes(), nil
}

func (m *Mailer) sendMail(to string, msg []byte) error {
	addr := net.JoinHostPort(m.cfg.SMTPHost, fmt.Sprintf("%d", m.cfg.SMTPPort))
	tlsCfg := &tls.Config{ServerName: m.cfg.SMTPHost, MinVersion: tls.VersionTLS12}

	var client *smtp.Client
	var err error

	switch m.cfg.SMTPTLS {
	case "tls":
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 15 * time.Second}, "tcp", addr, tlsCfg)
		if err != nil {
			return fmt.Errorf("smtp tls dial: %w", err)
		}
		client, err = smtp.NewClient(conn, m.cfg.SMTPHost)
		if err != nil {
			conn.Close()
			return fmt.Errorf("smtp client: %w", err)
		}
	default:
		conn, err := net.DialTimeout("tcp", addr, 15*time.Second)
		if err != nil {
			return fmt.Errorf("smtp dial: %w", err)
		}
		client, err = smtp.NewClient(conn, m.cfg.SMTPHost)
		if err != nil {
			conn.Close()
			return fmt.Errorf("smtp client: %w", err)
		}
		if m.cfg.SMTPTLS != "none" {
			if ok, _ := client.Extension("STARTTLS"); ok {
				if err := client.StartTLS(tlsCfg); err != nil {
					client.Close()
					return fmt.Errorf("smtp starttls: %w", err)
				}
			}
		}
	}
	defer client.Close()

	if m.cfg.SMTPUser != "" {
		auth := smtp.PlainAuth("", m.cfg.SMTPUser, m.cfg.SMTPPass, m.cfg.SMTPHost)
		if err := client.Auth(auth); err != nil {
			return fmt.Errorf("smtp auth: %w", err)
		}
	}

	if err := client.Mail(m.cfg.SMTPFrom); err != nil {
		return fmt.Errorf("smtp MAIL FROM: %w", err)
	}
	if err := client.Rcpt(to); err != nil {
		return fmt.Errorf("smtp RCPT TO: %w", err)
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("smtp DATA: %w", err)
	}
	if _, err := w.Write(msg); err != nil {
		return fmt.Errorf("smtp write: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp close data: %w", err)
	}
	return client.Quit()
}
