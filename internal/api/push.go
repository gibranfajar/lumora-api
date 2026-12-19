package api

// Push notification (Expo) untuk aplikasi mobile.
//
// Notifikasi ditulis dalam transaksi yang sama dengan kejadiannya (riwayat + antrean kirim), lalu
// dikirim oleh tugas latar. Kejadian yang dibatalkan tidak pernah terkirim, dan Expo yang lambat
// tidak menahan permintaan pelanggan. Antrean dikerjakan oleh satu proses server.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"lumora/internal/expo"
)

const (
	pushMaxAttempts = 5
	pushKeep        = 24 * time.Hour   // Expo menghapus receipt setelah sehari
	pushReceiptWait = 15 * time.Minute // saran Expo sebelum mengambil receipt
	tokensPerUser   = 10
)

// notify menyimpan notifikasi milik pelanggan dan mengantrekannya ke semua perangkatnya.
func (s *Server) notify(ctx context.Context, q querier, customerID, title, body string, data map[string]any) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	id, now := newID(), s.now()
	tag, err := q.Exec(ctx, `INSERT INTO notifications (id,customer_id,title,body,data,created_at)
		SELECT $1,c.id,$3,$4,$5,$6 FROM customers c WHERE c.id=$2 AND c.is_active AND c.deleted_at IS NULL`, id, customerID, title, body, string(b), now)
	if err != nil || tag.RowsAffected() == 0 || s.cfg.Push == nil {
		return err
	}
	_, err = q.Exec(ctx, `INSERT INTO push_queue (notification_id,token,created_at,next_attempt_at)
		SELECT $1,token,$3,$3 FROM push_tokens WHERE customer_id=$2`, id, customerID, now)
	return err
}

// notifyOrder memberi tahu pemilik pesanan. "{no}" pada body diganti nomor pesanan.
func (s *Server) notifyOrder(ctx context.Context, q querier, orderID, title, body string) error {
	var customerID, number string
	if err := q.QueryRow(ctx, `SELECT customer_id, order_number FROM orders WHERE id=$1`, orderID).Scan(&customerID, &number); err != nil {
		return err
	}
	return s.notify(ctx, q, customerID, title, strings.ReplaceAll(body, "{no}", number), map[string]any{"type": "order", "orderId": orderID})
}

// rupiah menulis 1250000 sebagai "Rp1.250.000".
func rupiah(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "." + s[i:]
	}
	return "Rp" + s
}

