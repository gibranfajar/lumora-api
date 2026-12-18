package api

import (
	_ "embed"
	"fmt"
	"html/template"
	"strings"
)

//go:embed password_email.html
var resetEmailHTML string

var resetEmailTemplate = template.Must(template.New("reset").Parse(resetEmailHTML))

// resetEmail menyusun isi email kode reset: versi teks dan versi HTML.
// Tombol "Copy code" dibuat sendiri oleh aplikasi Gmail bila mengenali kode verifikasi,
// jadi kode ditaruh di awal isi, berdekatan dengan kata "kode verifikasi".
func resetEmail(code string) (text, html string, err error) {
	minutes := int(resetTTL.Minutes())
	text = fmt.Sprintf("Kode verifikasi Lumora Anda: %s\n\nGunakan kode ini untuk mengatur ulang kata sandi akun Anda.\n\n"+
		"Kode berlaku %d menit. Jangan bagikan kode ini kepada siapa pun.\n"+
		"Bila Anda tidak memintanya, abaikan email ini; kata sandi Anda tidak berubah.\n", code, minutes)
	var b strings.Builder
	err = resetEmailTemplate.Execute(&b, struct {
		Code    string
		Minutes int
	}{code, minutes})
	return text, b.String(), err
}
