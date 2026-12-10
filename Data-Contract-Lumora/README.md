# Data-Contract-Lumora

Sumber kebenaran model data Lumora untuk web, app, backoffice, dan backend (Go + PostgreSQL). Berisi model, skema, DDL, tipe TypeScript, data contoh, dan aturan bisnis yang bisa dijalankan. Tidak ada server di sini.

## Untuk developer backend

1. Baca [docs/erd.md](docs/erd.md) lalu [docs/data-dictionary.md](docs/data-dictionary.md) (setiap tabel dan kolom).
2. Pakai [database/schema.sql](database/schema.sql) sebagai migrasi awal; `sqlc` bisa membuat struct Go darinya.
3. Contoh data di `data/*.json`, dimuat sesuai urutan di `database/load-order.json`.
4. Aturan: [business-rules.md](docs/business-rules.md), [order-lifecycle.md](docs/order-lifecycle.md), [permissions.md](docs/permissions.md), [decisions.md](docs/decisions.md).
5. Bentuk JSON API: `schemas/*.schema.json` (JSON Schema 2020-12) dan `types/index.ts`.

## Untuk frontend

Pakai `types/index.ts` dan `data/` sebagai data tiruan; lihat [migration-from-current-apps.md](docs/migration-from-current-apps.md).

## Menyalin data ke web, app, dan backoffice

```
npm run check && npm run sync
```

`sync` menyalin `data/` dan `types/index.ts` ke `data/contract/` (web, backoffice) atau `src/data/contract/` (app), dan membuat `images.ts` (registri gambar). Pemetaan ke bentuk tiap aplikasi: web `features/*/data/*.ts`, app `src/data/index.ts`, backoffice `lib/contract-seed.ts`. Berkas di `contract/` jangan diubah tangan.

## Struktur

| Path | Isi | Dibuat oleh |
|---|---|---|
| `model/entities.mjs` | **Sumber utama** (44 entitas, 6 domain) | manual |
| `tools/rules.mjs` | Rumus harga, ongkir, level, voucher | manual |
| `schemas/`, `database/`, `types/`, `docs/erd.md`, `docs/data-dictionary.md` | Hasil turunan | `npm run build` |
| `data/` , `docs/permissions.md` | Data contoh (579 baris) | `npm run seed` |
| `docs/*.md` lainnya | Keputusan dan aturan | manual |

Jangan ubah berkas turunan langsung; ubah model lalu jalankan `npm run check`.

## Perintah

```
npm install
npm run check   # build + seed + validate + verify-db
```

- `validate`: skema, kunci/relasi, dan aturan bisnis (stok, total pesanan, ongkir, voucher, retur, level member).
- `verify-db`: memuat DDL dan seluruh data ke PostgreSQL asli (PGlite) dan memastikan 6 pelanggaran ditolak.

## Batasan

- Kode Go belum dibuat/dikompilasi (Go tidak terpasang); gunakan sqlc.
- Halaman hukum di data contoh adalah placeholder.
- Gambar tidak disertakan, hanya path dan ukuran di `mediaAssets`.
- Pembayaran dengan kredit toko/gift card belum dimodelkan.
- Aturan "usulan" menunggu konfirmasi pemilik toko.
