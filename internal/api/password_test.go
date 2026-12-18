package api

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeMail struct {
	mu   sync.Mutex
	sent []string // "tujuan kode"
}

func (m *fakeMail) Send(_ context.Context, to, _, text, html string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	code := regexp.MustCompile(`\b\d{6}\b`).FindString(text)
	if !strings.Contains(html, ">"+code+"<") {
		return errors.New("kode tidak ada di HTML")
	}
	m.sent = append(m.sent, to+" "+code)
	return nil
}

func TestResetPassword(t *testing.T) {
	a := newApp(t)
	const email = "ayu.contoh@example.com"
	a.call(503, "POST", "/v1/auth/forgot-password", "", obj{"email": email})
	mail := &fakeMail{}
	a.s.cfg.Mail = mail

	// request meminta kode, lalu mengembalikan kode yang baru terkirim ("" bila tidak ada).
	request := func() string {
		t.Helper()
		before := len(mail.sent)
		a.advance(6 * time.Minute) // lewati jendela pembatas per IP
		a.call(204, "POST", "/v1/auth/forgot-password", "", obj{"email": " Ayu.Contoh@example.com "})
		a.s.mails.Wait()
		if len(mail.sent) == before {
			return ""
		}
		last := mail.sent[len(mail.sent)-1]
		if last[:len(email)] != email || len(last) != len(email)+7 {
			t.Fatalf("email salah: %q", last)
		}
		return last[len(email)+1:]
	}
	reset := func(want int, code, newPassword string) {
		t.Helper()
		a.call(want, "POST", "/v1/auth/reset-password", "", obj{"email": email, "code": code, "newPassword": newPassword})
	}
	wrongFor := func(code string) string {
		if code == "000000" {
			return "000001"
		}
		return "000000"
	}

	a.call(204, "POST", "/v1/auth/forgot-password", "", obj{"email": "tidak.ada@example.com"})
	a.s.mails.Wait()
	if len(mail.sent) != 0 {
		t.Fatal("email tak terdaftar tidak boleh dikirimi")
	}
	reset(422, "123456", "sandi-baru-123")

	// Jeda kirim ulang: permintaan kedua dalam semenit tidak mengirim apa pun.
	code := request()
	a.call(204, "POST", "/v1/auth/forgot-password", "", obj{"email": email})
	a.s.mails.Wait()
	if len(mail.sent) != 1 {
		t.Fatalf("jeda kirim ulang diabaikan: %d email", len(mail.sent))
	}

	// Kata sandi yang ditolak tidak menghabiskan jatah; 5 tebakan salah mematikan kode.
	for range 6 {
		reset(422, code, "pendek")
	}
	a.advance(6 * time.Minute)
	for range 5 {
		reset(422, wrongFor(code), "sandi-baru-123")
	}
	a.advance(6 * time.Minute)
	reset(422, code, "sandi-baru-123")

	code = request() // kode ke-2
	a.advance(resetTTL)
	reset(422, code, "sandi-baru-123") // kedaluwarsa

	code = request() // kode ke-3
	reset(204, code, "sandi-baru-123")
	reset(422, code, "sandi-lain-123") // sekali pakai
	a.call(401, "POST", "/v1/auth/login", "", obj{"email": email, "password": password})
	var tok struct{ Token string }
	a.call(200, "POST", "/v1/auth/login", "", obj{"email": email, "password": "sandi-baru-123"}).get(t, &tok)

	// Ganti kata sandi dari profil membatalkan kode yang masih beredar.
	code = request()
	a.call(204, "PUT", "/v1/me/password", tok.Token, obj{"currentPassword": "sandi-baru-123", "newPassword": "sandi-profil-123"})
	reset(422, code, "sandi-baru-123")

	// Kuota 5 kode per 24 jam, lalu terbuka lagi.
	for i := range 4 {
		if request() == "" {
			t.Fatalf("kode ke-%d harus terkirim", i+2)
		}
	}
	if request() != "" {
		t.Fatal("kuota harian diabaikan")
	}
	a.advance(resetWindow)
	if request() == "" {
		t.Fatal("kuota harus terbuka lagi")
	}
}
