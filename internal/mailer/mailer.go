// Package mailer mengirim email teks lewat SMTP yang wajib memakai TLS.
package mailer

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"fmt"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"strings"
	"time"
)

// Client adalah satu akun pengirim.
type Client struct {
	addr     string
	from     mail.Address
	auth     smtp.Auth
	implicit bool // TLS sejak awal (port 465); selain itu STARTTLS
	tls      *tls.Config
}

// New menyiapkan pengirim. from adalah alamat email polos.
func New(host, port, username, password, from string) (*Client, error) {
	a, err := mail.ParseAddress(from)
	if err != nil || !strings.Contains(a.Address, "@") {
		return nil, fmt.Errorf("alamat pengirim tidak valid: %q", from)
	}
	if a.Name == "" {
		a.Name = "Lumora"
	}
	return &Client{
		addr:     net.JoinHostPort(host, port),
		from:     *a,
		auth:     smtp.PlainAuth("", username, password, host),
		implicit: port == "465",
		tls:      &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12},
	}, nil
}

// Send mengirim satu email teks. Batas waktu mengikuti ctx.
func (c *Client) Send(ctx context.Context, to, subject, body string) error {
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", c.addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return err
		}
	}
	if c.implicit {
		conn = tls.Client(conn, c.tls)
	}
	s, err := smtp.NewClient(conn, c.tls.ServerName)
	if err != nil {
		return err
	}
	defer s.Close()
	_, domain, _ := strings.Cut(c.from.Address, "@")
	if err := s.Hello(domain); err != nil {
		return err
	}
	// Tanpa TLS kata sandi dan kode reset tidak boleh dikirim, jadi STARTTLS wajib berhasil.
	if !c.implicit {
		if err := s.StartTLS(c.tls); err != nil {
			return fmt.Errorf("STARTTLS: %w", err)
		}
	}
	if err := s.Auth(c.auth); err != nil {
		return fmt.Errorf("login SMTP: %w", err)
	}
	if err := s.Mail(c.from.Address); err != nil {
		return err
	}
	if err := s.Rcpt(to); err != nil {
		return err
	}
	w, err := s.Data()
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: <%s@%s>\r\n"+
		"MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n%s",
		c.from.String(), (&mail.Address{Address: to}).String(), mime.QEncoding.Encode("utf-8", subject),
		time.Now().Format(time.RFC1123Z), rand.Text(), domain, body); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	// Email sudah diterima server; kegagalan QUIT tidak berarti gagal kirim.
	_ = s.Quit()
	return nil
}
