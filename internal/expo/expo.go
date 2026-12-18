// Package expo adalah klien Expo Push Service.
// Dokumentasi: https://docs.expo.dev/push-notifications/sending-notifications/
package expo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"
)

// Batas Expo per permintaan.
const (
	MaxMessages = 100
	MaxReceipts = 1000
)

// DeviceNotRegistered: token tidak boleh dikirimi lagi.
const DeviceNotRegistered = "DeviceNotRegistered"

var tokenPattern = regexp.MustCompile(`^Expo(nent)?PushToken\[[^\[\]\s]{1,200}\]$`)

// ValidToken memeriksa bentuk ExpoPushToken.
func ValidToken(token string) bool { return tokenPattern.MatchString(token) }

// Client mengirim notifikasi. AccessToken hanya perlu bila "enhanced security" diaktifkan di expo.dev.
type Client struct {
	AccessToken string
	URL         string // tanpa garis miring di akhir
	HTTP        *http.Client
}

// New membuat klien ke server Expo.
func New(accessToken string) *Client {
	return &Client{AccessToken: accessToken, URL: "https://exp.host/--/api/v2/push", HTTP: &http.Client{Timeout: 10 * time.Second}}
}

// Message adalah satu notifikasi untuk satu perangkat.
type Message struct {
	To    string         `json:"to"`
	Title string         `json:"title"`
	Body  string         `json:"body"`
	Data  map[string]any `json:"data,omitempty"`
	Sound string         `json:"sound,omitempty"`
}

// Result adalah tiket pengiriman atau tanda terima (receipt).
type Result struct {
	Status  string `json:"status"` // "ok" atau "error"
	ID      string `json:"id"`     // hanya pada tiket
	Message string `json:"message"`
	Details struct {
		Error string `json:"error"`
	} `json:"details"`
}

// Error adalah penolakan seluruh permintaan.
type Error struct {
	Status  int
	Code    string
	Message string
	Details json.RawMessage
}

func (e *Error) Error() string {
	return fmt.Sprintf("expo: HTTP %d %s %s", e.Status, e.Code, e.Message)
}

// Send mengirim maksimal MaxMessages pesan; tiket berurutan sama dengan pesannya.
func (c *Client) Send(ctx context.Context, messages []Message) ([]Result, error) {
	out, err := c.send(ctx, messages)
	var e *Error
	if !errors.As(err, &e) || e.Code != "PUSH_TOO_MANY_EXPERIENCE_IDS" {
		return out, err
	}
	// Token milik beberapa proyek Expo (mis. sisa build lama): kirim per proyek.
	var projects map[string][]string
	if json.Unmarshal(e.Details, &projects) != nil || len(projects) < 2 {
		return nil, err
	}
	project := map[string]string{}
	for name, tokens := range projects {
		for _, t := range tokens {
			project[t] = name
		}
	}
	groups := map[string][]int{}
	for i, m := range messages {
		groups[project[m.To]] = append(groups[project[m.To]], i)
	}
	out = make([]Result, len(messages))
	for _, indexes := range groups {
		batch := make([]Message, len(indexes))
		for i, at := range indexes {
			batch[i] = messages[at]
		}
		results, err := c.send(ctx, batch)
		if err != nil {
			return nil, err
		}
		for i, at := range indexes {
			out[at] = results[i]
		}
	}
	return out, nil
}

func (c *Client) send(ctx context.Context, messages []Message) ([]Result, error) {
	var out []Result
	if err := c.post(ctx, "/send", messages, &out); err != nil {
		return nil, err
	}
	if len(out) != len(messages) {
		return nil, fmt.Errorf("expo: %d tiket untuk %d pesan", len(out), len(messages))
	}
	return out, nil
}

// Receipts mengambil tanda terima; id yang belum siap tidak ada di hasil.
func (c *Client) Receipts(ctx context.Context, ids []string) (map[string]Result, error) {
	var out map[string]Result
	err := c.post(ctx, "/getReceipts", map[string]any{"ids": ids}, &out)
	return out, err
}

func (c *Client) post(ctx context.Context, path string, body, data any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	if c.AccessToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.AccessToken)
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("expo: %w", err)
	}
	defer res.Body.Close()
	var env struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Code    string          `json:"code"`
			Message string          `json:"message"`
			Details json.RawMessage `json:"details"`
		} `json:"errors"`
	}
	decodeErr := json.NewDecoder(io.LimitReader(res.Body, 1<<22)).Decode(&env)
	if res.StatusCode != http.StatusOK || len(env.Errors) > 0 {
		e := &Error{Status: res.StatusCode}
		if len(env.Errors) > 0 {
			e.Code, e.Message, e.Details = env.Errors[0].Code, env.Errors[0].Message, env.Errors[0].Details
		}
		return e
	}
	if decodeErr != nil {
		return fmt.Errorf("expo: jawaban bukan JSON: %w", decodeErr)
	}
	return json.Unmarshal(env.Data, data)
}
