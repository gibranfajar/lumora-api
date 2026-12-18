package api

// Lupa kata sandi pelanggan: kode 6 digit dikirim ke email, lalu ditukar dengan kata sandi baru.

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"lumora/internal/auth"
)

// Mailer mengirim email teks.
type Mailer interface {
	Send(ctx context.Context, to, subject, body string) error
}

const (
	resetTTL      = 15 * time.Minute
	resetCooldown = time.Minute
	resetWindow   = 24 * time.Hour
	resetMaxSends = 5 // per akun per resetWindow
	resetAttempts = 5 // tebakan per kode
)

func (s *Server) resetHash(customerID, code string) string {
	return auth.HMACHex(s.cfg.JWTSecret, []byte("password-reset|"+customerID+"|"+code))
}

// forgotPassword selalu menjawab 204 agar tidak membocorkan email mana yang terdaftar.
func (s *Server) forgotPassword(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Email string `json:"email"`
	}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if s.cfg.Mail == nil {
		return fail(503, "email_unavailable", "pengiriman email belum diaktifkan")
	}
	if !s.logins.allow("forgot|"+s.clientIP(r), s.now()) {
		return fail(429, "too_many_requests", "terlalu banyak percobaan, coba lagi nanti")
	}
	email, err := cleanEmail(in.Email)
	if err != nil {
		return err
	}
	var id string
	err = s.db.QueryRow(r.Context(), `SELECT id FROM customers WHERE email=$1 AND is_active AND deleted_at IS NULL`, email).Scan(&id)
	if err == pgx.ErrNoRows {
		w.WriteHeader(204)
		return nil
	} else if err != nil {
		return err
	}
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return err
	}
	code := fmt.Sprintf("%06d", n)
	now := s.now()
	// Jeda dan kuota diperiksa dalam satu pernyataan agar permintaan serentak tidak lolos.
	tag, err := s.db.Exec(r.Context(), `INSERT INTO password_resets AS p (customer_id,code_hash,window_start,sent_at,expires_at)
		VALUES ($1,$2,$3,$3,$4)
		ON CONFLICT (customer_id) DO UPDATE SET code_hash=excluded.code_hash, attempts=0, sent_at=excluded.sent_at, expires_at=excluded.expires_at,
			sends = CASE WHEN p.window_start <= $6 THEN 1 ELSE p.sends+1 END,
			window_start = CASE WHEN p.window_start <= $6 THEN excluded.window_start ELSE p.window_start END
		WHERE p.sent_at <= $5 AND (p.sends < $7 OR p.window_start <= $6)`,
		id, s.resetHash(id, code), now, now.Add(resetTTL), now.Add(-resetCooldown), now.Add(-resetWindow), resetMaxSends)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 1 {
		body := fmt.Sprintf("Halo,\n\nKode untuk mengatur ulang kata sandi akun Lumora Anda:\n\n    %s\n\n"+
			"Kode berlaku %d menit. Jangan bagikan kode ini kepada siapa pun.\n"+
			"Bila Anda tidak memintanya, abaikan email ini; kata sandi Anda tidak berubah.\n", code, int(resetTTL.Minutes()))
		// Dikirim di belakang layar: lama respons tidak boleh bergantung pada ada tidaknya akun.
		s.mails.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := s.cfg.Mail.Send(ctx, email, "Kode reset kata sandi Lumora", body); err != nil {
				slog.Error("email reset kata sandi gagal", "customer", id, "err", err)
			}
		})
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) resetPassword(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Email       string `json:"email"`
		Code        string `json:"code"`
		NewPassword string `json:"newPassword"`
	}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	if !s.logins.allow("reset|"+s.clientIP(r)+"|"+email, s.now()) {
		return fail(429, "too_many_requests", "terlalu banyak percobaan, coba lagi nanti")
	}
	// Diperiksa lebih dulu agar kata sandi yang ditolak tidak menghabiskan jatah tebakan kode.
	newHash, err := auth.HashPassword(in.NewPassword)
	if err != nil {
		return invalid("%s", err)
	}
	// Satu jawaban untuk email tak dikenal, kode salah, kedaluwarsa, dan jatah habis.
	wrong := fail(422, "invalid_code", "kode salah atau sudah tidak berlaku")
	var id, hash string
	// Tebakan dicatat sebelum dibandingkan, di luar transaksi, supaya tetap terhitung saat gagal.
	err = s.db.QueryRow(r.Context(), `UPDATE password_resets p SET attempts=p.attempts+1 FROM customers c
		WHERE p.customer_id=c.id AND c.email=$1 AND c.is_active AND c.deleted_at IS NULL AND p.expires_at > $2 AND p.attempts < $3
		RETURNING p.customer_id, p.code_hash`, email, s.now(), resetAttempts).Scan(&id, &hash)
	if err == pgx.ErrNoRows {
		return wrong
	} else if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(hash), []byte(s.resetHash(id, strings.TrimSpace(in.Code)))) != 1 {
		return wrong
	}
	err = s.tx(r.Context(), func(tx pgx.Tx) error {
		// Menghapus kode yang persis sama membuatnya hanya bisa dipakai sekali.
		tag, err := tx.Exec(r.Context(), `DELETE FROM password_resets WHERE customer_id=$1 AND code_hash=$2`, id, hash)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return wrong
		}
		_, err = tx.Exec(r.Context(), `UPDATE customers SET password_hash=$2 WHERE id=$1`, id, newHash)
		return err
	})
	if err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}
