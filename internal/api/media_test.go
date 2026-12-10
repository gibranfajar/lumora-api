package api

import (
	"bytes"
	"image"
	"image/png"
	"mime/multipart"
	"os"
	"path/filepath"
	"testing"
)

func pngBytes(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 4, 3))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func (a *app) upload(want int, token string, file []byte, fields map[string]string) result {
	a.t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for k, v := range fields {
		if err := form.WriteField(k, v); err != nil {
			a.t.Fatal(err)
		}
	}
	if file != nil {
		part, err := form.CreateFormFile("file", "../Foto Kemeja.exe")
		if err != nil {
			a.t.Fatal(err)
		}
		part.Write(file)
	}
	form.Close()
	r := a.send("POST", "/v1/staff/media", token, body.Bytes(), map[string]string{"Content-Type": form.FormDataContentType()})
	if r.status != want {
		a.t.Fatalf("unggah: status %d want %d: %s", r.status, want, r.raw)
	}
	return r
}

func TestMediaUpload(t *testing.T) {
	a := newApp(t)
	token := a.staff("superadmin")
	a.call(200, "GET", "/v1/staff/product-collections", token, nil)
	img := pngBytes(t)
	products := map[string]string{"folder": "products"}

	a.upload(401, "", img, products)
	a.upload(400, token, nil, products)
	a.upload(422, token, img, map[string]string{"folder": "../.."})
	a.upload(422, token, []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`), products)
	a.upload(422, token, img[:len(img)/2], products)
	a.upload(413, token, append(bytes.Clone(img), make([]byte, maxImageBytes)...), products)
	a.upload(422, token, img, map[string]string{"folder": "products", "altTextId": "Kemeja"})

	var asset struct {
		ID, Path, Name, MimeType string
		Width, Height, SizeBytes int
		AltText                  map[string]string
	}
	a.upload(201, token, img, map[string]string{"folder": "products", "altTextId": "Kemeja", "altTextEn": "Shirt"}).get(t, &asset)
	if asset.MimeType != "image/png" || asset.Width != 4 || asset.Height != 3 || asset.SizeBytes != len(img) ||
		asset.Name != "Foto Kemeja.exe" || filepath.Ext(asset.Path) != ".png" || asset.AltText["en"] != "Shirt" {
		t.Fatalf("aset tidak sesuai: %+v", asset)
	}
	file := filepath.Join(a.s.cfg.MediaDir, asset.Path)

	got := a.send("GET", "/media/"+asset.Path, "", nil, nil)
	if got.status != 200 || got.raw != string(img) {
		t.Fatalf("GET media: status %d", got.status)
	}
	// Berkas di luar folder media, juga lewat symlink, tidak boleh terbaca.
	outside := filepath.Join(t.TempDir(), "rahasia.png")
	if err := os.WriteFile(outside, img, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(a.s.cfg.MediaDir, "bocor.png")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/media/bocor.png", "/media/products", "/media/..%2f..%2fetc%2fpasswd.png", "/media/products/tidak-ada.png"} {
		if r := a.send("GET", p, "", nil, nil); r.status != 404 {
			t.Fatalf("%s: status %d", p, r.status)
		}
	}

	// Path dan ukuran tidak bisa diubah; gambar yang dipakai tidak bisa dihapus.
	one := "/v1/staff/media-assets/" + asset.ID
	a.call(400, "PATCH", one, token, map[string]any{"path": "x.png"})
	a.call(200, "PATCH", one, token, map[string]any{"name": "kemeja.png"})
	var product string
	if err := a.s.db.QueryRow(t.Context(), `UPDATE products SET image_hover=$1 WHERE id=(SELECT id FROM products LIMIT 1) RETURNING id`, asset.Path).Scan(&product); err != nil {
		t.Fatal(err)
	}
	a.call(409, "DELETE", one, token, nil)
	if _, err := os.Stat(file); err != nil {
		t.Fatal("berkas yang dipakai ikut terhapus")
	}
	a.call(200, "PATCH", "/v1/staff/products/"+product, token, map[string]any{"imageHover": nil})
	a.call(204, "DELETE", one, token, nil)
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("berkas tidak terhapus")
	}
}
