package api

// Unggah dan penyajian gambar. Berkas disimpan di folder lokal (Config.MediaDir);
// database hanya menyimpan path relatifnya, sehingga berkas bisa dipindah ke
// penyimpanan objek tanpa mengubah data.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	_ "golang.org/x/image/webp"
)

const (
	maxImageBytes  = 5 << 20
	maxImagePixels = 24_000_000 // mencegah berkas kecil yang mengembang sangat besar saat didekode
)

// mediaFolders mengikuti folder pada data contoh.
var mediaFolders = []string{"products", "categories", "collections", "banners", "models", "campaigns", "popups", "stores"}

// imageTypes: jenis yang diterima, dikenali dari isi berkas.
var imageTypes = map[string]string{"image/jpeg": ".jpg", "image/png": ".png", "image/webp": ".webp"}

// imageColumns adalah semua kolom yang menyimpan path gambar.
var imageColumns = []struct{ table, column string }{
	{"categories", "image"}, {"collections", "image"}, {"products", "image_primary"}, {"products", "image_hover"},
	{"banners", "image"}, {"hero_slides", "model_image"}, {"editorials", "image"}, {"popups", "image"}, {"stores", "image"},
}

func (s *Server) mediaRoutes() {
	if s.media == nil {
		return
	}
	s.staffOnly("POST /v1/staff/media", s.uploadMedia, "content.write", "products.write")
	s.handle("GET /media/{path...}", s.serveMedia)
}

func (s *Server) serveMedia(w http.ResponseWriter, r *http.Request) error {
	name := r.PathValue("path")
	var contentType string
	for t, ext := range imageTypes {
		if path.Ext(name) == ext {
			contentType = t
		}
	}
	if contentType == "" || !fs.ValidPath(name) {
		return errNotFound
	}
	// os.Root menolak path dan symlink yang keluar dari folder media.
	f, err := s.media.Open(name)
	if err != nil {
		return errNotFound
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errNotFound
	}
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Cache-Control", "public, max-age=86400")
	h.Set("Access-Control-Allow-Origin", "*")
	http.ServeContent(w, r, name, info.ModTime(), f)
	return nil
}

// readUpload membaca form multipart: file, folder, altTextId, altTextEn.
func readUpload(w http.ResponseWriter, r *http.Request) (data []byte, fields map[string]string, filename string, err error) {
	tooLarge := fail(http.StatusRequestEntityTooLarge, "too_large", "ukuran gambar maksimal %d MB", maxImageBytes>>20)
	r.Body = http.MaxBytesReader(w, r.Body, maxImageBytes+64<<10)
	form, err := r.MultipartReader()
	if err != nil {
		return nil, nil, "", badRequest("body harus multipart/form-data")
	}
	fields = map[string]string{}
	for {
		part, err := form.NextPart()
		if errors.Is(err, io.EOF) {
			return data, fields, filename, nil
		}
		var content []byte
		if err == nil {
			content, err = io.ReadAll(part)
		}
		var big *http.MaxBytesError
		if errors.As(err, &big) {
			return nil, nil, "", tooLarge
		} else if err != nil {
			return nil, nil, "", badRequest("form tidak bisa dibaca")
		}
		switch key := part.FormName(); key {
		case "file":
			if data != nil {
				return nil, nil, "", badRequest("hanya satu berkas per permintaan")
			}
			if len(content) > maxImageBytes {
				return nil, nil, "", tooLarge
			}
			data, filename = content, part.FileName()
		case "folder", "altTextId", "altTextEn":
			fields[key] = strings.TrimSpace(string(content))
		default:
			return nil, nil, "", badRequest("field %q tidak boleh dikirim", key)
		}
	}
}

// inspectImage mengenali jenis dari isi berkas dan memastikan gambarnya utuh.
func inspectImage(data []byte) (mimeType string, width, height int, err error) {
	mimeType = http.DetectContentType(data)
	if _, ok := imageTypes[mimeType]; !ok {
		return "", 0, 0, invalid("berkas harus JPG, PNG, atau WebP")
	}
	broken := invalid("gambar rusak atau memakai format yang tidak didukung (WebP animasi tidak didukung)")
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 {
		return "", 0, 0, broken
	}
	if cfg.Width > maxImagePixels/cfg.Height {
		return "", 0, 0, invalid("dimensi gambar maksimal %d megapiksel", maxImagePixels/1_000_000)
	}
	if _, _, err := image.Decode(bytes.NewReader(data)); err != nil {
		return "", 0, 0, broken
	}
	return mimeType, cfg.Width, cfg.Height, nil
}

