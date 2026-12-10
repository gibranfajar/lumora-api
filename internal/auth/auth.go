// Package auth: hash kata sandi (bcrypt) dan token akses JWT HS256.
package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// Jenis akun. Token pelanggan tidak berlaku untuk endpoint staf, dan sebaliknya.
const (
	KindCustomer = "customer"
	KindStaff    = "staff"
)

// HashPassword menolak kata sandi di luar 8..72 byte (72 adalah batas bcrypt).
func HashPassword(p string) (string, error) {
	if len(p) < 8 || len(p) > 72 {
		return "", errors.New("kata sandi harus 8 sampai 72 karakter")
	}
	h, err := bcrypt.GenerateFromPassword([]byte(p), bcrypt.DefaultCost)
	return string(h), err
}

// dummyHash dipakai agar waktu respons login sama saat akun tidak ada.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("bukan-kata-sandi"), bcrypt.DefaultCost)

// CheckPassword mencocokkan kata sandi; hash kosong selalu gagal.
func CheckPassword(hash, p string) bool {
	if hash == "" {
		_ = bcrypt.CompareHashAndPassword(dummyHash, []byte(p))
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(p)) == nil
}

// Claims adalah isi token.
type Claims struct {
	Subject string `json:"sub"`
	Kind    string `json:"kind"`
	Expires int64  `json:"exp"`
}

var header = base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))

func mac(secret []byte, data string) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(data))
	return m.Sum(nil)
}

// Sign membuat token bertanda tangan.
func Sign(secret []byte, c Claims) string {
	body, _ := json.Marshal(c)
	data := header + "." + base64.RawURLEncoding.EncodeToString(body)
	return data + "." + base64.RawURLEncoding.EncodeToString(mac(secret, data))
}

// Verify memeriksa header, tanda tangan, dan masa berlaku.
func Verify(secret []byte, token string, now time.Time) (Claims, error) {
	var c Claims
	bad := errors.New("token tidak valid")
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != header {
		return c, bad
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(sig, mac(secret, parts[0]+"."+parts[1])) {
		return c, bad
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(body, &c) != nil || c.Expires <= now.Unix() {
		return c, bad
	}
	return c, nil
}

// HMACHex dipakai untuk tanda tangan webhook pembayaran.
func HMACHex(secret []byte, body []byte) string {
	return hex.EncodeToString(mac(secret, string(body)))
}
