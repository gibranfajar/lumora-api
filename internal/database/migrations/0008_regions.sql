-- Wilayah Indonesia (Kemendagri), diisi perintah migrate dari data/wilayah.tsv.gz.
-- Panjang kode menentukan tingkat: 2 provinsi, 5 kota/kabupaten, 8 kecamatan, 13 kelurahan/desa.
-- lat dan lng hanya ada untuk provinsi dan kota/kabupaten.
CREATE TABLE regions (
  code text COLLATE "C" PRIMARY KEY,
  name text NOT NULL,
  lat double precision,
  lng double precision
);

-- Jawaban RajaOngkir yang disimpan, karena kuota hariannya kecil. Boleh dikosongkan kapan saja.
CREATE TABLE rajaongkir_cache (
  key text PRIMARY KEY,
  value jsonb NOT NULL,
  expires_at timestamptz NOT NULL
);