func (s *Server) uploadMedia(w http.ResponseWriter, r *http.Request, st staff) error {
	// Batas waktu server terlalu pendek untuk unggahan lewat koneksi lambat.
	rc := http.NewResponseController(w)
	deadline := time.Now().Add(2 * time.Minute)
	_, _ = rc.SetReadDeadline(deadline), rc.SetWriteDeadline(deadline)
	data, fields, filename, err := readUpload(w, r)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return badRequest("field file wajib diisi")
	}
	folder := fields["folder"]
	if !slices.Contains(mediaFolders, folder) {
		return invalid("folder harus salah satu dari: %s", strings.Join(mediaFolders, ", "))
	}
	var altText *string
	if id, en := fields["altTextId"], fields["altTextEn"]; id != "" || en != "" {
		if id == "" || en == "" {
			return invalid("altTextId dan altTextEn harus diisi keduanya")
		}
		b, err := json.Marshal(map[string]string{"id": id, "en": en})
		if err != nil {
			return err
		}
		altText = new(string(b))
	}
	mimeType, width, height, err := inspectImage(data)
	if err != nil {
		return err
	}

	// Nama dibuat server; nama asli hanya disimpan sebagai label.
	id := newID()
	file := folder + "/" + id + imageTypes[mimeType]
	label := strings.ToValidUTF8(path.Base(filename), "")
	if label == "." || label == "/" {
		label = path.Base(file)
	}
	if err := s.writeMedia(file, data); err != nil {
		return err
	}
	var out json.RawMessage
	t := s.tables["media_assets"]
	err = s.tx(r.Context(), func(tx pgx.Tx) error {
		ctx := r.Context()
		if _, err := tx.Exec(ctx, `INSERT INTO media_assets (id,path,name,mime_type,width,height,size_bytes,alt_text) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
			id, file, label, mimeType, width, height, len(data), altText); err != nil {
			return err
		}
		if out, err = s.getRow(ctx, tx, t, id); err != nil {
			return err
		}
		return audit(ctx, tx, st.ID, "create", t.name, id, "upload "+file, map[string]any{"after": out})
	})
	if err != nil {
		s.removeMedia(file)
		return err
	}
	return reply(w, 201, out)
}

func (s *Server) writeMedia(name string, data []byte) error {
	if err := s.media.MkdirAll(path.Dir(name), 0o755); err != nil {
		return err
	}
	if err := s.media.WriteFile(name, data, 0o644); err != nil {
		s.removeMedia(name)
		return err
	}
	return nil
}

func (s *Server) removeMedia(name string) {
	if s.media == nil {
		return
	}
	if err := s.media.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("berkas media tidak terhapus", "path", name, "err", err)
	}
}

// mediaNotInUse menolak penghapusan gambar yang path-nya masih dipakai.
func mediaNotInUse(ctx context.Context, tx pgx.Tx, id string) error {
	var file string
	if err := tx.QueryRow(ctx, `SELECT path FROM media_assets WHERE id=$1 FOR UPDATE`, id).Scan(&file); err != nil {
		return err
	}
	var used []string
	for _, c := range imageColumns {
		var found bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM "+c.table+" WHERE "+c.column+"=$1)", file).Scan(&found); err != nil {
			return err
		}
		if found && !slices.Contains(used, c.table) {
			used = append(used, c.table)
		}
	}
	if len(used) > 0 {
		return conflict("gambar masih dipakai di %s", strings.Join(used, ", "))
	}
	return nil
}

func removeDeletedMedia(s *Server, before json.RawMessage) {
	var asset struct{ Path string }
	if json.Unmarshal(before, &asset) == nil && fs.ValidPath(asset.Path) {
		s.removeMedia(asset.Path)
	}
}
