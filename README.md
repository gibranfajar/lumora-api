# Backend Lumora

API toko Lumora untuk web, app, dan backoffice. Go 1.27 dan PostgreSQL 19.

Model data, SQL, skema JSON, data contoh, dan aturan bisnis berasal dari
[Data-Contract-Lumora](Data-Contract-Lumora/README.md). Berkas itu dibaca langsung (di-embed), tidak disalin.

## Menjalankan

PostgreSQL harus aktif (di mesin ini: container Docker `postgres`).

```bash
docker start postgres          # bila belum jalan
go run ./cmd/lumora migrate    # buat tabel
go run ./cmd/lumora seed       # muat data contoh (hanya database kosong)
go run ./cmd/lumora serve      # http://127.0.0.1:8080
```

Untuk menampilkan gambar data contoh, salin sekali ke folder media (diambil dari repo web):

```bash
mkdir -p media && cp -a ../E-Commerce-Web-Lumora/assets/images/. media/
```

Pengaturan dibaca dari `.env` (contoh: [.env.example](.env.example)). Untuk mesin baru, buat dulu databasenya:

```sql
CREATE ROLE lumora LOGIN PASSWORD '...';
CREATE DATABASE lumora OWNER lumora;
CREATE DATABASE lumora_test OWNER lumora;
```

Akun contoh memakai kata sandi `SEED_PASSWORD`:

- staf: `superadmin@example.com`, `manager@example.com`, `warehouse@example.com`, `cs@example.com`
- pelanggan: `ayu.contoh@example.com`, `bima.contoh@example.com`, dan seterusnya

## Deploy (Docker + Traefik)

[docker-compose.yml](docker-compose.yml) ditujukan untuk server yang sudah menjalankan Traefik (network `traefik`, entrypoint `web` dan `websecure`, certresolver `letsencrypt`) dan PostgreSQL di network `database-net`. Baru diuji dengan PostgreSQL 19; routing Traefik belum diuji.

Sekali saja di server:

```bash
docker volume create lumora-storage      # gambar unggahan
cp .env.production.example .env          # lalu isi
```

