// Perintah lumora: migrate, seed, dan serve.
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"lumora/internal/api"
	"lumora/internal/auth"
	"lumora/internal/biteship"
	"lumora/internal/database"
	"lumora/internal/expo"
	"lumora/internal/mailer"
	"lumora/internal/midtrans"
)

// loadDotEnv membaca .env bila ada; variabel lingkungan yang sudah diset tidak ditimpa.
func loadDotEnv() {
	f, err := os.Open(".env")
	if err != nil {
		return
	}
	defer f.Close()
	for sc := bufio.NewScanner(f); sc.Scan(); {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if _, set := os.LookupEnv(k); ok && !set && !strings.HasPrefix(k, "#") {
			os.Setenv(k, v)
		}
	}
}

func env(key string, minLen int) (string, error) {
	v := os.Getenv(key)
	if len(v) < minLen {
		return "", fmt.Errorf("%s wajib diisi (minimal %d karakter); lihat .env.example", key, minLen)
	}
	return v, nil
}

func midtransFromEnv() (*midtrans.Client, error) {
	key := strings.TrimSpace(os.Getenv("MIDTRANS_SERVER_KEY"))
	if key == "" {
		return nil, nil
	}
	production := false
	switch v := os.Getenv("MIDTRANS_IS_PRODUCTION"); v {
	case "true":
		production = true
	case "", "false":
	default:
		return nil, fmt.Errorf("MIDTRANS_IS_PRODUCTION harus true atau false, bukan %q", v)
	}
	c := midtrans.New(key, production)
	c.NotificationURL = os.Getenv("MIDTRANS_NOTIFICATION_URL")
	c.FinishURL = os.Getenv("MIDTRANS_FINISH_URL")
	return c, nil
}

// mailerFromEnv mengembalikan nil bila SMTP_HOST kosong.
func mailerFromEnv() (api.Mailer, error) {
	host := strings.TrimSpace(os.Getenv("SMTP_HOST"))
	if host == "" {
		return nil, nil
	}
	user, err := env("SMTP_USERNAME", 1)
	if err != nil {
		return nil, err
	}
	password, err := env("SMTP_PASSWORD", 1)
	if err != nil {
		return nil, err
	}
	port := os.Getenv("SMTP_PORT")
	if port == "" {
		port = "587"
	}
	from := os.Getenv("SMTP_FROM")
	if from == "" {
		from = user
	}
	return mailer.New(host, port, user, password, from)
}

// biteshipFromEnv mengembalikan nil bila BITESHIP_API_KEY kosong.
func biteshipFromEnv() (*biteship.Client, int, error) {
	key := strings.TrimSpace(os.Getenv("BITESHIP_API_KEY"))
	if key == "" {
		return nil, 0, nil
	}
	code := strings.TrimSpace(os.Getenv("BITESHIP_ORIGIN_POSTAL_CODE"))
	origin, err := strconv.Atoi(code)
	if err != nil || len(code) != 5 || origin < 10000 {
		return nil, 0, errors.New("BITESHIP_ORIGIN_POSTAL_CODE wajib diisi kode pos asal kirim (5 angka); lihat .env.example")
	}
	return biteship.New(key), origin, nil
}

func run(ctx context.Context, command string) error {
	url, err := env("DATABASE_URL", 1)
	if err != nil {
		return err
	}
	pool, err := database.Open(ctx, url)
	if err != nil {
		return err
	}
	defer pool.Close()

	switch command {
	case "migrate":
		if err := database.Migrate(ctx, pool); err != nil {
			return err
		}
		n, err := database.LoadRegions(ctx, pool)
		if err != nil {
			return err
		}
		if n > 0 {
			fmt.Printf("%d wilayah dimuat\n", n)
		}
		fmt.Println("migrasi selesai")
		return nil
	case "seed":
		password, err := env("SEED_PASSWORD", 8)
		if err != nil {
			return err
		}
		hash, err := auth.HashPassword(password)
		if err != nil {
			return err
		}
		n, err := database.Seed(ctx, pool, hash)
		if err != nil {
			return err
		}
		fmt.Printf("%d baris data contoh dimuat; semua akun contoh memakai SEED_PASSWORD\n", n)
		return nil
	case "serve":
		jwt, err := env("JWT_SECRET", 32)
		if err != nil {
			return err
		}
		// Tanpa MIDTRANS_SERVER_KEY, server memakai simulator pembayaran.
		var webhook string
		gateway, err := midtransFromEnv()
		if err != nil {
			return err
		}
		if gateway == nil {
			if webhook, err = env("PAYMENT_WEBHOOK_SECRET", 32); err != nil {
				return err
			}
			slog.Warn("MIDTRANS_SERVER_KEY kosong: pembayaran dalam mode simulasi")
		}
		mail, err := mailerFromEnv()
		if err != nil {
			return err
		}
		if mail == nil {
			slog.Warn("SMTP_HOST kosong: lupa kata sandi dimatikan")
		}
		ongkir, shipOrigin, err := biteshipFromEnv()
		if err != nil {
			return err
		}
		if ongkir == nil {
			slog.Warn("BITESHIP_API_KEY kosong: ongkir Biteship dan lacak resi dimatikan")
		}
		var origins []string
		for _, o := range strings.Split(os.Getenv("CORS_ORIGINS"), ",") {
			if o = strings.TrimSpace(o); o != "" {
				origins = append(origins, o)
			}
		}
		mediaDir := os.Getenv("MEDIA_DIR")
		if mediaDir == "" {
			mediaDir = "media"
		}
		server, err := api.New(ctx, pool, api.Config{JWTSecret: []byte(jwt), WebhookSecret: []byte(webhook), CORSOrigins: origins, Midtrans: gateway, Biteship: ongkir, ShipOrigin: shipOrigin, Mail: mail, Push: expo.New(os.Getenv("EXPO_ACCESS_TOKEN")), MediaDir: mediaDir, TrustProxy: os.Getenv("TRUST_PROXY") == "true"})
		if err != nil {
			return err
		}
		addr := os.Getenv("HTTP_ADDR")
		if addr == "" {
			addr = "127.0.0.1:8080"
		}
		httpServer := &http.Server{Addr: addr, Handler: server, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: time.Minute}
		go server.RunJobs(ctx)
		go func() {
			<-ctx.Done()
			shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = httpServer.Shutdown(shutdown)
		}()
		slog.Info("server berjalan", "alamat", "http://"+addr)
		if err := httpServer.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
	return fmt.Errorf("perintah tidak dikenal %q (migrate, seed, serve)", command)
}

func main() {
	loadDotEnv()
	command := "serve"
	if len(os.Args) > 1 {
		command = os.Args[1]
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, command); err != nil {
		fmt.Fprintln(os.Stderr, "galat:", err)
		os.Exit(1)
	}
}
