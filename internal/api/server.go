// Package api adalah lapisan HTTP backend Lumora.
package api

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/singleflight"

	"lumora/internal/auth"
	"lumora/internal/biteship"
	"lumora/internal/expo"
	"lumora/internal/midtrans"
)

// Config adalah pengaturan server.
type Config struct {
	JWTSecret     []byte
	WebhookSecret []byte
	CORSOrigins   []string
	// Midtrans nil berarti mode simulasi (POST /v1/webhooks/payments).
	Midtrans *midtrans.Client
	// Mail nil berarti lupa kata sandi dimatikan.
	Mail Mailer
	// Push nil berarti push notification dimatikan (riwayat notifikasi tetap dicatat).
	Push *expo.Client
	// Biteship nil berarti endpoint wilayah dan ongkir menjawab 503.
	Biteship *biteship.Client
	// ShipOrigin adalah kode pos tempat paket dikirim.
	ShipOrigin int
	// TrustProxy hanya boleh true bila server tidak bisa dijangkau selain lewat reverse proxy.
	TrustProxy bool
	// MediaDir folder gambar; kosong berarti unggah dan /media dimatikan.
	MediaDir string
	Now      func() time.Time // nil berarti time.Now
}

// Server memegang dependensi semua handler.
type Server struct {
	db        *pgxpool.Pool
	cfg       Config
	tables    map[string]*table
	mux       *http.ServeMux
	logins    *limiter
	shipCalls *limiter // panggilan ke Biteship per akun
	// shipFlight menggabungkan panggilan Biteship yang sama dan bersamaan.
	shipFlight singleflight.Group
	media      *os.Root
	mails      sync.WaitGroup // email yang sedang dikirim
}

// New menyiapkan server. Database harus sudah dimigrasi.
func New(ctx context.Context, db *pgxpool.Pool, cfg Config) (*Server, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	tables, err := loadTables(ctx, db)
	if err != nil {
		return nil, err
	}
	s := &Server{db: db, cfg: cfg, tables: tables, mux: http.NewServeMux(), logins: &limiter{hits: map[string][]time.Time{}}, shipCalls: &limiter{hits: map[string][]time.Time{}}}
	if cfg.MediaDir != "" {
		if err := os.MkdirAll(cfg.MediaDir, 0o755); err != nil {
			return nil, err
		}
		if s.media, err = os.OpenRoot(cfg.MediaDir); err != nil {
			return nil, err
		}
	}
	s.publicRoutes()
	s.mediaRoutes()
	s.accountRoutes()
	s.pushRoutes()
	s.orderRoutes()
	s.shippingRoutes()
	s.bookingRoutes()
	s.staffRoutes()
	s.resourceRoutes()
	return s, nil
}

func (s *Server) now() time.Time { return s.cfg.Now().UTC().Truncate(time.Microsecond) }

func (s *Server) tx(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.db, fn)
}

type handler func(http.ResponseWriter, *http.Request) error

func (s *Server) handle(pattern string, h handler) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		err := h(w, r)
		if err == nil {
			return
		}
		e := mapError(err)
		if e == nil {
			slog.Error("galat internal", "method", r.Method, "path", r.URL.Path, "err", err)
			e = fail(http.StatusInternalServerError, "internal", "terjadi kesalahan di server")
		}
		_ = writeJSON(w, e.Status, map[string]any{"error": e})
	})
}

// ServeHTTP menambahkan CORS, header keamanan, dan pemulihan panic.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("panic", "path", r.URL.Path, "err", p, "stack", string(debug.Stack()))
			_ = writeJSON(w, 500, map[string]any{"error": fail(500, "internal", "terjadi kesalahan di server")})
		}
	}()
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	if origin := r.Header.Get("Origin"); origin != "" && slices.Contains(s.cfg.CORSOrigins, origin) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", origin)
		h.Add("Vary", "Origin")
		h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
		h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE")
	}
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.mux.ServeHTTP(w, r)
}

const tokenTTL = 12 * time.Hour

func (s *Server) token(kind, id string) map[string]any {
	exp := s.now().Add(tokenTTL)
	return map[string]any{"token": auth.Sign(s.cfg.JWTSecret, auth.Claims{Subject: id, Kind: kind, Expires: exp.Unix()}), "expiresAt": exp.Format(time.RFC3339)}
}

func (s *Server) claims(r *http.Request, kind string) (string, error) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return "", errUnauthorized
	}
	c, err := auth.Verify(s.cfg.JWTSecret, token, s.now())
	if err != nil || c.Kind != kind {
		return "", errUnauthorized
	}
	return c.Subject, nil
}

// customer membungkus handler yang butuh akun pelanggan aktif.
func (s *Server) customer(pattern string, h func(http.ResponseWriter, *http.Request, string) error) {
	s.handle(pattern, func(w http.ResponseWriter, r *http.Request) error {
		id, err := s.claims(r, auth.KindCustomer)
		if err != nil {
			return err
		}
		var ok bool
		if err := s.db.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM customers WHERE id=$1 AND is_active AND deleted_at IS NULL)`, id).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return errUnauthorized
		}
		return h(w, r, id)
	})
}

type staff struct {
	ID          string
	Permissions []string
}

func (st staff) can(perm string) bool { return slices.Contains(st.Permissions, perm) }

// staffOnly memeriksa izin di server pada setiap permintaan; izin diambil dari database,
// sehingga pencabutan role atau penonaktifan akun berlaku seketika. perms: cukup salah satu.
func (s *Server) staffOnly(pattern string, h func(http.ResponseWriter, *http.Request, staff) error, perms ...string) {
	s.handle(pattern, func(w http.ResponseWriter, r *http.Request) error {
		id, err := s.claims(r, auth.KindStaff)
		if err != nil {
			return err
		}
		st := staff{ID: id}
		err = s.db.QueryRow(r.Context(), `SELECT ro.permissions FROM staff_users u JOIN staff_roles ro ON ro.id=u.role_id WHERE u.id=$1 AND u.is_active`, id).Scan(&st.Permissions)
		if err == pgx.ErrNoRows {
			return errUnauthorized
		} else if err != nil {
			return err
		}
		if len(perms) > 0 && !slices.ContainsFunc(perms, st.can) {
			return errForbidden
		}
		return h(w, r, st)
	})
}

// limiter membatasi percobaan per kunci dalam 5 menit (di memori, per proses).
type limiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
}

func (l *limiter) allow(key string, now time.Time) bool {
	const window, max = 5 * time.Minute, 10
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.hits) > 10_000 {
		clear(l.hits)
	}
	recent := slices.DeleteFunc(l.hits[key], func(t time.Time) bool { return now.Sub(t) > window })
	if len(recent) >= max {
		l.hits[key] = recent
		return false
	}
	l.hits[key] = append(recent, now)
	return true
}

// clientIP dipakai untuk membatasi percobaan login. Di belakang reverse proxy (TrustProxy),
// alamat pengunjung adalah entri terakhir X-Forwarded-For, yaitu yang ditambahkan proxy itu;
// entri sebelumnya bisa diisi sembarang oleh pengunjung.
func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.TrustProxy {
		if values := r.Header.Values("X-Forwarded-For"); len(values) > 0 {
			list := strings.Split(values[len(values)-1], ",")
			if ip := strings.TrimSpace(list[len(list)-1]); ip != "" {
				return ip
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
