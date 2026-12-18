package mailer

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"
	"time"
)

// fakeSMTP melayani satu sesi dan mengembalikan perintah serta isi pesan yang diterima.
func fakeSMTP(t *testing.T, cert tls.Certificate, implicit, startTLS bool) (port string, got <-chan string) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	out := make(chan string, 1)
	cfg := &tls.Config{Certificates: []tls.Certificate{cert}}
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		var log strings.Builder
		defer func() { conn.Close(); out <- log.String() }()
		secure := implicit
		if implicit {
			conn = tls.Server(conn, cfg)
		}
		tp := textproto.NewConn(conn)
		_ = tp.PrintfLine("220 tes")
		for {
			line, err := tp.ReadLine()
			if err != nil {
				return
			}
			log.WriteString(line + "\n")
			switch verb, _, _ := strings.Cut(line, " "); verb {
			case "EHLO":
				if startTLS && !secure {
					_ = tp.PrintfLine("250-tes\r\n250 STARTTLS")
				} else {
					_ = tp.PrintfLine("250-tes\r\n250 AUTH PLAIN")
				}
			case "STARTTLS":
				if !startTLS {
					_ = tp.PrintfLine("502 tidak didukung")
					continue
				}
				_ = tp.PrintfLine("220 lanjut")
				conn = tls.Server(conn, cfg)
				tp, secure = textproto.NewConn(conn), true
			case "AUTH":
				_ = tp.PrintfLine("235 ok")
			case "DATA":
				_ = tp.PrintfLine("354 kirim")
				body, err := tp.ReadDotBytes()
				if err != nil {
					return
				}
				log.Write(body)
				_ = tp.PrintfLine("250 ok")
			case "QUIT":
				_ = tp.PrintfLine("221 dah")
				return
			default:
				_ = tp.PrintfLine("250 ok")
			}
		}
	}()
	_, port, _ = net.SplitHostPort(l.Addr().String())
	return port, out
}

func TestSend(t *testing.T) {
	srv := httptest.NewTLSServer(nil) // hanya untuk meminjam sertifikat uji 127.0.0.1
	defer srv.Close()
	cert := srv.TLS.Certificates[0]
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())

	for _, tc := range []struct {
		name               string
		implicit, startTLS bool
		wantErr            bool
	}{
		{name: "starttls", startTLS: true},
		{name: "tls implisit", implicit: true},
		{name: "tanpa tls ditolak", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			port, got := fakeSMTP(t, cert, tc.implicit, tc.startTLS)
			c, err := New("127.0.0.1", port, "noreply@example.com", "rahasia", "noreply@example.com")
			if err != nil {
				t.Fatal(err)
			}
			c.implicit, c.tls.RootCAs = tc.implicit, pool
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err = c.Send(ctx, "ayu@example.com", "Kode reset", "Kode: 123456\n.titik di awal baris\n", "<p>Kode: <b>123456</b></p>")
			log := <-got
			if tc.wantErr {
				if err == nil || strings.Contains(log, "AUTH") {
					t.Fatalf("harus gagal sebelum login: err=%v log=%s", err, log)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"EHLO example.com", "AUTH PLAIN", "MAIL FROM:<noreply@example.com>", "RCPT TO:<ayu@example.com>",
				`From: "Lumora" <noreply@example.com>`, "Subject: Kode reset", "Kode: 123456", "\n.titik di awal baris",
				"Content-Type: multipart/alternative; boundary=", "Content-Type: text/plain; charset=utf-8",
				"Content-Type: text/html; charset=utf-8", "<p>Kode: <b>123456</b></p>"} {
				if !strings.Contains(log, want) {
					t.Errorf("tidak ada %q dalam:\n%s", want, log)
				}
			}
		})
	}
}