Buat database dan penggunanya (lihat SQL di [Menjalankan](#menjalankan)), lalu pindahkan isi database lokal. Database baru tidak punya akun superadmin maupun pengaturan toko, dan `seed` memuat data contoh, jadi jangan dipakai di production.

```bash
# di mesin pengembangan
docker exec postgres pg_dump -U postgres -Fc lumora > lumora.dump
# di server, setelah lumora.dump disalin ke sana
docker exec -i <container-postgres> pg_restore -U postgres -d lumora --no-owner --role=lumora < lumora.dump
```

Bila database lokal sudah berisi gambar unggahan, salin juga folder `media` ke volume:

```bash
docker run --rm -v lumora-storage:/data -v "$PWD/media":/src:ro alpine sh -c 'cp -a /src/. /data/ && chown -R 10001:10001 /data'
```

Jalankan atau perbarui:

```bash
docker compose up -d --build
docker compose logs -f app
```

Service `migrate` berjalan dulu, lalu `app`. Di Midtrans, arahkan Payment Notification URL ke `https://<LUMORA_DOMAIN>/v1/webhooks/midtrans`. Backoffice memakai `API_URL=https://<LUMORA_DOMAIN>`.

`TRUST_PROXY=true` (sudah diset di compose) membuat pembatas login membaca IP pengunjung dari `X-Forwarded-For`. Jangan dinyalakan bila port server bisa dijangkau tanpa lewat proxy.

## Mencadangkan dan memulihkan

Cadangkan dulu (folder `backups/` tidak ikut git; isinya memuat data pelanggan, jadi jangan dibagikan):

```bash
mkdir -p backups
docker exec postgres pg_dump -U postgres -Fc lumora > backups/lumora.dump
tar -czf backups/media.tar.gz media
```

Pulihkan dari cadangan:

```bash
docker exec -i postgres pg_restore -U postgres -d lumora --clean --if-exists --single-transaction < backups/lumora.dump
tar -xzf backups/media.tar.gz
```

## Tes

```bash
set -a; . ./.env; set +a
go test ./...
```

Tes integrasi **menghapus isi** `TEST_DATABASE_URL`, dan menolak database yang namanya tidak berakhiran `_test`.

## Bentuk API

- Sukses: `{"data": ...}`; daftar backoffice juga berisi `total`.
- Galat: `{"error": {"code": "...", "message": "..."}}`.
- Nama field camelCase, uang Rupiah bulat, waktu ISO 8601 UTC.
- Login mengembalikan token (berlaku 12 jam): `Authorization: Bearer <token>`.
- Daftar mendukung `?limit=` (maks. 200) dan `?offset=`.

### Publik

| Endpoint                                                                                                                             | Isi                                                                        |
| ------------------------------------------------------------------------------------------------------------------------------------ | -------------------------------------------------------------------------- |
| `GET /health`                                                                                                                        | Status server dan database                                                 |
| `GET /v1/products`                                                                                                                   | `?category=&collection=&q=&featured=true&sort=price_asc\|price_desc\|name` |
| `GET /v1/products/{slug}`                                                                                                            | Produk, harga akhir, flash sale, stok per ukuran                           |
| `GET /v1/products/{slug}/reviews`                                                                                                    | Ulasan yang tayang                                                         |
| `GET /v1/{categories,collections,size-guides,banners,hero-slides,editorials,ticker-messages,popups,home-sections,pages,faqs,stores}` | Isi toko; `banners` dan `hero-slides` menerima `?channel=web\|app`         |
| `GET /v1/{shipping-methods,payment-methods,member-tiers,media-assets,settings}`, `GET /v1/pages/{slug}`                              | Data pendukung                                                             |
| `GET /v1/payment-channels` | Kanal bayar [Core API](#core-api-aplikasi-mobile) |
| `POST /v1/newsletter`                                                                                                                | `{email}`                                                                  |
| `POST /v1/auth/register`, `POST /v1/auth/login`                                                                                      | Akun pelanggan                                                             |
| `POST /v1/auth/forgot-password`, `POST /v1/auth/reset-password`                                                                      | [Lupa kata sandi](#lupa-kata-sandi)                                        |

### Pelanggan

| Endpoint                                                          | Isi                                                                         |
| ----------------------------------------------------------------- | --------------------------------------------------------------------------- |
| `GET, PATCH /v1/me`, `PUT /v1/me/password`                        | Profil                                                                      |
| `GET, POST /v1/me/addresses`, `PUT, DELETE /v1/me/addresses/{id}` | Alamat                                                                      |
| `GET /v1/me/wishlist`, `PUT, DELETE /v1/me/wishlist/{productId}`  | Favorit                                                                     |
| `POST /v1/me/checkout/quote`                                      | `{items:[{variantId,quantity}], addressId, shippingMethodId, voucherCode?}` |
| `GET, POST /v1/me/orders`, `GET /v1/me/orders/{id}`               | Buat pesanan: isi quote ditambah `paymentMethod`, `customerNote?`           |
| `POST /v1/me/orders/{id}/cancel`                                  | Batal (maksimal 24 jam, belum dikirim)                                      |
| `POST /v1/me/orders/{id}/payments` | Minta pembayaran atau ganti metode: `{paymentMethod}` (Snap) atau `{paymentChannel}` (Core API) |
| `POST /v1/me/orders/{id}/sync-payment` | Cek status bayar ke Midtrans |
| `POST /v1/me/orders/{id}/confirm-received`                        | Barang diterima                                                             |
| `POST /v1/me/orders/{id}/returns`                                 | `{reason, resolution}`                                                      |
| `GET, POST /v1/me/reviews`                                        | `{orderItemId, rating, comment}`                                            |
| `GET, POST /v1/me/tickets`                                        | `{subject, message, orderId?}`                                              |
| `PUT, DELETE /v1/me/push-tokens` | Daftarkan atau hapus perangkat, lihat [Push notification](#push-notification-aplikasi-mobile) |
| `GET /v1/me/notifications`, `POST /v1/me/notifications/read` | Riwayat notifikasi, tandai semua dibaca |
| `GET /v1/me/store-credit`                                         | Riwayat kredit toko                                                         |
| `GET /v1/me/regions/...`, `POST /v1/me/shipping/cost` | [Wilayah dan ongkir](#wilayah-ongkir-dan-lacak-resi) |
| `GET /v1/me/orders/{id}/tracking` | [Lacak resi](#lacak-resi) |

### Backoffice (`/v1/staff`)

Izin diperiksa di server pada setiap permintaan, mengikuti [permissions.md](Data-Contract-Lumora/docs/permissions.md).
Setiap perubahan oleh staf tercatat di `audit-logs`.

| Endpoint                                                                    | Isi                                                                                                                       |
| --------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------- |
| `POST /auth/login`, `GET /me`                                               | Sesi staf                                                                                                                 |
| `GET /dashboard`, `GET /reports/sales?from=&to=`                            | Ringkasan                                                                                                                 |
| `GET /{resource}`, `GET /{resource}/{id}`                                   | Semua entitas; saring dengan `?namaField=nilai`                                                                           |
| `POST, PATCH, DELETE`                                                       | Katalog, promosi, konten, pengiriman, pengaturan, staf; `customers` (ubah, hapus), `reviews` dan `support-tickets` (ubah) |
| `GET /product-collections`, `PUT, DELETE /products/{productId}/collections/{collectionId}`              | Isi koleksi                                                                                                               |
| `POST /media` | Unggah gambar (lihat [Gambar](#gambar)) |
| `PATCH, DELETE /media-assets/{id}` | Ubah nama atau teks alternatif; hapus gambar yang tidak dipakai |
| `POST /inventory/movements`                                                 | `{variantId, type: receipt\|adjustment\|damage, quantity, reason}`                                                        |
| `GET /orders/{id}`                                                          | Pesanan lengkap                                                                                                           |
| `POST /orders/{id}/{ship,deliver,complete,cancel}`, `PUT /orders/{id}/note` | `ship`: `{trackingNumber}`; `cancel`: `{reason}`                                                                          |
| `POST /returns/{id}/decide`                                                 | `{approve, resolution?, note?}`                                                                                           |
| `POST /returns/{id}/receive`                                                | Barang retur diterima                                                                                                     |
| `POST /refunds/{id}/process`                                                | `{status: paid\|failed}`                                                                                                  |
| `POST /refunds/{id}/gateway` | Refund lewat Midtrans |

## Pembayaran (Midtrans)

Memakai [Midtrans Snap](https://docs.midtrans.com/docs/snap-snap-integration-guide): pembeli membayar di halaman Midtrans, jadi data kartu tidak lewat server ini.

### Menyalakan (sandbox)

1. Daftar di [dashboard.sandbox.midtrans.com](https://dashboard.sandbox.midtrans.com), buka Settings > Access Keys, salin **Server Key**.
2. Isi di `.env`. Server Key rahasia: jangan di-commit dan jangan ditaruh di web atau app.
   ```
   MIDTRANS_SERVER_KEY=...
   MIDTRANS_IS_PRODUCTION=false
   MIDTRANS_FINISH_URL=http://localhost:3000/orders   # opsional, tujuan setelah membayar
   ```
3. Hentikan server yang sedang jalan, lalu `go run ./cmd/lumora migrate && go run ./cmd/lumora serve`.
4. Bila server punya alamat https publik, isi Payment Notification URL di dashboard dengan
   `https://alamat-anda/v1/webhooks/midtrans` (atau `MIDTRANS_NOTIFICATION_URL` di `.env`).
   Tanpa itu pembayaran tetap terdeteksi lewat `sync-payment` dan pengecekan tiap 5 menit.

### Alur untuk web dan app

1. `POST /v1/me/orders` mengembalikan `paymentPage: {token, redirectUrl}`.
2. Buka `redirectUrl` (web: pindah halaman; app: WebView atau browser).
3. Setelah pembeli kembali, panggil `POST /v1/me/orders/{id}/sync-payment`, lalu tampilkan `status` pesanan.
   Jangan menganggap lunas dari parameter URL.
4. Bila `paymentPage` kosong atau pembeli ingin ganti metode: `POST /v1/me/orders/{id}/payments`.

### Refund

- Kartu, QRIS, e-wallet: `POST /v1/staff/refunds/{id}/gateway` (izin `returns.write`).
- Virtual account: transfer manual, lalu `POST /v1/staff/refunds/{id}/process`.

### Yang dijaga server

- Tanda tangan notifikasi diperiksa, lalu status dikonfirmasi ke Get Status sebelum pesanan diubah.
- Notifikasi berulang aman. Pembayaran terlambat atau ganda menghasilkan permintaan refund.
- Pesanan tidak dibatalkan karena kedaluwarsa selama status di Midtrans belum bisa dicek.
- Pembayaran yang dibalik bank (`deny` setelah lunas) membatalkan pesanan yang belum dikirim; yang sudah dikirim dicatat di audit log dengan awalan `PERIKSA`.

### Mode simulasi

Bila `MIDTRANS_SERVER_KEY` kosong, halaman bayar tidak ada dan pembayaran disimulasikan lewat
`POST /v1/webhooks/payments` (header `X-Signature` = HMAC-SHA256 hex dari body memakai `PAYMENT_WEBHOOK_SECRET`).
Jangan memakai mode ini di produksi.

```bash
set -a; . ./.env; set +a
BODY='{"providerReference":"LMA-...","status":"paid","amount":199000}'
SIG=$(printf '%s' "$BODY" | openssl dgst -sha256 -hmac "$PAYMENT_WEBHOOK_SECRET" -r | cut -d' ' -f1)
curl -X POST http://127.0.0.1:8080/v1/webhooks/payments -H "X-Signature: $SIG" -d "$BODY"
```

## Core API (aplikasi mobile)

Aplikasi menampilkan sendiri nomor VA, kode bayar, atau QR, tanpa halaman Snap.
Web tetap memakai Snap: bedanya hanya ada tidaknya `paymentChannel`.

| `paymentChannel` | Metode | Yang ditampilkan |
| --- | --- | --- |
| `qris` | `qris` | `qrString` (buat QR di aplikasi) atau `qrImageUrl` |
| `bca_va`, `bni_va`, `bri_va`, `bsi_va`, `permata_va`, `cimb_va` | `virtual_account` | `vaNumber` |
| `mandiri_va` | `virtual_account` | `billerCode` dan `billKey` (menu Multipayment di Livin') |
| `alfamart`, `indomaret` | `virtual_account` | `paymentCode` (ditunjukkan ke kasir) |

1. `GET /v1/payment-channels` untuk daftar pilihan (`code`, `name`, `type`: `qris`, `virtual_account`, `retail`).
2. `POST /v1/me/orders` dengan `paymentChannel`; `paymentMethod` tidak perlu dikirim.
3. Tampilkan `paymentInstruction` dari jawabannya:
   ```json
   {"channel": "bca_va", "name": "BCA Virtual Account", "type": "virtual_account",
    "vaNumber": "92549367560321830569589", "amount": 423750, "expiresAt": "2026-12-19T10:55:26+00:00"}
   ```
4. Cek status dengan `GET /v1/me/orders/{id}`. Pesanan berubah dari `pending_payment` setelah notifikasi Midtrans masuk.
   Tombol "Saya sudah bayar" memanggil `POST .../sync-payment` (maksimal 10 kali per 5 menit, jangan dipakai untuk polling).

Ganti kanal: `POST /v1/me/orders/{id}/payments` dengan `{paymentChannel}`. Kanal yang sama mengembalikan instruksi yang sama.
Bila `paymentInstruction` kosong setelah membuat pesanan, panggil endpoint ini lagi.

| Galat | Arti |
| --- | --- |
| 422 `payment_channel_unavailable` | Midtrans menolak kanal ini (belum aktif, atau nominal di luar batasnya) |
| 502 `payment_gateway` | Midtrans tidak bisa dihubungi, coba lagi |

Perlu diketahui:

- **SeaBank tidak tersedia.** Core API tidak mendukungnya, dan nama bank yang tidak dikenal dibalas dengan VA Permata.
- **BSI** berjalan di sandbox tetapi tidak tercantum di dokumentasi Core API. Pastikan ke Midtrans sebelum produksi.
- Setiap kanal harus diaktifkan di dashboard Midtrans produksi.
- Kontrak belum punya metode "gerai", jadi Alfamart dan Indomaret tercatat sebagai `virtual_account`.
  Refund-nya manual seperti VA, dan mematikan `virtual_account` di backoffice ikut mematikan keduanya.
- Di lokal, notifikasi tidak sampai ke laptop; pakai `sync-payment`. Bayar uji lewat [simulator sandbox](https://simulator.sandbox.midtrans.com).

## Wilayah, ongkir, dan lacak resi

- **Wilayah** disimpan di tabel `regions` kita sendiri.
- **Ongkir dan lacak resi** memakai [Biteship](https://biteship.com/id/docs). Jawabannya disimpan di tabel `shipping_cache`.

`go run ./cmd/lumora migrate` membuat tabelnya dan mengisi wilayah (sekali saja). Lalu isi `.env`:

```
BITESHIP_API_KEY=biteship_test....
BITESHIP_ORIGIN_POSTAL_CODE=12190
```

Buat kuncinya di dashboard Biteship. Kunci **testing** gratis. Kunci **live** berbayar per permintaan sejak yang pertama
(per Desember 2026: ongkir Rp5, lacak Rp10, lihat [harga](https://biteship.com/id/pricing)) dan memotong saldo, jadi isi saldo dulu.

Semua endpoint butuh login pelanggan.

### Wilayah

| Endpoint | Isi |
| --- | --- |
| `GET /v1/me/regions/provinces` | `[{code, name, lat, lng}]` |
| `GET /v1/me/regions/provinces/{code}/cities` | `[{code, name, lat, lng}]` |
| `GET /v1/me/regions/cities/{code}/districts` | `[{code, name}]` |
| `GET /v1/me/regions/districts/{code}/subdistricts` | `[{code, name}]` |
| `GET /v1/me/regions/search?q=` | `[{code, name, label}]`, minimal 3 karakter, maksimal 20 hasil |

`code` adalah kode Kemendagri (`31`, `31.74`, `31.74.02`, `31.74.02.1001`). Data:
[cahyadsn/wilayah](https://github.com/cahyadsn/wilayah) (MIT, [lisensi](internal/database/data/wilayah.LICENSE));
koordinatnya menurut README sumber berasal dari Google Maps.

### Cek ongkir

`POST /v1/me/shipping/cost` dengan `{postalCode, items:[{variantId, quantity}]}`:

```json
{"postalCode": "16424", "weightGram": 700, "options": [
  {"courierCode": "jne", "courierName": "JNE", "service": "reg", "description": "Reguler", "cost": 12000, "etd": "1 - 2 days"}]}
```

`cost` adalah total ongkir untuk seluruh isi `items`. Kurirnya mengikuti layanan pengiriman yang aktif di backoffice.
Berat volume tidak dihitung karena produk belum punya ukuran paket.

### Kirim pesanan lewat Biteship

`POST /v1/staff/orders/{id}/ship-biteship` (izin `orders.write`, tombol **Kirim via Biteship** di backoffice) memesan
kurir untuk pesanan yang sedang dikemas, mengisi nomor resinya, dan menandainya dikirim. `POST .../ship` dengan resi
manual tetap ada.

- Dengan key live, kurir benar-benar datang dan ongkir dipotong dari saldo. Key testing hanya simulasi.
- Pengirim diambil dari telepon dan alamat di pengaturan toko; kode posnya dari `BITESHIP_ORIGIN_POSTAL_CODE`.
  **Keduanya harus menunjuk tempat yang sama.**
- Nomor pesanan menjadi `reference_id`, jadi menekan ulang tidak memesan kurir dua kali.
- Membatalkan pesanan kurir dan memperbarui status sampai secara otomatis belum ada; lakukan di dashboard Biteship
  dan backoffice.

### Di checkout

`POST /v1/me/checkout/quote` dan `POST /v1/me/orders` memakai tarif Biteship ke **kode pos** alamat pembeli (web dan app).
Jawaban quote berisi `shippingSource`:

- `biteship`: tarif Biteship. Layanan dicocokkan lewat `courierCode` dan `serviceCode` di backoffice.
  `shippingEtdDays` berisi perkiraan lama kirim dalam hari (`2` atau `1-2`).
- `store`: zona dan tarif toko, dipakai bila kunci kosong, kode pos tidak dikenal, layanan tidak ditawarkan,
  saldo habis, atau gangguan. Checkout tidak pernah gagal karena Biteship.

Setelah gagal, akun itu memakai tarif toko selama 15 menit untuk tujuan dan berat yang sama, supaya harga di quote
sama dengan saat memesan. Jadi **tarif zona di backoffice tetap perlu diisi**. Gratis ongkir dan voucher tidak berubah.

### Lacak resi

`GET /v1/me/orders/{id}/tracking` melacak resi pesanan milik pelanggan. Nomor resi dan kurir diambil dari pesanan,
jadi tidak bisa dipakai melacak resi sembarang.

- Memakai `GET /v1/trackings/{resi}/couriers/{kurir}` Biteship. Dokumentasinya hanya menyebutnya sekilas,
  dan **belum diuji dengan kunci serta resi asli**.
- `history[].lat/lng` dan `destination` adalah titik **pusat kota**. Biteship tidak mengirim nama kota terpisah, jadi
  titik hanya muncul bila kota disebut di keterangan kurir. Lihat [catatan peta pelacakan](docs/catatan-peta-pelacakan.md).
- Status pesanan tidak diubah oleh hasil lacak.

### Penghematan permintaan

| Jawaban | Disimpan |
| --- | --- |
| Ongkir per kode pos, berat, dan kurir | 7 hari; tanpa layanan 1 hari |
| Lacak resi | 30 menit (key testing: 1 menit); belum dikenal kurir 1 jam; sudah sampai selamanya |

Tiap akun dibatasi 10 panggilan baru per 5 menit. Tidak ada batas harian, jadi pantau saldo di dashboard Biteship.
Untuk mengambil ulang tarif: `DELETE FROM shipping_cache WHERE key LIKE 'bs/cost/%';`

| Galat | Arti |
| --- | --- |
| 422 `tracking_unsupported` | Kurirnya tidak menyediakan pelacakan |
| 429 `too_many_requests` | Batas per akun terlampaui |
| 502 `shipping_gateway` | Biteship tidak bisa dihubungi atau menolak kunci (lihat log server) |
| 503 `shipping_quota` | Saldo atau kuota Biteship habis |
| 503 `unavailable` | `BITESHIP_API_KEY` kosong (wilayah tetap jalan) |

## Push notification (aplikasi mobile)

Lewat [Expo Push Service](https://docs.expo.dev/push-notifications/sending-notifications/). Server tidak perlu kredensial apa pun.
Isi `EXPO_ACCESS_TOKEN` hanya bila "enhanced security" diaktifkan di expo.dev.

### Endpoint

| Kapan | Permintaan |
| --- | --- |
| Setiap aplikasi dibuka dalam keadaan login | `PUT /v1/me/push-tokens` `{"token": "ExponentPushToken[...]", "platform": "android"}` (atau `ios`) |
| Sebelum logout | `DELETE /v1/me/push-tokens` `{"token": "ExponentPushToken[...]"}` |
| Layar notifikasi | `GET /v1/me/notifications?limit=&offset=` menjawab `data`, `total`, `unread` |
| Layar notifikasi dibuka | `POST /v1/me/notifications/read` |

`data` pada setiap notifikasi, untuk membuka layar yang tepat saat ditekan:
`{"type":"order","orderId":"...","notificationId":"..."}`, `{"type":"campaign","campaignId":"...","notificationId":"..."}`, atau
`{"type":"promo","flashSaleId":"...","notificationId":"..."}` (voucher: `voucherId`).

### Kapan dikirim

Pembayaran diterima, pesanan dikirim, pesanan sampai, pesanan dibatalkan (oleh toko, penyedia pembayaran, atau batas bayar lewat),
retur disetujui, ditolak, atau diterima, dan refund dikirim. Tindakan pembeli sendiri tidak dikabari.

Flash sale dan voucher diumumkan otomatis saat mulai berlaku, hanya ke pelanggan dengan `marketingOptIn`:

- paling cepat 5 menit setelah dibuat, hanya pukul 09.00–21.00 WIB, dan sekali saja per promo;
- flash sale yang mulai bersamaan digabung menjadi satu notifikasi;
- voucher `tier` hanya ke tingkat itu, voucher `first_order` hanya ke yang belum pernah memesan.

Kampanye dari backoffice terkirim bila `channel` = `push`, `status` = `scheduled`, dan `scheduledAt` sudah tiba.
Penerimanya hanya pelanggan dengan `marketingOptIn`. Jadwal yang lewat lebih dari 24 jam tidak dikirim.

Antrean dikirim tiap 10 detik. Gangguan Expo diulang sampai 5 kali, dan token yang sudah tidak terdaftar dihapus otomatis.

### Yang perlu disiapkan di aplikasi

1. Pasang `expo-notifications`, `expo-device`, dan `expo-constants`; tambahkan plugin `expo-notifications` di `app.json`.
2. Jalankan `eas init` agar ada `projectId`, dipakai pada `getExpoPushTokenAsync({ projectId })`.
3. Android: buat proyek Firebase, taruh `google-services.json` di aplikasi, dan unggah kunci akun layanan **FCM V1** lewat `eas credentials`.
4. iOS: akun Apple Developer berbayar; kunci APNs dibuat lewat `eas credentials`.
5. Minta izin notifikasi, dan di Android buat channel `default`.
6. Uji dengan **development build** di perangkat asli. Expo Go tidak mendukung push jarak jauh di Android.

## Lupa kata sandi

Khusus akun pelanggan. Kode 6 digit dikirim ke email.

1. `POST /v1/auth/forgot-password` dengan `{email}`. Jawabannya selalu 204, terdaftar atau tidak. Panggil lagi untuk kirim ulang.
2. `POST /v1/auth/reset-password` dengan `{email, code, newPassword}`. Berhasil: 204, lalu pengguna login seperti biasa.

Batasnya: kode berlaku 15 menit dan sekali pakai, maksimal 5 tebakan per kode, jeda kirim ulang 1 menit, maksimal 5 kode per akun per 24 jam.
Sesi yang sudah login tetap berlaku sampai tokennya habis (maksimal 12 jam).

### Mail server

Isi `SMTP_*` di `.env` (lihat [.env.example](.env.example)), lalu jalankan `migrate` dan `serve` lagi.
Koneksi wajib TLS. Bila memakai docker-mailserver, buat dulu akun pengirimnya:

```bash
docker exec -ti mailserver setup email add noreply@aksacode.xyz
```

Agar email tidak masuk spam, pasang record SPF, DKIM, dan DMARC di DNS domain pengirim.
Bila `SMTP_HOST` kosong, `forgot-password` menjawab 503. Kegagalan kirim hanya terlihat di log server.

## Gambar

Berkas disimpan di folder `MEDIA_DIR` (default `media/`). Database hanya menyimpan path relatif seperti `products/<uuid>.webp`.

- **Unggah:** `POST /v1/staff/media`, `multipart/form-data`, izin `content.write` atau `products.write`.

  | Field                    | Isi                                                                                                     |
  | ------------------------ | ------------------------------------------------------------------------------------------------------- |
  | `file`                   | JPG, PNG, atau WebP (bukan animasi), maksimal 5 MB dan 24 megapiksel                                    |
  | `folder`                 | `products`, `categories`, `collections`, `banners`, `models`, `campaigns`, `popups`, atau `stores`      |
  | `altTextId`, `altTextEn` | Opsional; isi keduanya atau tidak sama sekali                                                           |

- **Pasang:** isikan `data.path` dari jawaban ke field gambar, misalnya `imagePrimary` pada produk.
- **Tampilkan:** `GET /media/<path>` (publik), misalnya `http://127.0.0.1:8080/media/products/product-1.webp`.
- **Hapus:** `DELETE /v1/staff/media-assets/{id}` menghapus catatan dan berkasnya, dan ditolak (409) bila gambar masih dipakai.

```bash
curl -H "Authorization: Bearer $TOKEN" -F folder=products -F file=@foto.jpg \
  http://127.0.0.1:8080/v1/staff/media
```

Gambar disimpan apa adanya: tidak dikompres, tidak diubah ukurannya, dan metadata EXIF (termasuk lokasi foto bila ada) tidak dibuang.
Folder `media/` tidak ikut git, jadi harus ikut dicadangkan bersama database.

## Tugas terjadwal (berjalan di dalam `serve`)

- Tiap 5 menit (Midtrans): status pembayaran yang masih menunggu dicek.
- Tiap menit (Midtrans): halaman bayar yang sudah tidak berlaku ditutup.
- Tiap menit: pesanan lewat batas bayar dibatalkan; pesanan diterima lebih dari 24 jam diselesaikan.
- Tiap jam: level member dihitung ulang; kredit toko kedaluwarsa dihanguskan.

## Keputusan di luar kontrak (perlu dikonfirmasi)

- Tabel tambahan `midtrans_transactions` menyimpan token dan URL halaman bayar.
- Tabel tambahan `order_checkouts` menyimpan kurir pilihan pembeli, karena kontrak baru membuat `shipments` setelah dibayar.
- Retur `exchange` bisa diajukan, tetapi staf harus memutusnya sebagai `refund` atau `store_credit`.
- Voucher ongkir ditolak bila ongkir sudah gratis.
- Pemakaian voucher di pesanan batal tidak mengurangi kuota. Voucher `first_order` tetap hangus walau pesanan pertama batal.
- Kuota flash sale yang habis di tengah pembelian: sisa unit memakai diskon biasa (baris pesanan terpisah).

## Belum ada

- Pengiriman notifikasi, verifikasi email, lupa kata sandi untuk staf.
- Kompresi dan ukuran turunan gambar, penyimpanan objek/CDN, dan unggahan oleh pelanggan.
- Bayar memakai kredit toko atau gift card (belum dimodelkan di kontrak).
- Pembatas percobaan login disimpan di memori, jadi hanya berlaku untuk satu instance server.

## Struktur

| Path                | Isi                                               |
| ------------------- | ------------------------------------------------- |
| `contract.go`       | Embed kontrak                                     |
| `cmd/lumora`        | Perintah `migrate`, `seed`, `serve`               |
| `internal/rules`    | Rumus harga, ongkir, level, voucher               |
| `internal/api`      | HTTP, checkout, siklus pesanan, backoffice, tugas |
| `internal/database` | Koneksi, migrasi, data contoh                     |
| `internal/auth`     | Kata sandi dan token                              |
| `internal/midtrans` | Klien Snap dan Core API |
| `internal/biteship` | Klien ongkir dan lacak resi Biteship |
