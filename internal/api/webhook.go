package api

import (
	"crypto/hmac"
	"encoding/json"
	"io"
	"net/http"

	"github.com/jackc/pgx/v5"

	"lumora/internal/auth"
)

// SignatureHeader berisi HMAC-SHA256 (hex) atas body mentah.
const SignatureHeader = "X-Signature"

// paymentWebhook adalah simulator pembayaran untuk pengembangan. Idempoten.
func (s *Server) paymentWebhook(w http.ResponseWriter, r *http.Request) error {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return badRequest("body terlalu besar")
	}
	if !hmac.Equal([]byte(r.Header.Get(SignatureHeader)), []byte(auth.HMACHex(s.cfg.WebhookSecret, body))) {
		return fail(401, "invalid_signature", "tanda tangan tidak valid")
	}
	var in struct {
		ProviderReference string `json:"providerReference"`
		Status            string `json:"status"`
		Amount            int64  `json:"amount"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return badRequest("body JSON tidak valid")
	}
	if in.Status != "paid" && in.Status != "failed" {
		return invalid("status harus paid atau failed")
	}
	err = s.tx(r.Context(), func(tx pgx.Tx) error {
		ctx := r.Context()
		var paymentID, orderID string
		if err := tx.QueryRow(ctx, `SELECT id, order_id FROM payments WHERE provider_reference=$1 AND provider IS DISTINCT FROM $2`,
			in.ProviderReference, providerMidtrans).Scan(&paymentID, &orderID); err != nil {
			return err
		}
		o, err := lockOrder(ctx, tx, orderID)
		if err != nil {
			return err
		}
		if in.Status == "failed" {
			_, err := tx.Exec(ctx, `UPDATE payments SET status='failed' WHERE id=$1 AND status='pending'`, paymentID)
			return err
		}
		return s.receivePayment(ctx, tx, o, paymentID, in.Amount)
	})
	if err != nil {
		return err
	}
	return reply(w, 200, map[string]bool{"received": true})
}
