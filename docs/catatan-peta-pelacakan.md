# Catatan: lacak paket dengan peta

## Yang sudah ada

Aplikasi menampilkan peta dan riwayat di detail pesanan (`E-Commerce-App-Lumora/src/features/order/tracking*`):
OpenStreetMap lewat Leaflet di dalam WebView, tanpa API key.

`GET /v1/me/orders/{id}/tracking` (login pelanggan, hanya pesanan sendiri):

```json
{"data": {"courierCode": "jne", "courierName": "JNE", "serviceName": "Reguler", "trackingNumber": "...",
  "shippedAt": "...", "deliveredAt": null, "delivered": false, "status": "inTransit",
  "destination": {"name": "Kota Depok", "lat": -6.394166, "lng": 106.822689},
  "history": [{"description": "...", "date": "2026-12-22", "time": "09:00:00", "city": "Kota Depok",
    "lat": -6.394166, "lng": 106.822689}]}}
```

`history` diurutkan dari yang terbaru. `lat` dan `lng` tidak ada bila kotanya tidak dikenal.

## Batasannya

- Biteship memberi keterangan, waktu, dan status, **tanpa koordinat dan tanpa nama kota terpisah**. Server hanya
  mengenali kota yang ditulis dalam kurung siku atau sesudah "di", "ke", dan sejenisnya. Titik lain tidak muncul.
- Titik di peta adalah pusat kota dari tabel `regions`, bukan posisi GPS kurir.
- Belum diuji dengan resi asli. Coba beberapa resi dari tiap kurir sebelum diandalkan.
- Menurut README [sumber datanya](https://github.com/cahyadsn/wilayah), koordinatnya berasal dari Google Maps.
  Periksa ketentuannya sebelum dipakai komersial.
- [Ubin OpenStreetMap](https://operations.osmfoundation.org/policies/tiles/) gratis tetapi bukan untuk pemakaian berat.

## Bila ingin kurir bergerak di peta

Pelacakan resi tidak cukup. Pilihannya:

- **Kurir instan lewat agregator.** [Biteship](https://biteship.com/id/docs/api/trackings/retrieve) memberi nama,
  telepon, dan plat pengemudi serta `link` pelacakan milik kurir, tetapi contoh responsnya tidak berisi koordinat.
  Aplikasi membuka `link` itu. Hanya untuk pesanan yang dibuat lewat API Biteship.
- **Kurir toko sendiri.** Aplikasi kurir mengirim GPS berkala ke backend, lalu aplikasi pembeli menggambarnya.
  Ini pekerjaan terbesar: aplikasi kurir, izin lokasi latar belakang, dan penyimpanan posisi.

Fakta layanan luar diambil dari dokumentasinya pada 22 Desember 2026; periksa lagi saat mau dipakai.