func (s *Server) pushRoutes() {
	// Dipanggil aplikasi setiap kali dibuka dalam keadaan login: token bisa berubah atau pindah akun.
	s.customer("PUT /v1/me/push-tokens", func(w http.ResponseWriter, r *http.Request, cid string) error {
		var in struct {
			Token    string `json:"token"`
			Platform string `json:"platform"`
		}
		if err := decode(w, r, &in); err != nil {
			return err
		}
		if !expo.ValidToken(in.Token) {
			return invalid("token bukan ExpoPushToken")
		}
		if !slices.Contains([]string{"android", "ios"}, in.Platform) {
			return invalid("platform harus android atau ios")
		}
		ctx, now := r.Context(), s.now()
		err := s.tx(ctx, func(tx pgx.Tx) error {
			// Perangkat pindah akun: antrean pemilik lama tidak boleh sampai ke pemilik baru.
			if _, err := tx.Exec(ctx, `DELETE FROM push_queue WHERE token=$1 AND EXISTS(SELECT 1 FROM push_tokens WHERE token=$1 AND customer_id<>$2)`, in.Token, cid); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO push_tokens (token,customer_id,platform,created_at,updated_at) VALUES ($1,$2,$3,$4,$4)
				ON CONFLICT (token) DO UPDATE SET customer_id=excluded.customer_id, platform=excluded.platform, updated_at=excluded.updated_at`,
				in.Token, cid, in.Platform, now); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `DELETE FROM push_tokens WHERE customer_id=$1 AND token NOT IN
				(SELECT token FROM push_tokens WHERE customer_id=$1 ORDER BY updated_at DESC, token LIMIT $2)`, cid, tokensPerUser)
			return err
		})
		if err != nil {
			return err
		}
		w.WriteHeader(204)
		return nil
	})

	// Dipanggil saat logout.
	s.customer("DELETE /v1/me/push-tokens", func(w http.ResponseWriter, r *http.Request, cid string) error {
		var in struct {
			Token string `json:"token"`
		}
		if err := decode(w, r, &in); err != nil {
			return err
		}
		ctx := r.Context()
		err := s.tx(ctx, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `DELETE FROM push_tokens WHERE token=$1 AND customer_id=$2`, in.Token, cid)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			_, err = tx.Exec(ctx, `DELETE FROM push_queue WHERE token=$1`, in.Token)
			return err
		})
		if err != nil {
			return err
		}
		w.WriteHeader(204)
		return nil
	})

	s.customer("GET /v1/me/notifications", func(w http.ResponseWriter, r *http.Request, cid string) error {
		var total, unread int
		if err := s.db.QueryRow(r.Context(), `SELECT count(*), count(*) FILTER (WHERE read_at IS NULL) FROM notifications WHERE customer_id=$1`, cid).Scan(&total, &unread); err != nil {
			return err
		}
		limit, offset := page(r)
		rows, err := jsonRows(r.Context(), s.db, fmt.Sprintf(`SELECT jsonb_build_object('id',id,'title',title,'body',body,'data',data,'createdAt',created_at,'readAt',read_at)
			FROM notifications WHERE customer_id=$1 ORDER BY created_at DESC, id DESC LIMIT %d OFFSET %d`, limit, offset), cid)
		if err != nil {
			return err
		}
		return writeJSON(w, 200, map[string]any{"data": rows, "total": total, "unread": unread})
	})

	// Tandai semua sudah dibaca.
	s.customer("POST /v1/me/notifications/read", func(w http.ResponseWriter, r *http.Request, cid string) error {
		if _, err := s.db.Exec(r.Context(), `UPDATE notifications SET read_at=$2 WHERE customer_id=$1 AND read_at IS NULL`, cid, s.now()); err != nil {
			return err
		}
		w.WriteHeader(204)
		return nil
	})
}

// runPush mengirim antrean dan memeriksa receipt sampai ctx selesai.
// Terpisah dari RunJobs agar Expo yang lambat tidak menunda tugas lain.
func (s *Server) runPush(ctx context.Context) {
	send := time.NewTicker(10 * time.Second)
	receipts := time.NewTicker(5 * time.Minute)
	defer send.Stop()
	defer receipts.Stop()
	for {
		var err error
		select {
		case <-ctx.Done():
			return
		case <-send.C:
			err = s.SendPush(ctx)
		case <-receipts.C:
			err = s.CheckPushReceipts(ctx)
		}
		if err != nil && ctx.Err() == nil {
			slog.Error("push notification gagal", "err", err)
		}
	}
}

// removeToken membuang perangkat yang menurut Expo sudah tidak terdaftar, beserta antreannya.
func (s *Server) removeToken(ctx context.Context, token string) error {
	if _, err := s.db.Exec(ctx, `DELETE FROM push_tokens WHERE token=$1`, token); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, `DELETE FROM push_queue WHERE token=$1`, token)
	return err
}

// SendPush mengirim antrean yang sudah waktunya.
func (s *Server) SendPush(ctx context.Context) error {
	if s.cfg.Push == nil {
		return nil
	}
	now := s.now()
	if _, err := s.db.Exec(ctx, `DELETE FROM push_queue WHERE created_at <= $1`, now.Add(-pushKeep)); err != nil {
		return err
	}
	type queued struct {
		ID          int64
		Token       string
		Title, Body string
		Data        []byte
	}
	// Dibatasi 5 kelompok per putaran, jauh di bawah batas Expo 600 notifikasi per detik.
	for range 5 {
		rows, err := s.db.Query(ctx, `SELECT q.id, q.token, n.title, n.body, n.data || jsonb_build_object('notificationId', n.id)
			FROM push_queue q JOIN notifications n ON n.id=q.notification_id
			WHERE q.ticket_id IS NULL AND q.next_attempt_at <= $1 ORDER BY q.id LIMIT $2`, now, expo.MaxMessages)
		if err != nil {
			return err
		}
		batch, err := pgx.CollectRows(rows, pgx.RowToStructByPos[queued])
		if err != nil || len(batch) == 0 {
			return err
		}
		messages := make([]expo.Message, len(batch))
		ids := make([]int64, len(batch))
		for i, q := range batch {
			messages[i] = expo.Message{To: q.Token, Title: q.Title, Body: q.Body, Sound: "default"}
			if err := json.Unmarshal(q.Data, &messages[i].Data); err != nil {
				return err
			}
			ids[i] = q.ID
		}
		results, err := s.cfg.Push.Send(ctx, messages)
		if err != nil {
			// Coba lagi dengan jeda 1, 2, 4, 8 menit, lalu menyerah.
			if _, dbErr := s.db.Exec(ctx, `UPDATE push_queue SET attempts=attempts+1, next_attempt_at=$2::timestamptz + make_interval(mins => (1 << attempts))
				WHERE id=ANY($1)`, ids, now); dbErr != nil {
				return dbErr
			}
			if _, dbErr := s.db.Exec(ctx, `DELETE FROM push_queue WHERE attempts >= $1`, pushMaxAttempts); dbErr != nil {
				return dbErr
			}
			return err
		}
		for i, r := range results {
			switch {
			case r.Status == "ok":
				_, err = s.db.Exec(ctx, `UPDATE push_queue SET ticket_id=$2, sent_at=$3 WHERE id=$1`, batch[i].ID, r.ID, now)
			case r.Details.Error == expo.DeviceNotRegistered:
				err = s.removeToken(ctx, batch[i].Token)
			default:
				slog.Error("Expo menolak notifikasi", "error", r.Details.Error, "message", r.Message)
				_, err = s.db.Exec(ctx, `DELETE FROM push_queue WHERE id=$1`, batch[i].ID)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// CheckPushReceipts mengambil hasil akhir pengiriman dari Apple/Google lewat Expo.
func (s *Server) CheckPushReceipts(ctx context.Context) error {
	if s.cfg.Push == nil {
		return nil
	}
	rows, err := s.db.Query(ctx, `SELECT id, token, ticket_id FROM push_queue WHERE ticket_id IS NOT NULL AND sent_at <= $1 ORDER BY sent_at LIMIT $2`,
		s.now().Add(-pushReceiptWait), expo.MaxReceipts)
	if err != nil {
		return err
	}
	type sent struct {
		ID            int64
		Token, Ticket string
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[sent])
	if err != nil || len(list) == 0 {
		return err
	}
	tickets := make([]string, len(list))
	for i, q := range list {
		tickets[i] = q.Ticket
	}
	receipts, err := s.cfg.Push.Receipts(ctx, tickets)
	if err != nil {
		return err
	}
	for _, q := range list {
		r, ready := receipts[q.Ticket]
		switch {
		case !ready:
			continue
		case r.Details.Error == expo.DeviceNotRegistered:
			err = s.removeToken(ctx, q.Token)
		default:
			if r.Status != "ok" {
				// MismatchSenderId dan InvalidCredentials berarti kredensial FCM/APNs di expo.dev salah.
				slog.Error("push notification tidak sampai", "error", r.Details.Error, "message", r.Message)
			}
			_, err = s.db.Exec(ctx, `DELETE FROM push_queue WHERE id=$1`, q.ID)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// broadcast memberi tahu semua pelanggan aktif yang setuju menerima promosi dan memenuhi condition.
// Di condition, $3 adalah waktu sekarang dan args dimulai dari $5.
func (s *Server) broadcast(ctx context.Context, q querier, title, body string, data map[string]any, condition string, args ...any) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	// $3 selalu disebut agar tipenya diketahui walau condition tidak memakainya.
	_, err = q.Exec(ctx, `WITH n AS (INSERT INTO notifications (id,customer_id,title,body,data,created_at)
			SELECT gen_random_uuid(), c.id, $1, $2, $4, $3::timestamptz FROM customers c
			WHERE c.is_active AND c.deleted_at IS NULL AND c.marketing_opt_in AND `+condition+`
			RETURNING id, customer_id)
		INSERT INTO push_queue (notification_id,token,created_at,next_attempt_at)
		SELECT n.id, t.token, $3::timestamptz, $3::timestamptz FROM n JOIN push_tokens t ON t.customer_id=n.customer_id`,
		append([]any{title, body, s.now(), string(b)}, args...)...)
	return err
}

// Audiens kampanye; $3 = sekarang. Semua pelanggan adalah member (level terendah bernama Member).
var campaignAudience = map[string]string{
	"all":       `true`,
	"members":   `true`,
	"gold_plus": `c.tier_id IN (SELECT id FROM member_tiers WHERE min_spend >= (SELECT min_spend FROM member_tiers WHERE name='Gold'))`,
	"inactive_90d": `c.created_at <= $3::timestamptz - interval '90 days'
		AND NOT EXISTS(SELECT 1 FROM orders o WHERE o.customer_id=c.id AND o.placed_at > $3::timestamptz - interval '90 days')`,
}

// SendCampaigns mengirim kampanye push terjadwal dari backoffice ke pelanggan yang setuju menerima promosi.
// Jadwal yang sudah lewat lebih dari sehari dibiarkan, agar kampanye lama tidak mendadak terkirim.
func (s *Server) SendCampaigns(ctx context.Context) error {
	if s.cfg.Push == nil {
		return nil
	}
	return s.tx(ctx, func(tx pgx.Tx) error {
		now := s.now()
		rows, err := tx.Query(ctx, `SELECT id, title, message, audience::text FROM notification_campaigns
			WHERE channel='push' AND status='scheduled' AND scheduled_at <= $1 AND scheduled_at > $2 FOR UPDATE SKIP LOCKED`, now, now.Add(-pushKeep))
		if err != nil {
			return err
		}
		type campaign struct{ ID, Title, Message, Audience string }
		list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[campaign])
		if err != nil {
			return err
		}
		for _, c := range list {
			condition, ok := campaignAudience[c.Audience]
			if !ok {
				slog.Error("audiens kampanye tidak dikenal", "campaign", c.ID, "audience", c.Audience)
				continue
			}
			if err := s.broadcast(ctx, tx, c.Title, c.Message, map[string]any{"type": "campaign", "campaignId": c.ID}, condition); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE notification_campaigns SET status='sent', sent_at=$2 WHERE id=$1`, c.ID, now); err != nil {
				return err
			}
		}
		return nil
	})
}
